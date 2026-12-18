package telemetry

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestSetup_UnsetEndpoint_NoNetworkCallsAndPropagates(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_SDK_DISABLED", "")
	t.Setenv("OTEL_TRACES_SAMPLER", "")
	t.Setenv("OTEL_TRACES_SAMPLER_ARG", "")

	shutdown, err := Setup(t.Context(), "test-service")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := otel.Tracer("test").Start(t.Context(), "op")
	defer span.End()

	tp, _ := InjectTraceContext(ctx)
	if tp == "" {
		t.Fatal("expected non-empty traceparent with unset OTLP endpoint")
	}
	if !span.SpanContext().IsSampled() {
		t.Error("expected default sampler (1.0) to sample root span")
	}
}

func TestSetup_Collector500DoesNotFailApp(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_SDK_DISABLED", "false")

	shutdown, err := Setup(t.Context(), "test-service")
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}

	_, span := otel.Tracer("test").Start(t.Context(), "op")
	span.End()

	// Shutdown may return an export error from the 500 server, which callers log;
	// the application span creation/execution itself never fails or panics.
	_ = shutdown(context.Background())
	if hits.Load() == 0 {
		t.Error("expected OTLP/HTTP exporter to attempt export to configured endpoint")
	}
}

func TestSanitizeTracestate_Enforces512BytesAndASCII(t *testing.T) {
	long := strings.Repeat("k=v,", 150) // 600 bytes
	got := SanitizeTracestate(long)
	if len(got) > MaxTracestateBytes {
		t.Fatalf("len(got) = %d, want <= %d", len(got), MaxTracestateBytes)
	}
	if !strings.HasSuffix(got, "k=v") {
		t.Errorf("expected truncation on comma boundary, got %q", got[len(got)-10:])
	}

	if got := SanitizeTracestate("foo=bar\x00baz"); got != "" {
		t.Errorf("expected control chars dropped, got %q", got)
	}
	if got := SanitizeTracestate(strings.Repeat("a", 600)); got != "" {
		t.Errorf("expected single oversized entry dropped, got len=%d", len(got))
	}
}

func TestExtractTraceContext_MalformedOrAllZeroSafeFallback(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := Setup(t.Context(), "test-service", WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	cases := []struct {
		name        string
		traceparent string
		tracestate  string
	}{
		{name: "empty"},
		{name: "malformed", traceparent: "not-a-traceparent", tracestate: "k=v"},
		{name: "all-zero trace id", traceparent: "00-00000000000000000000000000000000-1111111111111111-01"},
		{name: "all-zero span id", traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-0000000000000000-01"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := ExtractTraceContext(context.Background(), tc.traceparent, tc.tracestate)
			if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
				t.Errorf("expected invalid SpanContext on fallback, got %v", sc)
			}
		})
	}
}

func TestAMQPHeaders_RoundTripAndRetryHeaders(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := Setup(t.Context(), "test-service", WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	ctx, span := otel.Tracer("test").Start(context.Background(), "parent")
	defer span.End()

	headers := InjectAMQPHeaders(ctx, nil)
	if headers[TraceparentKey] == "" {
		t.Fatal("expected traceparent in AMQP headers")
	}

	extracted := ExtractAMQPHeaders(context.Background(), headers)
	gotSC := trace.SpanContextFromContext(extracted)
	if gotSC.TraceID() != span.SpanContext().TraceID() {
		t.Errorf("trace_id = %s, want %s", gotSC.TraceID(), span.SpanContext().TraceID())
	}

	headers[PriorSpanContextHeader] = headers[TraceparentKey]
	headers[RetryCountHeader] = int32(2)

	priorSC, ok := PriorSpanContextFromHeaders(headers)
	if !ok || priorSC.SpanID() != span.SpanContext().SpanID() {
		t.Errorf("prior span context = %v (ok=%v), want %s", priorSC, ok, span.SpanContext().SpanID())
	}
	if n, ok := RetryCountFromHeaders(headers); !ok || n != 2 {
		t.Errorf("retry count = %d (ok=%v), want 2", n, ok)
	}
	if _, ok := RetryCountFromHeaders(amqp091.Table{RetryCountHeader: "bad"}); ok {
		t.Error("expected non-numeric retry count to return ok=false")
	}
}

func TestTraceSlogHandler_EnrichesLogs(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	shutdown, err := Setup(t.Context(), "test-service", WithSpanProcessor(sr))
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	defer func() { _ = shutdown(context.Background()) }()

	var buf bytes.Buffer
	logger := slog.New(NewSlogHandler(slog.NewTextHandler(&buf, nil)))

	ctx, span := otel.Tracer("test").Start(context.Background(), "op")
	defer span.End()

	logger.InfoContext(ctx, "hello")
	out := buf.String()
	if !strings.Contains(out, "trace_id="+span.SpanContext().TraceID().String()) {
		t.Errorf("missing trace_id in log: %s", out)
	}
	if !strings.Contains(out, "span_id="+span.SpanContext().SpanID().String()) {
		t.Errorf("missing span_id in log: %s", out)
	}
}
