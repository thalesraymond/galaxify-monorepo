package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

// OutboxRecord is a transport-neutral pending event claimed from a service outbox.
type OutboxRecord struct {
	ID          int64
	EventID     string
	EventType   string
	Payload     json.RawMessage
	RequestID   string
	Traceparent string
	Tracestate  string
	OccurredAt  time.Time
}

// WithTrace attaches W3C traceparent and bounded tracestate to the OutboxRecord.
func (r OutboxRecord) WithTrace(traceparent, tracestate string) OutboxRecord {
	r.Traceparent = traceparent
	r.Tracestate = telemetry.SanitizeTracestate(tracestate)
	return r
}

// NewOutboxRecord maps the common outbox columns shared by every service's
// sqlc-generated Outbox row into the transport-neutral OutboxRecord.
func NewOutboxRecord(id int64, eventID pgtype.UUID, eventType string, payload []byte, requestID string, createdAt time.Time) OutboxRecord {
	return OutboxRecord{
		ID:         id,
		EventID:    uuid.UUID(eventID.Bytes).String(),
		EventType:  eventType,
		Payload:    append(json.RawMessage(nil), payload...),
		RequestID:  requestID,
		OccurredAt: createdAt,
	}
}

// OutboxBatch owns the transaction and locked rows for one bounded drain.
type OutboxBatch interface {
	ListPending(context.Context, int32) ([]OutboxRecord, error)
	MarkPublished(context.Context, int64) error
	Commit(context.Context) error
	Rollback(context.Context) error
}

// OutboxQueries is the sqlc-generated outbox surface of a service database.
// T is that service's outbox row type.
type OutboxQueries[T any] interface {
	ListPendingOutbox(ctx context.Context, limit int32) ([]T, error)
	MarkOutboxPublished(ctx context.Context, id int64) error
}

// NewOutboxBatch adapts a service transaction and its sqlc-generated outbox
// queries to the shared drainer. toRecord maps the service-specific row type to
// the transport-neutral OutboxRecord (see NewOutboxRecord).
func NewOutboxBatch[T any](tx pgx.Tx, queries OutboxQueries[T], toRecord func(T) OutboxRecord) OutboxBatch {
	return &sqlOutboxBatch[T]{tx: tx, queries: queries, toRecord: toRecord}
}

type sqlOutboxBatch[T any] struct {
	tx       pgx.Tx
	queries  OutboxQueries[T]
	toRecord func(T) OutboxRecord
}

func (batch *sqlOutboxBatch[T]) ListPending(ctx context.Context, maxRows int32) ([]OutboxRecord, error) {
	rows, err := batch.queries.ListPendingOutbox(ctx, maxRows)
	if err != nil {
		return nil, err
	}
	records := make([]OutboxRecord, 0, len(rows))
	for _, row := range rows {
		records = append(records, batch.toRecord(row))
	}
	return records, nil
}

func (batch *sqlOutboxBatch[T]) MarkPublished(ctx context.Context, id int64) error {
	return batch.queries.MarkOutboxPublished(ctx, id)
}

func (batch *sqlOutboxBatch[T]) Commit(ctx context.Context) error   { return batch.tx.Commit(ctx) }
func (batch *sqlOutboxBatch[T]) Rollback(ctx context.Context) error { return batch.tx.Rollback(ctx) }

// OutboxBatchStarter begins a transaction used to claim an outbox batch.
type OutboxBatchStarter func(context.Context) (OutboxBatch, error)

// OutboxDrainerOption configures an OutboxDrainer.
type OutboxDrainerOption func(*OutboxDrainer)

// WithDrainerServiceName sets the low-cardinality service label attached to
// outbox publish duration and failure metrics. Defaults to "unknown" when unset.
func WithDrainerServiceName(name string) OutboxDrainerOption {
	return func(d *OutboxDrainer) {
		d.serviceName = normalizeServiceLabel(name)
	}
}

// OutboxDrainer publishes bounded batches from service-owned transactional outboxes.
type OutboxDrainer struct {
	mu          sync.Mutex
	beginBatch  OutboxBatchStarter
	publisher   EventPublisher
	logger      *slog.Logger
	serviceName string
	metrics     outboxMetricsRecorder
}

// NewOutboxDrainer creates a transactional outbox drainer.
func NewOutboxDrainer(beginBatch OutboxBatchStarter, publisher EventPublisher, logger *slog.Logger, opts ...OutboxDrainerOption) *OutboxDrainer {
	if logger == nil {
		logger = slog.Default()
	}
	d := &OutboxDrainer{
		beginBatch:  beginBatch,
		publisher:   publisher,
		logger:      logger,
		serviceName: UnknownLabelValue,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

// DrainAfterRequest triggers a bounded drain after every handled HTTP request,
// excluding internal Prometheus scrapes on /metrics so scraping never triggers
// outbox contention or inflates publish failure metrics during broker outages.
func (drainer *OutboxDrainer) DrainAfterRequest(next http.Handler, maxRows int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r)
		if r.URL != nil && r.URL.Path == "/metrics" {
			return
		}
		go drainer.Drain(context.WithoutCancel(r.Context()), maxRows)
	})
}

// DrainResult reports the outcome of one bounded outbox batch drain.
type DrainResult struct {
	Claimed   int
	Published int
	Failed    int
	Err       error
}

// Empty reports whether the batch completed with no pending rows claimed.
func (r DrainResult) Empty() bool {
	return r.Err == nil && r.Claimed == 0
}

// Succeeded reports whether the batch completed without transaction or publication errors.
func (r DrainResult) Succeeded() bool {
	return r.Err == nil && r.Failed == 0
}

// HasFailure reports whether the batch encountered a transaction error or any publication failure.
func (r DrainResult) HasFailure() bool {
	return r.Err != nil || r.Failed > 0
}

const rollbackTimeout = 2 * time.Second

// Drain publishes up to maxRows pending events and marks acknowledged rows.
func (drainer *OutboxDrainer) Drain(ctx context.Context, maxRows int32) {
	_ = drainer.DrainBatch(ctx, maxRows)
}

// DrainBatch publishes up to maxRows pending events, marks acknowledged rows,
// and returns the structured batch outcome for retry and capacity decisions.
func (drainer *OutboxDrainer) DrainBatch(ctx context.Context, maxRows int32) DrainResult {
	if maxRows <= 0 {
		return DrainResult{}
	}
	drainer.mu.Lock()
	defer drainer.mu.Unlock()

	// Strip any ambient span or request_id inherited from DrainAfterRequest's
	// triggering HTTP request so queued rows never inherit an unrelated trace.
	cleanCtx := trace.ContextWithSpan(ctx, nil)
	cleanCtx = sharedhttp.WithRequestID(cleanCtx, "")

	tracer := otel.Tracer("galaxify/events")
	drainCtx, drainSpan := tracer.Start(cleanCtx, "outbox.drain", trace.WithSpanKind(trace.SpanKindInternal))
	defer drainSpan.End()

	batch, err := drainer.beginBatch(drainCtx)
	if err != nil {
		drainSpan.RecordError(err)
		drainSpan.SetStatus(codes.Error, err.Error())
		drainer.logger.WarnContext(drainCtx, "begin outbox drain transaction", "error", err)
		return DrainResult{Err: fmt.Errorf("begin outbox drain transaction: %w", err)}
	}
	defer func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(drainCtx), rollbackTimeout)
		defer cancel()
		_ = batch.Rollback(rollbackCtx)
	}()

	records, err := batch.ListPending(drainCtx, maxRows)
	if err != nil {
		drainSpan.RecordError(err)
		drainSpan.SetStatus(codes.Error, err.Error())
		drainer.logger.WarnContext(drainCtx, "list pending outbox events", "error", err)
		return DrainResult{Err: fmt.Errorf("list pending outbox events: %w", err)}
	}
	drainSpan.SetAttributes(attribute.Int("outbox.batch_size", len(records)))

	result := DrainResult{Claimed: len(records)}
	for _, record := range records {
		rowCtx := trace.ContextWithSpan(drainCtx, nil)
		rowCtx = sharedhttp.WithRequestID(rowCtx, record.RequestID)
		rowCtx = telemetry.ExtractTraceContext(rowCtx, record.Traceparent, record.Tracestate)

		if record.Traceparent != "" && !trace.SpanContextFromContext(rowCtx).IsValid() {
			drainer.logger.DebugContext(rowCtx, "ignoring invalid outbox traceparent",
				"event_id", record.EventID,
				"event_type", record.EventType,
			)
		}

		attrs := []attribute.KeyValue{
			attribute.String("event.id", record.EventID),
			attribute.String("event.type", record.EventType),
		}
		if record.RequestID != "" {
			attrs = append(attrs, attribute.String("request_id", record.RequestID))
		}

		publishCtx, pubSpan := tracer.Start(
			rowCtx,
			record.EventType+" publish",
			trace.WithSpanKind(trace.SpanKindProducer),
			trace.WithLinks(trace.Link{SpanContext: drainSpan.SpanContext()}),
			trace.WithAttributes(attrs...),
		)

		publishStart := time.Now()
		err := drainer.publisher.Publish(publishCtx, record.EventType, record.Payload, WithEventID(record.EventID), WithOccurredAt(record.OccurredAt))
		drainer.metrics.recordPublish(publishCtx, drainer.serviceName, record.EventType, time.Since(publishStart), err)
		if err != nil {
			pubSpan.RecordError(err)
			pubSpan.SetStatus(codes.Error, err.Error())
			pubSpan.End()
			drainer.logger.WarnContext(publishCtx, "publish outbox event", "event_id", record.EventID, "event_type", record.EventType, "error", err)
			result.Failed++
			continue
		}
		pubSpan.End()

		if err := batch.MarkPublished(drainCtx, record.ID); err != nil {
			drainSpan.RecordError(err)
			drainSpan.SetStatus(codes.Error, err.Error())
			drainer.logger.WarnContext(drainCtx, "mark outbox event published", "event_id", record.EventID, "error", err)
			result.Err = fmt.Errorf("mark outbox event published: %w", err)
			return result
		}
		result.Published++
	}
	if err := batch.Commit(drainCtx); err != nil {
		drainSpan.RecordError(err)
		drainSpan.SetStatus(codes.Error, err.Error())
		drainer.logger.WarnContext(drainCtx, "commit outbox drain transaction", "error", err)
		result.Err = fmt.Errorf("commit outbox drain transaction: %w", err)
		return result
	}
	return result
}
