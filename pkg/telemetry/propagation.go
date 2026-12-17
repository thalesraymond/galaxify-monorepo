package telemetry

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	"github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
)

const (
	// MaxTracestateBytes caps W3C tracestate to prevent header stuffing from
	// bloating PostgreSQL outbox rows or AMQP headers.
	MaxTracestateBytes = 512

	// TraceparentKey is the canonical W3C traceparent header key.
	TraceparentKey = "traceparent"
	// TracestateKey is the canonical W3C tracestate header key.
	TracestateKey = "tracestate"

	// PriorSpanContextHeader carries the previous failed consumer attempt's W3C
	// traceparent so delayed retries can link to it without nesting.
	PriorSpanContextHeader = "x-prior-span-context"
	// RetryCountHeader carries the consumer retry attempt count.
	RetryCountHeader = "x-retry-count"
)

var w3cPropagator = propagation.TraceContext{}

// SanitizeTracestate enforces the 512-byte ASCII bound on W3C tracestate.
// Non-ASCII or control characters are dropped; oversized values are truncated at
// the last comma boundary within MaxTracestateBytes (or dropped if none fits).
func SanitizeTracestate(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] > 0x7e {
			return ""
		}
	}
	if len(raw) <= MaxTracestateBytes {
		return raw
	}
	truncated := raw[:MaxTracestateBytes]
	idx := strings.LastIndexByte(truncated, ',')
	if idx <= 0 {
		return ""
	}
	return strings.TrimSpace(truncated[:idx])
}

// InjectTraceContext extracts W3C traceparent and bounded tracestate from ctx.
func InjectTraceContext(ctx context.Context) (traceparent, tracestate string) {
	carrier := propagation.MapCarrier{}
	w3cPropagator.Inject(ctx, carrier)
	return carrier[TraceparentKey], SanitizeTracestate(carrier[TracestateKey])
}

// InjectTraceContextString formats a SpanContext as a W3C traceparent string.
func InjectTraceContextString(sc trace.SpanContext) string {
	if !sc.IsValid() {
		return ""
	}
	tp, _ := InjectTraceContext(trace.ContextWithSpanContext(context.Background(), sc))
	return tp
}

// ExtractTraceContext extracts W3C traceparent and bounded tracestate onto ctx.
// Absent, malformed, or all-zero traceparent values safely leave ctx unchanged.
func ExtractTraceContext(ctx context.Context, traceparent, tracestate string) context.Context {
	traceparent = strings.TrimSpace(traceparent)
	if traceparent == "" {
		return ctx
	}
	carrier := propagation.MapCarrier{
		TraceparentKey: traceparent,
	}
	if ts := SanitizeTracestate(tracestate); ts != "" {
		carrier[TracestateKey] = ts
	}
	return w3cPropagator.Extract(ctx, carrier)
}

// ExtractHTTPHeaders extracts W3C traceparent and bounded tracestate from h.
func ExtractHTTPHeaders(ctx context.Context, h http.Header) context.Context {
	if h == nil {
		return ctx
	}
	return ExtractTraceContext(ctx, h.Get(TraceparentKey), h.Get(TracestateKey))
}

// InjectAMQPHeaders injects W3C traceparent and bounded tracestate from ctx into
// headers, returning the updated table.
func InjectAMQPHeaders(ctx context.Context, headers amqp091.Table) amqp091.Table {
	tp, ts := InjectTraceContext(ctx)
	if tp == "" {
		return headers
	}
	if headers == nil {
		headers = amqp091.Table{}
	}
	headers[TraceparentKey] = tp
	if ts != "" {
		headers[TracestateKey] = ts
	} else {
		delete(headers, TracestateKey)
	}
	return headers
}

// ExtractAMQPHeaders extracts W3C traceparent and bounded tracestate from AMQP
// headers onto ctx.
func ExtractAMQPHeaders(ctx context.Context, headers amqp091.Table) context.Context {
	if len(headers) == 0 {
		return ctx
	}
	tp := headerString(headers, TraceparentKey)
	ts := headerString(headers, TracestateKey)
	return ExtractTraceContext(ctx, tp, ts)
}

// PriorSpanContextFromHeaders parses x-prior-span-context (a W3C traceparent
// string) from AMQP headers into a valid SpanContext if present.
func PriorSpanContextFromHeaders(headers amqp091.Table) (trace.SpanContext, bool) {
	raw := headerString(headers, PriorSpanContextHeader)
	if raw == "" {
		return trace.SpanContext{}, false
	}
	extracted := ExtractTraceContext(context.Background(), raw, "")
	sc := trace.SpanContextFromContext(extracted)
	if !sc.IsValid() {
		return trace.SpanContext{}, false
	}
	return sc, true
}

// RetryCountFromHeaders reads x-retry-count from AMQP headers if present and
// non-negative.
func RetryCountFromHeaders(headers amqp091.Table) (int, bool) {
	if len(headers) == 0 {
		return 0, false
	}
	val, ok := headerLookup(headers, RetryCountHeader)
	if !ok {
		return 0, false
	}
	switch v := val.(type) {
	case int:
		return v, v >= 0
	case int32:
		return int(v), v >= 0
	case int64:
		return int(v), v >= 0
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(v))
		return n, err == nil && n >= 0
	default:
		return 0, false
	}
}

func headerLookup(headers amqp091.Table, key string) (any, bool) {
	if v, ok := headers[key]; ok {
		return v, true
	}
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func headerString(headers amqp091.Table, key string) string {
	val, ok := headerLookup(headers, key)
	if !ok {
		return ""
	}
	switch v := val.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	default:
		return ""
	}
}
