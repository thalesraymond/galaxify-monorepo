package events

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const (
	headerRequestID      = "x-request-id"
	headerRetryCount     = "x-retry-count"
	headerOriginQueue    = "x-origin-queue"
	headerFirstFailureAt = "x-first-failure-at"
	headerLastError      = "x-last-error"

	maxHeaderErrorLen = 512
)

type HandlerFunc func(ctx context.Context, eventType string, payload []byte) error

// SubscriberChannel is the subset of amqp091.Channel the Subscriber needs.
// *amqp091.Channel satisfies it directly; tests can substitute a fake.
type SubscriberChannel interface {
	ExchangeDeclare(name, kind string, durable, autoDelete, internal, noWait bool, args amqp091.Table) error
	QueueDeclare(name string, durable, autoDelete, exclusive, noWait bool, args amqp091.Table) (amqp091.Queue, error)
	QueueBind(name, key, exchange string, noWait bool, args amqp091.Table) error
	Consume(queue, consumer string, autoAck, exclusive, noLocal, noWait bool, args amqp091.Table) (<-chan amqp091.Delivery, error)
	Cancel(consumer string, noWait bool) error
	Close() error
}

// Compile-time assertion that *amqp091.Channel satisfies SubscriberChannel.
var _ SubscriberChannel = (*amqp091.Channel)(nil)

type Subscriber struct {
	serviceName         string
	channel             SubscriberChannel
	handlers            map[string]HandlerFunc
	logger              *slog.Logger
	retrySchedule       []time.Duration
	retryPublisher      RetryPublisher
	retryPublishBackoff time.Duration
	metrics             subscriberMetricsRecorder

	mu           sync.RWMutex
	consumerTags []string
	wg           sync.WaitGroup
}

// NewSubscriber creates a Subscriber for the given service and declares the
// global dead-letter safety-net topology: the fanout exchange galaxify.dlx and
// the queue galaxify.dead_letters bound to it. Messages that fail processing in
// any service queue (non-retryable or after exhausting bounded retries) are
// routed there for later inspection and replay (ADR-0009, ADR-0018). All
// declarations are idempotent, so every service can run this at boot without
// coordinating with the others.
func NewSubscriber(channel SubscriberChannel, serviceName string, opts ...Option) (*Subscriber, error) {
	o := applyOptions(opts)

	retryPublisher := o.retryPublisher
	if retryPublisher == nil && o.retryChannelOpener != nil {
		rp, err := NewConfirmedRetryPublisher(o.retryChannelOpener, WithLogger(o.logger))
		if err != nil {
			return nil, err
		}
		retryPublisher = rp
	}

	s := &Subscriber{
		serviceName:         serviceName,
		channel:             channel,
		handlers:            make(map[string]HandlerFunc),
		logger:              o.logger,
		retrySchedule:       o.retrySchedule,
		retryPublisher:      retryPublisher,
		retryPublishBackoff: o.retryPublishBackoff,
	}

	if err := s.declareDeadLetterTopology(); err != nil {
		if s.retryPublisher != nil {
			_ = s.retryPublisher.Close()
		}
		return nil, err
	}

	return s, nil
}

// declareDeadLetterTopology declares galaxify.dlx and galaxify.dead_letters and
// binds the two together. The dead letters queue deliberately carries no
// x-dead-letter-exchange argument of its own, so a dead letter can never loop
// back into the DLX.
func (s *Subscriber) declareDeadLetterTopology() error {
	err := s.channel.ExchangeDeclare(
		"galaxify.dlx", // name
		"fanout",       // kind
		true,           // durable
		false,          // auto-delete
		false,          // internal
		false,          // no-wait
		nil,            // arguments
	)
	if err != nil {
		return fmt.Errorf("failed to declare dead letter exchange: %w", err)
	}

	_, err = s.channel.QueueDeclare(
		"galaxify.dead_letters", // name
		true,                    // durable
		false,                   // delete when unused
		false,                   // exclusive
		false,                   // no-wait
		nil,                     // arguments
	)
	if err != nil {
		return fmt.Errorf("failed to declare dead letters queue: %w", err)
	}

	err = s.channel.QueueBind(
		"galaxify.dead_letters", // queue name
		"",                      // routing key (a fanout exchange ignores it)
		"galaxify.dlx",          // exchange
		false,                   // no-wait
		nil,                     // arguments
	)
	if err != nil {
		return fmt.Errorf("failed to bind dead letters queue: %w", err)
	}

	return nil
}

// setupRetryTopology idempotently declares the per-service fixed-TTL wait-queue
// retry topology:
//   - <service>.retry (direct return exchange)
//   - <service>.retry.tier.<k> (fanout entry exchange preserving <event_type>)
//   - <service>.retry.wait.<k> (durable queue with fixed x-message-ttl and x-dead-letter-exchange: <service>.retry)
func (s *Subscriber) setupRetryTopology() error {
	retryExchange := retryExchangeName(s.serviceName)
	if err := s.channel.ExchangeDeclare(
		retryExchange, // name
		"direct",      // kind
		true,          // durable
		false,         // auto-delete
		false,         // internal
		false,         // no-wait
		nil,           // arguments
	); err != nil {
		return fmt.Errorf("failed to declare retry exchange %s: %w", retryExchange, err)
	}

	for i, delay := range s.retrySchedule {
		tier := i + 1
		tierExchange := retryTierExchangeName(s.serviceName, tier)
		waitQueue := retryWaitQueueName(s.serviceName, tier)

		if err := s.channel.ExchangeDeclare(
			tierExchange, // name
			"fanout",     // kind
			true,         // durable
			false,        // auto-delete
			false,        // internal
			false,        // no-wait
			nil,          // arguments
		); err != nil {
			return fmt.Errorf("failed to declare retry tier exchange %s: %w", tierExchange, err)
		}

		_, err := s.channel.QueueDeclare(
			waitQueue, // name
			true,      // durable
			false,     // delete when unused
			false,     // exclusive
			false,     // no-wait
			amqp091.Table{
				"x-message-ttl":          ttlMillis(delay),
				"x-dead-letter-exchange": retryExchange,
			},
		)
		if err != nil {
			return fmt.Errorf("failed to declare retry wait queue %s: %w", waitQueue, err)
		}

		if err := s.channel.QueueBind(
			waitQueue,    // queue name
			"",           // routing key (fanout ignores it and preserves message routing key)
			tierExchange, // exchange
			false,        // no-wait
			nil,          // arguments
		); err != nil {
			return fmt.Errorf("failed to bind retry wait queue %s: %w", waitQueue, err)
		}
	}

	return nil
}

func (s *Subscriber) On(eventType string, handler HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[eventType] = handler
}

func (s *Subscriber) Start(ctx context.Context) error {
	s.mu.RLock()
	handlers := make(map[string]HandlerFunc, len(s.handlers))
	maps.Copy(handlers, s.handlers)
	s.mu.RUnlock()

	if len(handlers) == 0 {
		s.logger.Info("No handlers registered, subscriber will not start")
		return nil
	}

	if len(s.retrySchedule) > 0 {
		if err := s.setupRetryTopology(); err != nil {
			return err
		}
	}

	for key := range handlers {
		queue, err := s.setupBrokerQueue(key)
		if err != nil {
			return err
		}

		consumerTag := fmt.Sprintf("%s.%s-%s", s.serviceName, key, uuid.NewString())
		msgs, err := s.channel.Consume(
			queue.Name,  // queue
			consumerTag, // consumer
			false,       // auto-ack
			false,       // exclusive
			false,       // no-local
			false,       // no-wait
			nil,         // args
		)

		if err != nil {
			return fmt.Errorf("failed to consume messages: %w", err)
		}

		s.mu.Lock()
		s.consumerTags = append(s.consumerTags, consumerTag)
		s.mu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			for msg := range msgs {
				s.handleDelivery(ctx, handlers, msg)
			}
		}()
	}

	return nil
}

func (s *Subscriber) handleDelivery(ctx context.Context, handlers map[string]HandlerFunc, msg amqp091.Delivery) {
	handlerCtx := ctx
	var requestID string
	if msg.Headers != nil {
		if rid, ok := msg.Headers[headerRequestID].(string); ok {
			requestID = rid
			handlerCtx = sharedhttp.WithRequestID(handlerCtx, rid)
		}
		handlerCtx = telemetry.ExtractAMQPHeaders(handlerCtx, msg.Headers)
	}

	spanOpts := []trace.SpanStartOption{
		trace.WithSpanKind(trace.SpanKindConsumer),
	}
	attrs := []attribute.KeyValue{
		attribute.String("event.type", msg.RoutingKey),
	}
	if requestID != "" {
		attrs = append(attrs, attribute.String("request_id", requestID))
	}
	if retryCount, ok := telemetry.RetryCountFromHeaders(msg.Headers); ok {
		attrs = append(attrs, attribute.Int("retry_count", retryCount))
	}
	spanOpts = append(spanOpts, trace.WithAttributes(attrs...))
	if priorSC, ok := telemetry.PriorSpanContextFromHeaders(msg.Headers); ok {
		spanOpts = append(spanOpts, trace.WithLinks(trace.Link{SpanContext: priorSC}))
	}

	handlerCtx, span := otel.Tracer("galaxify/events").Start(
		handlerCtx,
		msg.RoutingKey+" process",
		spanOpts...,
	)

	handler, ok := handlers[msg.RoutingKey]
	if !ok {
		span.End()
		// Use UnknownLabelValue for unregistered routing keys so untrusted or
		// arbitrary routing keys cannot introduce unbounded metric cardinality.
		s.metrics.recordDLQ(handlerCtx, s.serviceName, UnknownLabelValue, DLQReasonUnregistered)
		s.logger.WarnContext(handlerCtx, "No handler registered for event type",
			"event_type", msg.RoutingKey,
		)
		if nackErr := msg.Nack(false, false); nackErr != nil {
			s.logger.ErrorContext(handlerCtx, "Failed to nack message",
				"event_type", msg.RoutingKey,
				"error", nackErr,
			)
		}
		return
	}

	handlerErr := handler(handlerCtx, msg.RoutingKey, msg.Body)
	if handlerErr == nil {
		span.End()
		_ = msg.Ack(false)
		return
	}

	span.RecordError(handlerErr)
	span.SetStatus(codes.Error, handlerErr.Error())

	eventID := extractEventID(msg.Body)

	// During graceful shutdown, requeue without burning retry budget or dead-lettering.
	if ctx.Err() != nil {
		span.End()
		s.logger.WarnContext(handlerCtx, "Handler interrupted by subscriber shutdown, requeuing",
			"event_id", eventID,
			"event_type", msg.RoutingKey,
			"error", handlerErr,
		)
		_ = msg.Nack(false, true)
		return
	}

	retryable := IsRetryable(handlerErr)
	attempt := retryCountFromHeaders(msg.Headers)

	if retryable && attempt < len(s.retrySchedule) {
		if s.retryPublisher == nil {
			span.End()
			s.logger.ErrorContext(handlerCtx, "Retryable error encountered without a retry publisher, requeuing",
				"event_id", eventID,
				"event_type", msg.RoutingKey,
				"retry_count", attempt,
				"error", handlerErr,
			)
			sleepWithContext(ctx, s.retryPublishBackoff)
			_ = msg.Nack(false, true)
			return
		}

		nextTier := attempt + 1
		tierExchange := retryTierExchangeName(s.serviceName, nextTier)
		publishing := buildRetryPublishing(s.serviceName, msg, nextTier, handlerErr, span.SpanContext())

		if pubErr := s.retryPublisher.PublishRetry(handlerCtx, tierExchange, msg.RoutingKey, publishing); pubErr != nil {
			span.RecordError(pubErr)
			span.End()
			s.logger.ErrorContext(handlerCtx, "Failed to publish delayed retry, requeuing source delivery",
				"event_id", eventID,
				"event_type", msg.RoutingKey,
				"retry_count", attempt,
				"error", pubErr,
			)
			sleepWithContext(ctx, s.retryPublishBackoff)
			_ = msg.Nack(false, true)
			return
		}

		span.End()
		s.metrics.recordRetry(handlerCtx, s.serviceName, msg.RoutingKey, nextTier)
		s.logger.WarnContext(handlerCtx, "Scheduled delayed consumer retry",
			"event_id", eventID,
			"event_type", msg.RoutingKey,
			"retry_count", nextTier,
			"max_retries", len(s.retrySchedule),
			"delay", s.retrySchedule[attempt].String(),
			"error", handlerErr,
		)
		_ = msg.Ack(false)
		return
	}

	classification := DLQReasonNonRetryable
	if retryable {
		classification = DLQReasonExhausted
	}
	span.End()
	s.metrics.recordDLQ(handlerCtx, s.serviceName, msg.RoutingKey, classification)
	s.logger.ErrorContext(handlerCtx, "Handler error, dead-lettering message",
		"event_id", eventID,
		"event_type", msg.RoutingKey,
		"retry_count", attempt,
		"classification", classification,
		"error", handlerErr,
	)
	// requeue=false routes the message to galaxify.dlx and then
	// galaxify.dead_letters for inspection and replay (ADR-0009, ADR-0018).
	_ = msg.Nack(false, false)
}

func (s *Subscriber) setupBrokerQueue(eventType string) (amqp091.Queue, error) {
	queueName := fmt.Sprintf("%s.%s", s.serviceName, eventType)

	// The x-dead-letter-exchange argument routes rejected messages to the
	// global DLX instead of dropping them (ADR-0009).
	queue, err := s.channel.QueueDeclare(
		queueName, // name
		true,      // durable
		false,     // delete when unused
		false,     // exclusive
		false,     // no-wait
		amqp091.Table{"x-dead-letter-exchange": "galaxify.dlx"}, // arguments
	)

	if err != nil {
		return amqp091.Queue{}, fmt.Errorf("failed to declare queue: %w", err)
	}

	err = s.channel.QueueBind(
		queueName,         // queue name
		eventType,         // routing key
		"galaxify.events", // exchange
		false,             // no-wait
		nil,               // arguments
	)

	if err != nil {
		return amqp091.Queue{}, fmt.Errorf("failed to bind queue: %w", err)
	}

	if len(s.retrySchedule) > 0 {
		if err := s.channel.QueueBind(
			queueName,                        // queue name
			eventType,                        // routing key
			retryExchangeName(s.serviceName), // exchange
			false,                            // no-wait
			nil,                              // arguments
		); err != nil {
			return amqp091.Queue{}, fmt.Errorf("failed to bind queue to retry exchange: %w", err)
		}
	}

	return queue, nil
}

func (s *Subscriber) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	tags := s.consumerTags
	s.consumerTags = nil
	s.mu.Unlock()

	for _, tag := range tags {
		if err := s.channel.Cancel(tag, false); err != nil {
			return fmt.Errorf("failed to cancel consumer %q: %w", tag, err)
		}
	}

	// Wait for in-flight handlers to finish, or for ctx to expire.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("timed out waiting for in-flight handlers: %w", ctx.Err())
	}

	if err := s.channel.Close(); err != nil {
		return fmt.Errorf("failed to close channel: %w", err)
	}

	if s.retryPublisher != nil {
		if closeErr := s.retryPublisher.Close(); closeErr != nil {
			return fmt.Errorf("failed to close retry publisher: %w", closeErr)
		}
	}

	return nil
}

func retryExchangeName(serviceName string) string {
	return fmt.Sprintf("%s.retry", serviceName)
}

func retryTierExchangeName(serviceName string, tier int) string {
	return fmt.Sprintf("%s.retry.tier.%d", serviceName, tier)
}

func retryWaitQueueName(serviceName string, tier int) string {
	return fmt.Sprintf("%s.retry.wait.%d", serviceName, tier)
}

func ttlMillis(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	ms := d.Milliseconds()
	if ms == 0 {
		return 1
	}
	return ms
}

func retryCountFromHeaders(headers amqp091.Table) int {
	if headers == nil {
		return 0
	}
	raw, ok := headers[headerRetryCount]
	if !ok || raw == nil {
		return 0
	}
	switch v := raw.(type) {
	case int:
		return max(v, 0)
	case int8:
		return max(int(v), 0)
	case int16:
		return max(int(v), 0)
	case int32:
		return max(int(v), 0)
	case int64:
		return max(int(v), 0)
	case uint:
		return int(v)
	case uint8:
		return int(v)
	case uint16:
		return int(v)
	case uint32:
		return int(v)
	case uint64:
		return int(v)
	default:
		return 0
	}
}

func buildRetryPublishing(serviceName string, msg amqp091.Delivery, nextTier int, handlerErr error, priorSpan trace.SpanContext) amqp091.Publishing {
	var headers amqp091.Table
	if msg.Headers != nil {
		headers = maps.Clone(msg.Headers)
	} else {
		headers = make(amqp091.Table)
	}

	headers[headerRetryCount] = int32(nextTier)
	if _, ok := headers[headerOriginQueue]; !ok {
		headers[headerOriginQueue] = fmt.Sprintf("%s.%s", serviceName, msg.RoutingKey)
	}
	if _, ok := headers[headerFirstFailureAt]; !ok {
		headers[headerFirstFailureAt] = time.Now().UTC().Format(time.RFC3339Nano)
	}
	headers[headerLastError] = sanitizeHeaderError(handlerErr)
	if priorTP := telemetry.InjectTraceContextString(priorSpan); priorTP != "" {
		headers[telemetry.PriorSpanContextHeader] = priorTP
	}

	contentType := msg.ContentType
	if contentType == "" {
		contentType = "application/json"
	}

	return amqp091.Publishing{
		ContentType:  contentType,
		DeliveryMode: amqp091.Persistent,
		Headers:      headers,
		Body:         msg.Body,
	}
}

func sanitizeHeaderError(err error) string {
	if err == nil {
		return ""
	}
	s := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, err.Error())
	if len(s) > maxHeaderErrorLen {
		return s[:maxHeaderErrorLen]
	}
	return s
}

func extractEventID(body []byte) string {
	var partial struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(body, &partial); err != nil {
		return ""
	}
	return partial.EventID
}

func sleepWithContext(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
