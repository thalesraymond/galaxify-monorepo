package events

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

func setupTestTelemetry(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	sr := tracetest.NewSpanRecorder()
	shutdown, err := telemetry.Setup(t.Context(), "events-test", telemetry.WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	return sr
}

func TestOutboxDrainer_AmbientSpanIsolationAndSpanLinks(t *testing.T) {
	sr := setupTestTelemetry(t)
	tracer := otel.Tracer("test")

	// Request A's trace context persisted in outbox row 1.
	reqACtx, reqASpan := tracer.Start(context.Background(), "request-a")
	tpA, tsA := telemetry.InjectTraceContext(reqACtx)
	traceIDA := reqASpan.SpanContext().TraceID()
	reqASpan.End()

	// Request B's active span when DrainAfterRequest triggers Drain.
	reqBCtx, reqBSpan := tracer.Start(context.Background(), "request-b")
	reqBCtx = sharedhttp.WithRequestID(reqBCtx, "req-b")
	traceIDB := reqBSpan.SpanContext().TraceID()
	defer reqBSpan.End()

	rowA := OutboxRecord{
		ID:         1,
		EventID:    "11111111-1111-1111-1111-111111111111",
		EventType:  "daily.completed",
		Payload:    json.RawMessage(`{"version":1}`),
		RequestID:  "req-a",
		OccurredAt: time.Now().UTC(),
	}.WithTrace(tpA, tsA)

	// Row C has no trace context (untraced origin).
	rowC := OutboxRecord{
		ID:         2,
		EventID:    "22222222-2222-2222-2222-222222222222",
		EventType:  "daily.missed",
		Payload:    json.RawMessage(`{"version":1}`),
		RequestID:  "req-c",
		OccurredAt: time.Now().UTC(),
	}

	batch := &outboxBatchMock{records: []OutboxRecord{rowA, rowC}}

	var mu sync.Mutex
	publishedCtxs := make(map[string]trace.SpanContext)
	publishedReqIDs := make(map[string]string)
	doneCh := make(chan struct{})

	pub := &funcPublisher{
		fn: func(ctx context.Context, eventType string, _ any, _ ...PublishOption) error {
			mu.Lock()
			publishedCtxs[eventType] = trace.SpanContextFromContext(ctx)
			publishedReqIDs[eventType] = sharedhttp.RequestIDFromContext(ctx)
			count := len(publishedCtxs)
			mu.Unlock()
			if count == 2 {
				close(doneCh)
			}
			return nil
		},
	}

	drainer := NewOutboxDrainer(
		func(context.Context) (OutboxBatch, error) { return batch, nil },
		pub,
		slog.New(slog.NewTextHandler(io.Discard, nil)),
	)

	handler := drainer.DrainAfterRequest(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), 50)

	req := httptest.NewRequest(http.MethodPost, "/trigger", nil).WithContext(reqBCtx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DrainAfterRequest")
	}

	// Give Drain a brief moment to finish ending the drain span and committing.
	deadline := time.Now().Add(2 * time.Second)
	var drainSpanID trace.SpanID
	var spansByName = make(map[string]trace.SpanContext)
	for time.Now().Before(deadline) {
		ended := sr.Ended()
		for _, s := range ended {
			if s.Name() == "outbox.drain" {
				drainSpanID = s.SpanContext().SpanID()
			}
			spansByName[s.Name()] = s.SpanContext()
		}
		if drainSpanID.IsValid() && len(spansByName) >= 3 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	scA := publishedCtxs["daily.completed"]
	scC := publishedCtxs["daily.missed"]
	reqIDA := publishedReqIDs["daily.completed"]
	reqIDC := publishedReqIDs["daily.missed"]
	mu.Unlock()

	if scA.TraceID() != traceIDA {
		t.Errorf("row A publish trace_id = %s, want Request A's %s (not Request B's %s)", scA.TraceID(), traceIDA, traceIDB)
	}
	if !scC.IsValid() || scC.TraceID() == traceIDB || scC.TraceID() == traceIDA {
		t.Errorf("row C publish trace_id = %s, want fresh trace_id distinct from A (%s) and B (%s)", scC.TraceID(), traceIDA, traceIDB)
	}
	if reqIDA != "req-a" || reqIDC != "req-c" {
		t.Errorf("request IDs = (%q, %q), want (req-a, req-c)", reqIDA, reqIDC)
	}

	// Verify Span Links to outbox.drain.
	if !drainSpanID.IsValid() {
		t.Fatal("expected outbox.drain span to be recorded")
	}
	for _, s := range sr.Ended() {
		if s.Name() == "daily.completed publish" || s.Name() == "daily.missed publish" {
			if s.SpanKind() != trace.SpanKindProducer {
				t.Errorf("%s SpanKind = %v, want Producer", s.Name(), s.SpanKind())
			}
			linked := false
			for _, link := range s.Links() {
				if link.SpanContext.SpanID() == drainSpanID {
					linked = true
				}
			}
			if !linked {
				t.Errorf("%s missing Span Link to outbox.drain (%s)", s.Name(), drainSpanID)
			}
		}
	}
}

func TestPublisherAndSubscriber_PropagateTraceContextAndRetries(t *testing.T) {
	sr := setupTestTelemetry(t)
	tracer := otel.Tracer("test")

	// Start a producer span and publish.
	pubCtx, pubSpan := tracer.Start(context.Background(), "daily.completed publish", trace.WithSpanKind(trace.SpanKindProducer))
	pubCtx = sharedhttp.WithRequestID(pubCtx, "req-xyz")
	originTraceID := pubSpan.SpanContext().TraceID()
	pubSpanID := pubSpan.SpanContext().SpanID()

	ch := &fakePublisherChannel{}
	pub, err := NewPublisher(ch, WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}
	if err := pub.Publish(pubCtx, "daily.completed", map[string]any{"ok": true}, WithEventID("33333333-3333-3333-3333-333333333333")); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	pubSpan.End()

	if len(ch.published) != 1 {
		t.Fatalf("published count = %d, want 1", len(ch.published))
	}
	msg := ch.published[0]
	if msg.Headers["traceparent"] == nil {
		t.Fatal("expected traceparent AMQP header on published message")
	}
	if msg.Headers["x-request-id"] != "req-xyz" {
		t.Errorf("x-request-id = %v, want req-xyz", msg.Headers["x-request-id"])
	}

	// Consume in Subscriber (attempt 1, then simulated retry attempt 2 with x-prior-span-context and x-retry-count).
	subCh := newFakeSubscriberChannel()
	sub, err := NewSubscriber(subCh, "ship-service", WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))))
	if err != nil {
		t.Fatalf("NewSubscriber: %v", err)
	}

	var mu sync.Mutex
	var consumedSCs []trace.SpanContext
	var consumedReqIDs []string
	done := make(chan struct{})

	sub.On("daily.completed", func(ctx context.Context, _ string, _ []byte) error {
		mu.Lock()
		consumedSCs = append(consumedSCs, trace.SpanContextFromContext(ctx))
		consumedReqIDs = append(consumedReqIDs, sharedhttp.RequestIDFromContext(ctx))
		n := len(consumedSCs)
		mu.Unlock()
		if n == 2 {
			close(done)
		}
		return nil
	})
	if err := sub.Start(t.Context()); err != nil {
		t.Fatalf("Subscriber.Start: %v", err)
	}

	// Attempt 1
	subCh.deliveries <- amqp091.Delivery{
		RoutingKey:   "daily.completed",
		Headers:      msg.Headers,
		Body:         msg.Body,
		Acknowledger: newFakeAcknowledger(),
	}

	// Wait briefly for attempt 1 to record its span so we can pass it as x-prior-span-context.
	var attempt1TP string
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		if len(consumedSCs) == 1 {
			attempt1TP = telemetry.InjectTraceContextString(consumedSCs[0])
			mu.Unlock()
			break
		}
		mu.Unlock()
		time.Sleep(5 * time.Millisecond)
	}
	if attempt1TP == "" {
		t.Fatal("attempt 1 was not processed")
	}

	// Attempt 2 (delayed retry preserving upstream Producer traceparent + x-prior-span-context + x-retry-count).
	retryHeaders := amqp091.Table{
		"traceparent":           msg.Headers["traceparent"],
		"x-request-id":          "req-xyz",
		"x-retry-count":         int32(1),
		"x-prior-span-context":  attempt1TP,
	}
	subCh.deliveries <- amqp091.Delivery{
		RoutingKey:   "daily.completed",
		Headers:      retryHeaders,
		Body:         msg.Body,
		Acknowledger: newFakeAcknowledger(),
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry delivery")
	}
	_ = sub.Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if consumedSCs[0].TraceID() != originTraceID || consumedSCs[1].TraceID() != originTraceID {
		t.Errorf("consumer trace IDs = (%s, %s), want %s", consumedSCs[0].TraceID(), consumedSCs[1].TraceID(), originTraceID)
	}
	if consumedSCs[0].SpanID() == consumedSCs[1].SpanID() {
		t.Error("expected retry attempt to have a distinct sibling span ID")
	}
	if consumedReqIDs[0] != "req-xyz" || consumedReqIDs[1] != "req-xyz" {
		t.Errorf("consumer request IDs = %v, want [req-xyz, req-xyz]", consumedReqIDs)
	}

	// Verify attempt 2 is a sibling of attempt 1 (parent == Producer span) and links to attempt 1.
	var foundAttempt2 bool
	for _, s := range sr.Ended() {
		if s.Name() == "daily.completed process" && s.SpanContext().SpanID() == consumedSCs[1].SpanID() {
			foundAttempt2 = true
			if s.Parent().SpanID() != pubSpanID {
				t.Errorf("attempt 2 parent span_id = %s, want producer %s (sibling, not nested)", s.Parent().SpanID(), pubSpanID)
			}
			linked := false
			for _, l := range s.Links() {
				if l.SpanContext.SpanID() == consumedSCs[0].SpanID() {
					linked = true
				}
			}
			if !linked {
				t.Errorf("attempt 2 missing Span Link to prior attempt %s", consumedSCs[0].SpanID())
			}
		}
	}
	if !foundAttempt2 {
		t.Error("attempt 2 consumer span not found in SpanRecorder")
	}
}

func TestSubscriber_DelayedRetrySetsPriorSpanContextAndLinksSibling(t *testing.T) {
	sr := setupTestTelemetry(t)
	tracer := otel.Tracer("test")

	pubCtx, pubSpan := tracer.Start(context.Background(), "daily.completed publish", trace.WithSpanKind(trace.SpanKindProducer))
	originTraceID := pubSpan.SpanContext().TraceID()
	pubSpanID := pubSpan.SpanContext().SpanID()
	headers := telemetry.InjectAMQPHeaders(pubCtx, amqp091.Table{"x-request-id": "req-retry-trace"})
	pubSpan.End()

	subCh := newFakeSubscriberChannel()
	rp := &recordingRetryPublisher{}
	sub, err := NewSubscriber(
		subCh,
		"ship-service",
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
		WithRetryPublisher(rp),
	)
	if err != nil {
		t.Fatalf("NewSubscriber: %v", err)
	}

	var mu sync.Mutex
	var attemptSCs []trace.SpanContext
	sub.On("daily.completed", func(ctx context.Context, _ string, _ []byte) error {
		mu.Lock()
		attempt := len(attemptSCs)
		attemptSCs = append(attemptSCs, trace.SpanContextFromContext(ctx))
		mu.Unlock()
		if attempt == 0 {
			return Retryable(errors.New("transient failure"))
		}
		return nil
	})
	if err := sub.Start(t.Context()); err != nil {
		t.Fatalf("Subscriber.Start: %v", err)
	}

	rec1 := newFakeAcknowledger()
	subCh.deliveries <- amqp091.Delivery{
		RoutingKey:   "daily.completed",
		Headers:      headers,
		Body:         []byte(`{"event_id":"44444444-4444-4444-4444-444444444444"}`),
		Acknowledger: rec1,
	}
	<-rec1.acked

	if rp.count() != 1 {
		t.Fatalf("retry publish count = %d, want 1", rp.count())
	}
	publishedRetry := rp.last()
	if publishedRetry.msg.Headers["traceparent"] != headers["traceparent"] {
		t.Errorf("retry traceparent = %v, want upstream %v", publishedRetry.msg.Headers["traceparent"], headers["traceparent"])
	}
	if publishedRetry.msg.Headers[telemetry.PriorSpanContextHeader] == nil {
		t.Fatal("expected x-prior-span-context header on published retry message")
	}

	rec2 := newFakeAcknowledger()
	subCh.deliveries <- amqp091.Delivery{
		RoutingKey:   "daily.completed",
		Headers:      publishedRetry.msg.Headers,
		Body:         publishedRetry.msg.Body,
		Acknowledger: rec2,
	}
	<-rec2.acked
	_ = sub.Shutdown(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if len(attemptSCs) != 2 {
		t.Fatalf("attempt count = %d, want 2", len(attemptSCs))
	}
	if attemptSCs[0].TraceID() != originTraceID || attemptSCs[1].TraceID() != originTraceID {
		t.Errorf("trace IDs = (%s, %s), want %s", attemptSCs[0].TraceID(), attemptSCs[1].TraceID(), originTraceID)
	}

	var foundAttempt2 bool
	for _, s := range sr.Ended() {
		if s.Name() == "daily.completed process" && s.SpanContext().SpanID() == attemptSCs[1].SpanID() {
			foundAttempt2 = true
			if s.Parent().SpanID() != pubSpanID {
				t.Errorf("attempt 2 parent span_id = %s, want producer %s", s.Parent().SpanID(), pubSpanID)
			}
			linked := false
			for _, l := range s.Links() {
				if l.SpanContext.SpanID() == attemptSCs[0].SpanID() {
					linked = true
				}
			}
			if !linked {
				t.Errorf("attempt 2 missing Span Link to failed attempt 1 (%s)", attemptSCs[0].SpanID())
			}
		}
	}
	if !foundAttempt2 {
		t.Error("attempt 2 consumer span not found in SpanRecorder")
	}
}

type funcPublisher struct {
	fn func(ctx context.Context, eventType string, payload any, opts ...PublishOption) error
}

func (f *funcPublisher) Publish(ctx context.Context, eventType string, payload any, opts ...PublishOption) error {
	return f.fn(ctx, eventType, payload, opts...)
}
