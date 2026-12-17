package telemetry

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

// TraceSlogHandler wraps an slog.Handler and enriches context-aware log records
// with trace_id and span_id whenever a valid span is present in ctx.
type TraceSlogHandler struct {
	inner slog.Handler
}

// NewSlogHandler returns an slog.Handler that appends trace_id and span_id from
// the active OpenTelemetry span in ctx.
func NewSlogHandler(inner slog.Handler) slog.Handler {
	if inner == nil {
		return nil
	}
	return &TraceSlogHandler{inner: inner}
}

func (h *TraceSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *TraceSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r = r.Clone()
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	return h.inner.Handle(ctx, r)
}

func (h *TraceSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &TraceSlogHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h *TraceSlogHandler) WithGroup(name string) slog.Handler {
	return &TraceSlogHandler{inner: h.inner.WithGroup(name)}
}
