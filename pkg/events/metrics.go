package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

const (
	eventsMeterName = "galaxify/events"

	// Metric names for event-delivery health (issue #338).
	MetricOutboxPendingCount            = "galaxify_outbox_pending_count"
	MetricOutboxOldestPendingAgeSeconds = "galaxify_outbox_oldest_pending_age_seconds"
	MetricOutboxPublishDurationSeconds  = "galaxify_outbox_publish_duration_seconds"
	MetricOutboxPublishFailuresTotal    = "galaxify_outbox_publish_failures_total"
	MetricEventConsumerRetriesTotal     = "galaxify_event_consumer_retries_total"
	MetricEventDLQMessagesTotal         = "galaxify_event_dlq_messages_total"

	// Allowed low-cardinality metric label keys.
	// Unbounded labels (player_id, user_id, event_id, request_id, trace_id,
	// raw error strings) are strictly forbidden.
	AttrService   = "service"
	AttrEventType = "event_type"
	AttrOutcome   = "outcome"
	AttrRetryTier = "retry_tier"
	AttrReason    = "reason"

	// Allowed outcome values for galaxify_outbox_publish_duration_seconds.
	OutcomeSuccess = "success"
	OutcomeError   = "error"

	// Allowed reason values for galaxify_event_dlq_messages_total.
	DLQReasonNonRetryable = "non_retryable"
	DLQReasonExhausted    = "exhausted"
	DLQReasonUnregistered = "unregistered"

	// UnknownLabelValue is used when a low-cardinality label is unset or
	// untrusted (for example, an unregistered routing key).
	UnknownLabelValue = "unknown"

	outboxBacklogQueryTimeout = 2 * time.Second
)

// OutboxPublishDurationBuckets defines the explicit histogram bucket boundaries
// (in seconds) for galaxify_outbox_publish_duration_seconds.
var OutboxPublishDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10,
}

// OutboxBacklogSnapshot captures the current pending backlog of one service outbox.
type OutboxBacklogSnapshot struct {
	PendingCount            int64
	OldestPendingAgeSeconds float64
}

// OutboxBacklogReader queries a service's outbox table for pending count and
// oldest pending age in seconds.
type OutboxBacklogReader func(ctx context.Context) (OutboxBacklogSnapshot, error)

// RegisterOutboxMetrics registers the observable outbox backlog gauges
// (galaxify_outbox_pending_count and galaxify_outbox_oldest_pending_age_seconds)
// on the global OpenTelemetry MeterProvider for serviceName.
//
// Each scrape executes reader once with a strict 2-second timeout. On reader
// error, the error is logged and no observation is emitted so scrape failures
// are not misreported as zero backlog. Callers must invoke Unregister on the
// returned registration before closing the database pool during shutdown.
func RegisterOutboxMetrics(serviceName string, reader OutboxBacklogReader, logger *slog.Logger) (metric.Registration, error) {
	if reader == nil {
		return nil, errors.New("outbox backlog reader is required")
	}
	service := normalizeServiceLabel(serviceName)
	if logger == nil {
		logger = slog.Default()
	}

	meter := otel.Meter(eventsMeterName)
	pendingGauge, err := meter.Int64ObservableGauge(
		MetricOutboxPendingCount,
		metric.WithDescription("Number of pending rows in the service transactional outbox."),
		metric.WithUnit("{events}"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s gauge: %w", MetricOutboxPendingCount, err)
	}

	oldestAgeGauge, err := meter.Float64ObservableGauge(
		MetricOutboxOldestPendingAgeSeconds,
		metric.WithDescription("Age in seconds of the oldest pending row in the service transactional outbox (0 when empty)."),
		metric.WithUnit("s"),
	)
	if err != nil {
		return nil, fmt.Errorf("create %s gauge: %w", MetricOutboxOldestPendingAgeSeconds, err)
	}

	serviceAttr := metric.WithAttributes(attribute.String(AttrService, service))

	reg, err := meter.RegisterCallback(func(ctx context.Context, o metric.Observer) error {
		queryCtx, cancel := context.WithTimeout(ctx, outboxBacklogQueryTimeout)
		defer cancel()

		snap, err := reader(queryCtx)
		if err != nil {
			logger.WarnContext(queryCtx, "observe outbox backlog metrics", "service", service, "error", err)
			return err
		}

		pending := max(snap.PendingCount, 0)
		oldestAge := snap.OldestPendingAgeSeconds
		if math.IsNaN(oldestAge) || math.IsInf(oldestAge, 0) || oldestAge < 0 {
			oldestAge = 0
		}

		o.ObserveInt64(pendingGauge, pending, serviceAttr)
		o.ObserveFloat64(oldestAgeGauge, oldestAge, serviceAttr)
		return nil
	}, pendingGauge, oldestAgeGauge)
	if err != nil {
		return nil, fmt.Errorf("register outbox backlog metrics callback: %w", err)
	}
	return reg, nil
}

type outboxMetricsRecorder struct {
	mu              sync.Mutex
	mp              metric.MeterProvider
	publishDuration metric.Float64Histogram
	publishFailures metric.Int64Counter
}

func (r *outboxMetricsRecorder) recordPublish(ctx context.Context, serviceName, eventType string, duration time.Duration, err error) {
	durHist, failCounter := r.instruments()
	service := normalizeServiceLabel(serviceName)
	evType := normalizeEventTypeLabel(eventType)

	outcome := OutcomeSuccess
	if err != nil {
		outcome = OutcomeError
	}

	if durHist != nil {
		durHist.Record(ctx, duration.Seconds(), metric.WithAttributes(
			attribute.String(AttrService, service),
			attribute.String(AttrEventType, evType),
			attribute.String(AttrOutcome, outcome),
		))
	}
	if err != nil && failCounter != nil {
		failCounter.Add(ctx, 1, metric.WithAttributes(
			attribute.String(AttrService, service),
			attribute.String(AttrEventType, evType),
		))
	}
}

func (r *outboxMetricsRecorder) instruments() (metric.Float64Histogram, metric.Int64Counter) {
	r.mu.Lock()
	defer r.mu.Unlock()

	mp := otel.GetMeterProvider()
	if mp == r.mp && r.publishDuration != nil && r.publishFailures != nil {
		return r.publishDuration, r.publishFailures
	}

	meter := mp.Meter(eventsMeterName)
	durHist, err := meter.Float64Histogram(
		MetricOutboxPublishDurationSeconds,
		metric.WithDescription("Duration in seconds of publishing an outbox event to RabbitMQ."),
		metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(OutboxPublishDurationBuckets...),
	)
	if err != nil {
		otel.Handle(err)
	}

	failCounter, err := meter.Int64Counter(
		MetricOutboxPublishFailuresTotal,
		metric.WithDescription("Total number of failed outbox event publish attempts."),
		metric.WithUnit("{failures}"),
	)
	if err != nil {
		otel.Handle(err)
	}

	r.mp = mp
	r.publishDuration = durHist
	r.publishFailures = failCounter
	return r.publishDuration, r.publishFailures
}

type subscriberMetricsRecorder struct {
	mu              sync.Mutex
	mp              metric.MeterProvider
	consumerRetries metric.Int64Counter
	dlqMessages     metric.Int64Counter
}

func (r *subscriberMetricsRecorder) recordRetry(ctx context.Context, serviceName, eventType string, retryTier int) {
	retryCounter, _ := r.instruments()
	if retryCounter == nil {
		return
	}
	retryCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String(AttrService, normalizeServiceLabel(serviceName)),
		attribute.String(AttrEventType, normalizeEventTypeLabel(eventType)),
		attribute.String(AttrRetryTier, strconv.Itoa(retryTier)),
	))
}

func (r *subscriberMetricsRecorder) recordDLQ(ctx context.Context, serviceName, eventType, reason string) {
	_, dlqCounter := r.instruments()
	if dlqCounter == nil {
		return
	}
	dlqCounter.Add(ctx, 1, metric.WithAttributes(
		attribute.String(AttrService, normalizeServiceLabel(serviceName)),
		attribute.String(AttrEventType, normalizeEventTypeLabel(eventType)),
		attribute.String(AttrReason, reason),
	))
}

func (r *subscriberMetricsRecorder) instruments() (metric.Int64Counter, metric.Int64Counter) {
	r.mu.Lock()
	defer r.mu.Unlock()

	mp := otel.GetMeterProvider()
	if mp == r.mp && r.consumerRetries != nil && r.dlqMessages != nil {
		return r.consumerRetries, r.dlqMessages
	}

	meter := mp.Meter(eventsMeterName)
	retryCounter, err := meter.Int64Counter(
		MetricEventConsumerRetriesTotal,
		metric.WithDescription("Total number of consumer deliveries scheduled for bounded delayed retry."),
		metric.WithUnit("{retries}"),
	)
	if err != nil {
		otel.Handle(err)
	}

	dlqCounter, err := meter.Int64Counter(
		MetricEventDLQMessagesTotal,
		metric.WithDescription("Total number of consumer deliveries routed to the dead-letter exchange."),
		metric.WithUnit("{messages}"),
	)
	if err != nil {
		otel.Handle(err)
	}

	r.mp = mp
	r.consumerRetries = retryCounter
	r.dlqMessages = dlqCounter
	return r.consumerRetries, r.dlqMessages
}

func normalizeServiceLabel(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return UnknownLabelValue
	}
	return trimmed
}

func normalizeEventTypeLabel(eventType string) string {
	trimmed := strings.TrimSpace(eventType)
	if trimmed == "" {
		return UnknownLabelValue
	}
	return trimmed
}
