package events

import (
	"log/slog"
	"slices"
	"time"
)

var defaultRetrySchedule = []time.Duration{
	1 * time.Second,
	5 * time.Second,
	15 * time.Second,
	60 * time.Second,
	180 * time.Second,
}

const defaultRetryPublishBackoff = 250 * time.Millisecond

// Option configures a Publisher, Subscriber, or NewIdempotentHandler.
type Option func(*options)

type options struct {
	logger              *slog.Logger
	retrySchedule       []time.Duration
	retryChannelOpener  RetryChannelOpener
	retryPublisher      RetryPublisher
	retryPublishBackoff time.Duration
	schemaValidator     SchemaValidator
}

// WithLogger sets the logger used by the Publisher, Subscriber, or consumer pipeline.
// Defaults to slog.Default() when not provided.
func WithLogger(logger *slog.Logger) Option {
	return func(o *options) {
		o.logger = logger
	}
}

// WithRetrySchedule overrides the Subscriber's delayed retry tier durations.
// By default, Subscriber uses 5 tiers: 1s, 5s, 15s, 60s, 180s.
// Passing an empty slice disables retries (all handler errors dead-letter on attempt 1).
func WithRetrySchedule(delays []time.Duration) Option {
	return func(o *options) {
		if delays == nil {
			o.retrySchedule = []time.Duration{}
			return
		}
		o.retrySchedule = slices.Clone(delays)
	}
}

// WithRetryChannelOpener configures the Subscriber with a factory for opening
// a dedicated publisher-confirm channel used to publish retryable failures to
// per-service wait queues.
func WithRetryChannelOpener(opener RetryChannelOpener) Option {
	return func(o *options) {
		o.retryChannelOpener = opener
	}
}

// WithRetryPublisher injects a custom RetryPublisher implementation (primarily for tests).
func WithRetryPublisher(publisher RetryPublisher) Option {
	return func(o *options) {
		o.retryPublisher = publisher
	}
}

// WithRetryPublishBackoff sets the bounded pause before requeuing a delivery
// when publishing or confirming a retry copy fails.
func WithRetryPublishBackoff(backoff time.Duration) Option {
	return func(o *options) {
		o.retryPublishBackoff = backoff
	}
}

// WithSchemaValidation enables pre-transaction JSON Schema validation for
// event envelopes, routing-key alignment (env.EventType == eventType), and
// versioned payloads inside NewIdempotentHandler. Violations return a
// NonRetryable error so malformed or incompatible deliveries dead-letter on
// attempt 1 without consuming retry budget (ADR-0018).
func WithSchemaValidation(validator SchemaValidator) Option {
	return func(o *options) {
		o.schemaValidator = validator
	}
}

// applyOptions applies the given options over the defaults.
func applyOptions(opts []Option) options {
	o := options{
		logger:              slog.Default(),
		retrySchedule:       slices.Clone(defaultRetrySchedule),
		retryPublishBackoff: defaultRetryPublishBackoff,
	}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}
