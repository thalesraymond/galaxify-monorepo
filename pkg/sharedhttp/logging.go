package sharedhttp

import (
	"context"
	"log/slog"

	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

// NewSlogHandler wraps inner so context-aware log records include trace_id,
// span_id, and request_id whenever present in ctx.
func NewSlogHandler(inner slog.Handler) slog.Handler {
	if inner == nil {
		return nil
	}
	return &requestContextSlogHandler{
		inner: telemetry.NewSlogHandler(inner),
	}
}

type requestContextSlogHandler struct {
	inner slog.Handler
}

func (h *requestContextSlogHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.inner.Enabled(ctx, level)
}

func (h *requestContextSlogHandler) Handle(ctx context.Context, r slog.Record) error {
	if reqID := RequestIDFromContext(ctx); reqID != "" {
		r = r.Clone()
		r.AddAttrs(slog.String("request_id", reqID))
	}
	return h.inner.Handle(ctx, r)
}

func (h *requestContextSlogHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &requestContextSlogHandler{inner: h.inner.WithAttrs(attrs)}
}

func (h *requestContextSlogHandler) WithGroup(name string) slog.Handler {
	return &requestContextSlogHandler{inner: h.inner.WithGroup(name)}
}
