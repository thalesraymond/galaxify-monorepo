package events

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

var forbiddenMetricLabelKeys = map[string]bool{
	"player_id":  true,
	"user_id":    true,
	"event_id":   true,
	"request_id": true,
	"trace_id":   true,
	"error":      true,
}

func setupTestMetrics(t *testing.T, serviceName string) *sdkmetric.ManualReader {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("OTEL_SDK_DISABLED", "")

	reader := sdkmetric.NewManualReader()
	shutdown, err := telemetry.Setup(t.Context(), serviceName, telemetry.WithMetricReader(reader))
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	t.Cleanup(func() { _ = shutdown(context.Background()) })
	return reader
}

func collectMetrics(t *testing.T, reader *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &rm); err != nil {
		t.Fatalf("reader.Collect: %v", err)
	}
	assertNoForbiddenLabels(t, rm)
	return rm
}

func findMetric(rm metricdata.ResourceMetrics, name string) (metricdata.Metrics, bool) {
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m, true
			}
		}
	}
	return metricdata.Metrics{}, false
}

func attrsToMap(set attribute.Set) map[string]string {
	out := make(map[string]string, set.Len())
	iter := set.Iter()
	for iter.Next() {
		kv := iter.Attribute()
		out[string(kv.Key)] = kv.Value.AsString()
	}
	return out
}

func assertNoForbiddenLabels(t *testing.T, rm metricdata.ResourceMetrics) {
	t.Helper()
	checkSet := func(metricName string, set attribute.Set) {
		iter := set.Iter()
		for iter.Next() {
			key := string(iter.Attribute().Key)
			if forbiddenMetricLabelKeys[key] {
				t.Errorf("metric %q carries forbidden unbounded label %q", metricName, key)
			}
		}
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch data := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, dp := range data.DataPoints {
					checkSet(m.Name, dp.Attributes)
				}
			case metricdata.Gauge[float64]:
				for _, dp := range data.DataPoints {
					checkSet(m.Name, dp.Attributes)
				}
			case metricdata.Sum[int64]:
				for _, dp := range data.DataPoints {
					checkSet(m.Name, dp.Attributes)
				}
			case metricdata.Sum[float64]:
				for _, dp := range data.DataPoints {
					checkSet(m.Name, dp.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, dp := range data.DataPoints {
					checkSet(m.Name, dp.Attributes)
				}
			}
		}
	}
}

func TestRegisterOutboxMetrics(t *testing.T) {
	t.Run("rejects nil reader", func(t *testing.T) {
		setupTestMetrics(t, "daily-service")
		if _, err := RegisterOutboxMetrics("daily-service", nil, nil); err == nil {
			t.Fatal("expected error for nil OutboxBacklogReader")
		}
	})

	t.Run("emits zero values on empty outbox and non-zero with strict 2s deadline", func(t *testing.T) {
		reader := setupTestMetrics(t, "daily-service")
		snapshot := OutboxBacklogSnapshot{PendingCount: 0, OldestPendingAgeSeconds: 0}
		var observedDeadline time.Duration

		reg, err := RegisterOutboxMetrics("daily-service", func(ctx context.Context) (OutboxBacklogSnapshot, error) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("expected 2s deadline on outbox backlog callback context")
			} else {
				observedDeadline = time.Until(deadline)
			}
			return snapshot, nil
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("RegisterOutboxMetrics: %v", err)
		}
		defer func() { _ = reg.Unregister() }()

		// 1. Empty outbox emits 0 for both gauges.
		rm := collectMetrics(t, reader)
		if observedDeadline <= 0 || observedDeadline > outboxBacklogQueryTimeout+100*time.Millisecond {
			t.Errorf("callback deadline = %s, want within (0, %s]", observedDeadline, outboxBacklogQueryTimeout)
		}

		pendingMetric, ok := findMetric(rm, MetricOutboxPendingCount)
		if !ok {
			t.Fatalf("missing metric %s", MetricOutboxPendingCount)
		}
		if pendingMetric.Unit != "{events}" {
			t.Errorf("pending count unit = %q, want {events}", pendingMetric.Unit)
		}
		pendingGauge, ok := pendingMetric.Data.(metricdata.Gauge[int64])
		if !ok || len(pendingGauge.DataPoints) != 1 {
			t.Fatalf("unexpected pending count data: %#v", pendingMetric.Data)
		}
		if pendingGauge.DataPoints[0].Value != 0 {
			t.Errorf("empty outbox pending count = %d, want 0", pendingGauge.DataPoints[0].Value)
		}
		if got := attrsToMap(pendingGauge.DataPoints[0].Attributes); len(got) != 1 || got[AttrService] != "daily-service" {
			t.Errorf("pending count labels = %v, want {service: daily-service}", got)
		}

		ageMetric, ok := findMetric(rm, MetricOutboxOldestPendingAgeSeconds)
		if !ok {
			t.Fatalf("missing metric %s", MetricOutboxOldestPendingAgeSeconds)
		}
		if ageMetric.Unit != "s" {
			t.Errorf("oldest age unit = %q, want s", ageMetric.Unit)
		}
		ageGauge, ok := ageMetric.Data.(metricdata.Gauge[float64])
		if !ok || len(ageGauge.DataPoints) != 1 {
			t.Fatalf("unexpected oldest age data: %#v", ageMetric.Data)
		}
		if ageGauge.DataPoints[0].Value != 0 {
			t.Errorf("empty outbox oldest age = %v, want 0", ageGauge.DataPoints[0].Value)
		}

		// 2. Non-empty outbox reflects updated backlog.
		snapshot = OutboxBacklogSnapshot{PendingCount: 7, OldestPendingAgeSeconds: 42.5}
		rm = collectMetrics(t, reader)
		pendingMetric, _ = findMetric(rm, MetricOutboxPendingCount)
		ageMetric, _ = findMetric(rm, MetricOutboxOldestPendingAgeSeconds)
		if got := pendingMetric.Data.(metricdata.Gauge[int64]).DataPoints[0].Value; got != 7 {
			t.Errorf("pending count = %d, want 7", got)
		}
		if got := ageMetric.Data.(metricdata.Gauge[float64]).DataPoints[0].Value; got != 42.5 {
			t.Errorf("oldest age = %v, want 42.5", got)
		}

		// 3. Negative values are clamped to 0.
		snapshot = OutboxBacklogSnapshot{PendingCount: -2, OldestPendingAgeSeconds: -1.5}
		rm = collectMetrics(t, reader)
		pendingMetric, _ = findMetric(rm, MetricOutboxPendingCount)
		ageMetric, _ = findMetric(rm, MetricOutboxOldestPendingAgeSeconds)
		if got := pendingMetric.Data.(metricdata.Gauge[int64]).DataPoints[0].Value; got != 0 {
			t.Errorf("clamped pending count = %d, want 0", got)
		}
		if got := ageMetric.Data.(metricdata.Gauge[float64]).DataPoints[0].Value; got != 0 {
			t.Errorf("clamped oldest age = %v, want 0", got)
		}
	})

	t.Run("reader error omits observation instead of emitting fake zero", func(t *testing.T) {
		reader := setupTestMetrics(t, "ship-service")
		reg, err := RegisterOutboxMetrics("ship-service", func(context.Context) (OutboxBacklogSnapshot, error) {
			return OutboxBacklogSnapshot{}, errors.New("postgres down")
		}, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err != nil {
			t.Fatalf("RegisterOutboxMetrics: %v", err)
		}
		defer func() { _ = reg.Unregister() }()

		var rm metricdata.ResourceMetrics
		_ = reader.Collect(t.Context(), &rm)
		if _, ok := findMetric(rm, MetricOutboxPendingCount); ok {
			t.Error("expected no pending count observation when backlog query fails")
		}
		if _, ok := findMetric(rm, MetricOutboxOldestPendingAgeSeconds); ok {
			t.Error("expected no oldest pending age observation when backlog query fails")
		}
	})
}

func TestOutboxDrainerMetrics(t *testing.T) {
	reader := setupTestMetrics(t, "daily-service")
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	recOK := OutboxRecord{
		ID:         1,
		EventID:    "11111111-1111-1111-1111-111111111111",
		EventType:  "daily.completed",
		Payload:    []byte(`{"version":1,"user_id":"user-secret"}`),
		RequestID:  "req-123",
		OccurredAt: time.Now().UTC(),
	}
	recFail := OutboxRecord{
		ID:         2,
		EventID:    "22222222-2222-2222-2222-222222222222",
		EventType:  "daily.completed",
		Payload:    []byte(`{"version":1,"user_id":"user-secret"}`),
		RequestID:  "req-456",
		OccurredAt: time.Now().UTC(),
	}

	batch := &outboxBatchMock{records: []OutboxRecord{recOK, recFail}}
	pub := &outboxPublisherMock{
		errByID: map[string]error{recFail.EventID: errors.New("broker connection closed")},
	}
	drainer := NewOutboxDrainer(
		func(context.Context) (OutboxBatch, error) { return batch, nil },
		pub,
		discardLogger,
		WithDrainerServiceName("daily-service"),
	)

	res := drainer.DrainBatch(t.Context(), 50)
	if res.Published != 1 || res.Failed != 1 {
		t.Fatalf("DrainBatch = %+v, want Published=1 Failed=1", res)
	}

	// Also verify default service name ("unknown") when WithDrainerServiceName is omitted.
	unknownBatch := &outboxBatchMock{records: []OutboxRecord{recOK}}
	defaultDrainer := NewOutboxDrainer(
		func(context.Context) (OutboxBatch, error) { return unknownBatch, nil },
		&outboxPublisherMock{},
		discardLogger,
	)
	_ = defaultDrainer.DrainBatch(t.Context(), 50)

	rm := collectMetrics(t, reader)

	durMetric, ok := findMetric(rm, MetricOutboxPublishDurationSeconds)
	if !ok {
		t.Fatalf("missing metric %s", MetricOutboxPublishDurationSeconds)
	}
	if durMetric.Unit != "s" {
		t.Errorf("publish duration unit = %q, want s", durMetric.Unit)
	}
	hist, ok := durMetric.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("publish duration data = %T, want Histogram[float64]", durMetric.Data)
	}

	seenOutcomes := map[string]uint64{}
	for _, dp := range hist.DataPoints {
		if !slices.Equal(dp.Bounds, OutboxPublishDurationBuckets) {
			t.Errorf("histogram buckets = %v, want %v", dp.Bounds, OutboxPublishDurationBuckets)
		}
		labels := attrsToMap(dp.Attributes)
		if len(labels) != 3 {
			t.Errorf("unexpected label count on publish duration: %v", labels)
		}
		key := labels[AttrService] + "|" + labels[AttrEventType] + "|" + labels[AttrOutcome]
		seenOutcomes[key] = dp.Count
	}
	if seenOutcomes["daily-service|daily.completed|success"] != 1 {
		t.Errorf("success count = %d, want 1 (all: %v)", seenOutcomes["daily-service|daily.completed|success"], seenOutcomes)
	}
	if seenOutcomes["daily-service|daily.completed|error"] != 1 {
		t.Errorf("error count = %d, want 1 (all: %v)", seenOutcomes["daily-service|daily.completed|error"], seenOutcomes)
	}
	if seenOutcomes["unknown|daily.completed|success"] != 1 {
		t.Errorf("default service unknown count = %d, want 1 (all: %v)", seenOutcomes["unknown|daily.completed|success"], seenOutcomes)
	}

	failMetric, ok := findMetric(rm, MetricOutboxPublishFailuresTotal)
	if !ok {
		t.Fatalf("missing metric %s", MetricOutboxPublishFailuresTotal)
	}
	if failMetric.Unit != "{failures}" {
		t.Errorf("publish failures unit = %q, want {failures}", failMetric.Unit)
	}
	failSum, ok := failMetric.Data.(metricdata.Sum[int64])
	if !ok || len(failSum.DataPoints) != 1 {
		t.Fatalf("unexpected publish failures data: %#v", failMetric.Data)
	}
	if failSum.DataPoints[0].Value != 1 {
		t.Errorf("publish failures value = %d, want 1", failSum.DataPoints[0].Value)
	}
	failLabels := attrsToMap(failSum.DataPoints[0].Attributes)
	if len(failLabels) != 2 || failLabels[AttrService] != "daily-service" || failLabels[AttrEventType] != "daily.completed" {
		t.Errorf("publish failures labels = %v, want {service: daily-service, event_type: daily.completed}", failLabels)
	}
}

func TestOutboxDrainerDrainAfterRequest_SkipsMetricsPath(t *testing.T) {
	drainCalled := make(chan struct{}, 1)
	drainer := NewOutboxDrainer(func(context.Context) (OutboxBatch, error) {
		drainCalled <- struct{}{}
		return &outboxBatchMock{}, nil
	}, &outboxPublisherMock{}, slog.New(slog.NewTextHandler(io.Discard, nil)))

	wrapped := drainer.DrainAfterRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}), 50)

	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}

	select {
	case <-drainCalled:
		t.Fatal("GET /metrics must not trigger DrainAfterRequest")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestSubscriberMetrics(t *testing.T) {
	t.Run("records retries across tiers, exhausted, non_retryable, and unregistered DLQ", func(t *testing.T) {
		reader := setupTestMetrics(t, "ship-service")
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			WithRetrySchedule([]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}),
			WithRetryPublisher(rp),
		)
		if err != nil {
			t.Fatalf("NewSubscriber: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(context.Context, string, []byte) error {
			return Retryable(errors.New("transient db timeout"))
		})
		s.On("daily.missed", func(context.Context, string, []byte) error {
			return NonRetryable(errors.New("invalid payload"))
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		// 1. Retryable -> tier 1 -> tier 2 -> exhausted DLQ.
		rec1 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{"event_id":"e1"}`), Acknowledger: rec1}
		<-rec1.acked

		rec2 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{
			RoutingKey:   "daily.completed",
			Body:         []byte(`{"event_id":"e1"}`),
			Headers:      rp.last().msg.Headers,
			Acknowledger: rec2,
		}
		<-rec2.acked

		rec3 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{
			RoutingKey:   "daily.completed",
			Body:         []byte(`{"event_id":"e1"}`),
			Headers:      rp.last().msg.Headers,
			Acknowledger: rec3,
		}
		<-rec3.nacked

		// 2. Non-retryable -> immediate DLQ.
		rec4 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.missed", Body: []byte(`{"event_id":"e2"}`), Acknowledger: rec4}
		<-rec4.nacked

		// 3. Unregistered routing key -> DLQ with bounded event_type="unknown".
		rec5 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "untrusted.player.999999", Body: []byte(`{}`), Acknowledger: rec5}
		<-rec5.nacked

		rm := collectMetrics(t, reader)

		retryMetric, ok := findMetric(rm, MetricEventConsumerRetriesTotal)
		if !ok {
			t.Fatalf("missing metric %s", MetricEventConsumerRetriesTotal)
		}
		if retryMetric.Unit != "{retries}" {
			t.Errorf("retries unit = %q, want {retries}", retryMetric.Unit)
		}
		retryCounts := map[string]int64{}
		for _, dp := range retryMetric.Data.(metricdata.Sum[int64]).DataPoints {
			labels := attrsToMap(dp.Attributes)
			if len(labels) != 3 {
				t.Errorf("unexpected label count on retries: %v", labels)
			}
			key := labels[AttrService] + "|" + labels[AttrEventType] + "|" + labels[AttrRetryTier]
			retryCounts[key] = dp.Value
		}
		if retryCounts["ship-service|daily.completed|1"] != 1 || retryCounts["ship-service|daily.completed|2"] != 1 {
			t.Errorf("retry counts = %v, want tier 1=1 and tier 2=1", retryCounts)
		}

		dlqMetric, ok := findMetric(rm, MetricEventDLQMessagesTotal)
		if !ok {
			t.Fatalf("missing metric %s", MetricEventDLQMessagesTotal)
		}
		if dlqMetric.Unit != "{messages}" {
			t.Errorf("dlq unit = %q, want {messages}", dlqMetric.Unit)
		}
		dlqCounts := map[string]int64{}
		for _, dp := range dlqMetric.Data.(metricdata.Sum[int64]).DataPoints {
			labels := attrsToMap(dp.Attributes)
			if len(labels) != 3 {
				t.Errorf("unexpected label count on dlq: %v", labels)
			}
			key := labels[AttrService] + "|" + labels[AttrEventType] + "|" + labels[AttrReason]
			dlqCounts[key] = dp.Value
		}
		if dlqCounts["ship-service|daily.completed|exhausted"] != 1 {
			t.Errorf("exhausted dlq count = %d, want 1 (all: %v)", dlqCounts["ship-service|daily.completed|exhausted"], dlqCounts)
		}
		if dlqCounts["ship-service|daily.missed|non_retryable"] != 1 {
			t.Errorf("non_retryable dlq count = %d, want 1 (all: %v)", dlqCounts["ship-service|daily.missed|non_retryable"], dlqCounts)
		}
		if dlqCounts["ship-service|unknown|unregistered"] != 1 {
			t.Errorf("unregistered dlq count = %d, want 1 with event_type=unknown (all: %v)", dlqCounts["ship-service|unknown|unregistered"], dlqCounts)
		}
	})

	t.Run("does not increment retry or DLQ on failed retry publish requeue", func(t *testing.T) {
		reader := setupTestMetrics(t, "ship-service")
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{err: errors.New("broker down")}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
			WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
			WithRetryPublisher(rp),
			WithRetryPublishBackoff(1*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewSubscriber: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(context.Context, string, []byte) error {
			return Retryable(errors.New("transient"))
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start: %v", err)
		}

		rec := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{}`), Acknowledger: rec}
		<-rec.nacked

		rm := collectMetrics(t, reader)
		if _, ok := findMetric(rm, MetricEventConsumerRetriesTotal); ok {
			t.Error("expected no retry counter increment when retry publish failed")
		}
		if _, ok := findMetric(rm, MetricEventDLQMessagesTotal); ok {
			t.Error("expected no DLQ counter increment when source delivery was requeued")
		}
	})
}

func TestPrometheusExposition_ExactMetricNamesAndLowCardinality(t *testing.T) {
	setupTestMetrics(t, "daily-service")
	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	reg, err := RegisterOutboxMetrics("daily-service", func(context.Context) (OutboxBacklogSnapshot, error) {
		return OutboxBacklogSnapshot{PendingCount: 3, OldestPendingAgeSeconds: 12.5}, nil
	}, discardLogger)
	if err != nil {
		t.Fatalf("RegisterOutboxMetrics: %v", err)
	}
	defer func() { _ = reg.Unregister() }()

	// Trigger publish success and failure.
	batch := &outboxBatchMock{records: []OutboxRecord{
		{ID: 1, EventID: "11111111-1111-1111-1111-111111111111", EventType: "daily.completed", Payload: []byte(`{}`), RequestID: "req-1", OccurredAt: time.Now().UTC()},
		{ID: 2, EventID: "22222222-2222-2222-2222-222222222222", EventType: "daily.completed", Payload: []byte(`{}`), RequestID: "req-2", OccurredAt: time.Now().UTC()},
	}}
	drainer := NewOutboxDrainer(
		func(context.Context) (OutboxBatch, error) { return batch, nil },
		&outboxPublisherMock{errByID: map[string]error{"22222222-2222-2222-2222-222222222222": errors.New("broker down")}},
		discardLogger,
		WithDrainerServiceName("daily-service"),
	)
	_ = drainer.DrainBatch(t.Context(), 50)

	// Trigger consumer retry and DLQ.
	ch := newFakeSubscriberChannel()
	rp := &recordingRetryPublisher{}
	sub, err := NewSubscriber(
		ch,
		"daily-service",
		WithLogger(discardLogger),
		WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
		WithRetryPublisher(rp),
	)
	if err != nil {
		t.Fatalf("NewSubscriber: %v", err)
	}
	defer shutdownSubscriber(t, sub)

	sub.On("user.created", func(context.Context, string, []byte) error {
		return Retryable(errors.New("transient"))
	})
	sub.On("user.deleted", func(context.Context, string, []byte) error {
		return NonRetryable(errors.New("bad"))
	})
	if err := sub.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}

	r1 := newFakeAcknowledger()
	ch.deliveries <- amqp091.Delivery{RoutingKey: "user.created", Body: []byte(`{}`), Acknowledger: r1}
	<-r1.acked

	r2 := newFakeAcknowledger()
	ch.deliveries <- amqp091.Delivery{RoutingKey: "user.deleted", Body: []byte(`{}`), Acknowledger: r2}
	<-r2.nacked

	rec := httptest.NewRecorder()
	telemetry.PrometheusHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}

	body := rec.Body.String()
	wantSubstrings := []string{
		`galaxify_outbox_pending_count{service="daily-service"} 3`,
		`galaxify_outbox_oldest_pending_age_seconds{service="daily-service"} 12.5`,
		`galaxify_outbox_publish_duration_seconds_bucket{event_type="daily.completed",outcome="success",service="daily-service",le="0.005"}`,
		`galaxify_outbox_publish_duration_seconds_bucket{event_type="daily.completed",outcome="error",service="daily-service",le="10"}`,
		`galaxify_outbox_publish_failures_total{event_type="daily.completed",service="daily-service"} 1`,
		`galaxify_event_consumer_retries_total{event_type="user.created",retry_tier="1",service="daily-service"} 1`,
		`galaxify_event_dlq_messages_total{event_type="user.deleted",reason="non_retryable",service="daily-service"} 1`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(body, want) {
			t.Errorf("GET /metrics missing %q\nfull body:\n%s", want, body)
		}
	}

	for _, forbidden := range []string{"_seconds_seconds", "_total_total", "player_id=", "user_id=", "event_id=", "request_id=", "trace_id="} {
		if strings.Contains(body, forbidden) {
			t.Errorf("GET /metrics unexpectedly contains %q\nfull body:\n%s", forbidden, body)
		}
	}
}

func TestDailyToShipTraceAndOutageRecoveryWalkthrough(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "")
	t.Setenv("OTEL_SDK_DISABLED", "")

	spanRecorder := tracetest.NewSpanRecorder()
	metricReader := sdkmetric.NewManualReader()
	shutdown, err := telemetry.Setup(
		t.Context(),
		"daily-service",
		telemetry.WithSpanProcessor(spanRecorder),
		telemetry.WithMetricReader(metricReader),
	)
	if err != nil {
		t.Fatalf("telemetry.Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	discardLogger := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Simulated outbox storage + RabbitMQ broker that can experience an outage.
	var pendingMu sync.Mutex
	var pending []OutboxRecord
	var brokerDown atomic.Bool
	subCh := newFakeSubscriberChannel()

	reg, err := RegisterOutboxMetrics("daily-service", func(context.Context) (OutboxBacklogSnapshot, error) {
		pendingMu.Lock()
		defer pendingMu.Unlock()
		if len(pending) == 0 {
			return OutboxBacklogSnapshot{}, nil
		}
		oldest := pending[0].OccurredAt
		for _, r := range pending[1:] {
			if r.OccurredAt.Before(oldest) {
				oldest = r.OccurredAt
			}
		}
		return OutboxBacklogSnapshot{
			PendingCount:            int64(len(pending)),
			OldestPendingAgeSeconds: time.Since(oldest).Seconds(),
		}, nil
	}, discardLogger)
	if err != nil {
		t.Fatalf("RegisterOutboxMetrics: %v", err)
	}
	defer func() { _ = reg.Unregister() }()

	// Bridge Publisher -> Subscriber delivery channel so traceparent flows end-to-end.
	pubCh := &walkthroughPublisherChannel{
		brokerDown: &brokerDown,
		deliveries: subCh.deliveries,
	}
	publisher, err := NewPublisher(pubCh, WithLogger(discardLogger))
	if err != nil {
		t.Fatalf("NewPublisher: %v", err)
	}

	var shipMaterials atomic.Int64
	shipProcessed := make(chan string, 4)
	subscriber, err := NewSubscriber(subCh, "ship-service", WithLogger(discardLogger))
	if err != nil {
		t.Fatalf("NewSubscriber: %v", err)
	}
	defer shutdownSubscriber(t, subscriber)

	subscriber.On("daily.completed", func(ctx context.Context, _ string, _ []byte) error {
		shipMaterials.Add(20)
		shipProcessed <- trace.SpanContextFromContext(ctx).TraceID().String()
		return nil
	})
	if err := subscriber.Start(context.Background()); err != nil {
		t.Fatalf("subscriber.Start: %v", err)
	}

	newBatch := func(context.Context) (OutboxBatch, error) {
		return &sliceOutboxBatch{mu: &pendingMu, pending: &pending}, nil
	}
	dailyDrainer := NewOutboxDrainer(newBatch, publisher, discardLogger, WithDrainerServiceName("daily-service"))
	relayDrainer := NewOutboxDrainer(newBatch, publisher, discardLogger, WithDrainerServiceName("daily"))

	// Wire daily-service HTTP mux with TracingMiddleware + DrainAfterRequest + GET /metrics.
	mux := http.NewServeMux()
	telemetry.RegisterMetricsRoute(mux)
	var nextID atomic.Int64
	mux.HandleFunc("POST /dailies/{id}/complete", func(w http.ResponseWriter, r *http.Request) {
		tp, ts := telemetry.InjectTraceContext(r.Context())
		id := nextID.Add(1)
		pendingMu.Lock()
		pending = append(pending, OutboxRecord{
			ID:          id,
			EventID:     "11111111-1111-1111-1111-11111111111" + string(rune('0'+id)),
			EventType:   "daily.completed",
			Payload:     []byte(`{"version":1,"reward_materials":20}`),
			RequestID:   sharedhttp.RequestIDFromContext(r.Context()),
			Traceparent: tp,
			Tracestate:  ts,
			OccurredAt:  time.Now().Add(-2 * time.Second).UTC(),
		})
		pendingMu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	router := sharedhttp.RequestIDMiddleware(sharedhttp.TracingMiddleware(dailyDrainer.DrainAfterRequest(mux, 50)))

	// --- Phase 1: Healthy Daily-to-Ship trace ---
	healthyTraceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	req1 := httptest.NewRequest(http.MethodPost, "/dailies/daily-1/complete", nil)
	req1.Header.Set("traceparent", "00-"+healthyTraceID+"-00f067aa0ba902b7-01")
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("healthy complete status = %d, want 200", rec1.Code)
	}

	select {
	case gotTraceID := <-shipProcessed:
		if gotTraceID != healthyTraceID {
			t.Fatalf("ship consumer trace_id = %s, want %s", gotTraceID, healthyTraceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ship-service to consume healthy daily.completed")
	}

	// --- Phase 2: Broker outage ---
	brokerDown.Store(true)
	outageTraceID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	req2 := httptest.NewRequest(http.MethodPost, "/dailies/daily-2/complete", nil)
	req2.Header.Set("traceparent", "00-"+outageTraceID+"-1111111111111111-01")
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("outage complete status = %d, want 200", rec2.Code)
	}

	// Wait for DrainAfterRequest's background attempt to fail once.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rm := collectMetrics(t, metricReader)
		if m, ok := findMetric(rm, MetricOutboxPublishFailuresTotal); ok && len(m.Data.(metricdata.Sum[int64]).DataPoints) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Scrape GET /metrics through the full router twice; verify pending=1, age>0, failures=1,
	// and scraping /metrics does NOT inflate failures!
	for i := 0; i < 2; i++ {
		mRec := httptest.NewRecorder()
		router.ServeHTTP(mRec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if mRec.Code != http.StatusOK {
			t.Fatalf("scrape %d GET /metrics status = %d, want 200", i, mRec.Code)
		}
		body := mRec.Body.String()
		if !strings.Contains(body, `galaxify_outbox_pending_count{service="daily-service"} 1`) {
			t.Fatalf("scrape %d missing pending_count=1:\n%s", i, body)
		}
		if !strings.Contains(body, `galaxify_outbox_publish_failures_total{event_type="daily.completed",service="daily-service"} 1`) {
			t.Fatalf("scrape %d expected publish_failures_total=1 (no inflation on scrape):\n%s", i, body)
		}
		time.Sleep(25 * time.Millisecond)
	}

	// --- Phase 3: Broker recovery via outbox-relay ---
	brokerDown.Store(false)
	res := relayDrainer.DrainBatch(t.Context(), 50)
	if !res.Succeeded() || res.Published != 1 {
		t.Fatalf("relay recovery DrainBatch = %+v, want Published=1 Succeeded=true", res)
	}

	select {
	case gotTraceID := <-shipProcessed:
		if gotTraceID != outageTraceID {
			t.Fatalf("recovered ship consumer trace_id = %s, want %s", gotTraceID, outageTraceID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ship-service to consume recovered daily.completed")
	}

	// Confirm backlog returned to 0 and Ship updated twice.
	rm := collectMetrics(t, metricReader)
	pendingMetric, _ := findMetric(rm, MetricOutboxPendingCount)
	if got := pendingMetric.Data.(metricdata.Gauge[int64]).DataPoints[0].Value; got != 0 {
		t.Errorf("post-recovery pending_count = %d, want 0", got)
	}
	ageMetric, _ := findMetric(rm, MetricOutboxOldestPendingAgeSeconds)
	if got := ageMetric.Data.(metricdata.Gauge[float64]).DataPoints[0].Value; got != 0 {
		t.Errorf("post-recovery oldest_pending_age_seconds = %v, want 0", got)
	}
	if got := shipMaterials.Load(); got != 40 {
		t.Errorf("shipMaterials = %d, want 40", got)
	}

	// Verify both traces carry Server -> Producer (linked to outbox.drain) -> Consumer spans.
	for _, wantTrace := range []string{healthyTraceID, outageTraceID} {
		var sawServer, sawProducerWithLink, sawConsumer bool
		for _, sp := range spanRecorder.Ended() {
			if sp.SpanContext().TraceID().String() != wantTrace {
				continue
			}
			switch sp.SpanKind() {
			case trace.SpanKindServer:
				sawServer = true
			case trace.SpanKindProducer:
				if sp.Name() == "daily.completed publish" && len(sp.Links()) > 0 {
					sawProducerWithLink = true
				}
			case trace.SpanKindConsumer:
				if sp.Name() == "daily.completed process" {
					sawConsumer = true
				}
			}
		}
		if !sawServer || !sawProducerWithLink || !sawConsumer {
			t.Errorf("trace %s incomplete: server=%t producerWithLink=%t consumer=%t",
				wantTrace, sawServer, sawProducerWithLink, sawConsumer)
		}
	}
}

type walkthroughPublisherChannel struct {
	mu         sync.Mutex
	brokerDown *atomic.Bool
	deliveries chan amqp091.Delivery
	confirms   chan amqp091.Confirmation
	seq        uint64
}

func (c *walkthroughPublisherChannel) ExchangeDeclare(_, _ string, _, _, _, _ bool, _ amqp091.Table) error {
	return nil
}
func (c *walkthroughPublisherChannel) QueueDeclare(name string, _, _, _, _ bool, _ amqp091.Table) (amqp091.Queue, error) {
	return amqp091.Queue{Name: name}, nil
}
func (c *walkthroughPublisherChannel) QueueBind(_, _, _ string, _ bool, _ amqp091.Table) error {
	return nil
}
func (c *walkthroughPublisherChannel) Confirm(_ bool) error { return nil }
func (c *walkthroughPublisherChannel) GetNextPublishSeqNo() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seq + 1
}
func (c *walkthroughPublisherChannel) NotifyPublish(confirm chan amqp091.Confirmation) chan amqp091.Confirmation {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.confirms = confirm
	return confirm
}
func (c *walkthroughPublisherChannel) Publish(_, key string, _, _ bool, msg amqp091.Publishing) error {
	if c.brokerDown.Load() {
		return errors.New("broker unavailable")
	}
	c.mu.Lock()
	c.seq++
	seq := c.seq
	confirms := c.confirms
	c.mu.Unlock()
	if confirms != nil {
		confirms <- amqp091.Confirmation{DeliveryTag: seq, Ack: true}
	}
	c.deliveries <- amqp091.Delivery{
		RoutingKey:   key,
		ContentType:  msg.ContentType,
		Headers:      msg.Headers,
		Body:         msg.Body,
		Acknowledger: newFakeAcknowledger(),
	}
	return nil
}
func (c *walkthroughPublisherChannel) Close() error { return nil }

type sliceOutboxBatch struct {
	mu      *sync.Mutex
	pending *[]OutboxRecord
	marked  map[int64]bool
}

func (b *sliceOutboxBatch) ListPending(_ context.Context, limit int32) ([]OutboxRecord, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := min(len(*b.pending), int(limit))
	return slices.Clone((*b.pending)[:n]), nil
}
func (b *sliceOutboxBatch) MarkPublished(_ context.Context, id int64) error {
	if b.marked == nil {
		b.marked = make(map[int64]bool)
	}
	b.marked[id] = true
	return nil
}
func (b *sliceOutboxBatch) Commit(context.Context) error {
	if len(b.marked) == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	kept := (*b.pending)[:0]
	for _, r := range *b.pending {
		if !b.marked[r.ID] {
			kept = append(kept, r)
		}
	}
	*b.pending = kept
	return nil
}
func (b *sliceOutboxBatch) Rollback(context.Context) error { return nil }
