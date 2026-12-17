package events

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rabbitmq/amqp091-go"
)

type publishedRetry struct {
	exchange   string
	routingKey string
	msg        amqp091.Publishing
}

type recordingRetryPublisher struct {
	mu        sync.Mutex
	published []publishedRetry
	err       error
	closed    bool
}

func (r *recordingRetryPublisher) PublishRetry(_ context.Context, exchange, routingKey string, msg amqp091.Publishing) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return r.err
	}
	r.published = append(r.published, publishedRetry{
		exchange:   exchange,
		routingKey: routingKey,
		msg:        msg,
	})
	return nil
}

func (r *recordingRetryPublisher) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	return nil
}

func (r *recordingRetryPublisher) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.published)
}

func (r *recordingRetryPublisher) last() publishedRetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.published[len(r.published)-1]
}

type fakeRetryConfirmChannel struct {
	mu          sync.Mutex
	confirmErr  error
	publishErr  error
	confirmAck  bool
	closeNotify bool
	closed      bool
	published   []publishedRetry
	confirms    chan amqp091.Confirmation
}

func newFakeRetryConfirmChannel(ack bool) *fakeRetryConfirmChannel {
	return &fakeRetryConfirmChannel{confirmAck: ack}
}

func (f *fakeRetryConfirmChannel) ExchangeDeclare(_, _ string, _, _, _, _ bool, _ amqp091.Table) error {
	return nil
}

func (f *fakeRetryConfirmChannel) QueueDeclare(name string, _, _, _, _ bool, _ amqp091.Table) (amqp091.Queue, error) {
	return amqp091.Queue{Name: name}, nil
}

func (f *fakeRetryConfirmChannel) QueueBind(_, _, _ string, _ bool, _ amqp091.Table) error {
	return nil
}

func (f *fakeRetryConfirmChannel) Confirm(_ bool) error {
	return f.confirmErr
}

func (f *fakeRetryConfirmChannel) GetNextPublishSeqNo() uint64 {
	return 1
}

func (f *fakeRetryConfirmChannel) NotifyPublish(confirm chan amqp091.Confirmation) chan amqp091.Confirmation {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.confirms = confirm
	return confirm
}

func (f *fakeRetryConfirmChannel) Publish(exchange, key string, _, _ bool, msg amqp091.Publishing) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.publishErr != nil {
		return f.publishErr
	}
	f.published = append(f.published, publishedRetry{
		exchange:   exchange,
		routingKey: key,
		msg:        msg,
	})
	if f.confirms != nil {
		if f.closeNotify {
			close(f.confirms)
			f.confirms = nil
		} else {
			f.confirms <- amqp091.Confirmation{DeliveryTag: uint64(len(f.published)), Ack: f.confirmAck}
		}
	}
	return nil
}

func (f *fakeRetryConfirmChannel) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func TestConfirmedRetryPublisher(t *testing.T) {
	t.Run("requires non-nil opener", func(t *testing.T) {
		if _, err := NewConfirmedRetryPublisher(nil); err == nil {
			t.Fatal("expected error for nil opener")
		}
	})

	t.Run("publishes with confirmation and reopens after failure", func(t *testing.T) {
		ch1 := newFakeRetryConfirmChannel(false) // negative confirm
		ch2 := newFakeRetryConfirmChannel(true)  // positive confirm
		opens := 0

		pub, err := NewConfirmedRetryPublisher(func() (PublisherChannel, error) {
			opens++
			if opens == 1 {
				return ch1, nil
			}
			return ch2, nil
		})
		if err != nil {
			t.Fatalf("NewConfirmedRetryPublisher returned error: %v", err)
		}
		defer pub.Close()

		// First publish receives Nack from broker and closes ch1.
		err = pub.PublishRetry(context.Background(), "ship-service.retry.tier.1", "daily.completed", amqp091.Publishing{
			Body: []byte(`{"event_id":"1"}`),
		})
		if err == nil {
			t.Fatal("expected error on negative broker confirmation")
		}
		if !ch1.closed {
			t.Error("expected failed channel ch1 to be closed")
		}

		// Second publish automatically reopens ch2 and succeeds.
		err = pub.PublishRetry(context.Background(), "ship-service.retry.tier.1", "daily.completed", amqp091.Publishing{
			Body: []byte(`{"event_id":"1"}`),
		})
		if err != nil {
			t.Fatalf("expected second publish to reopen and succeed, got: %v", err)
		}
		if opens != 2 {
			t.Errorf("opens = %d, want 2", opens)
		}
		if len(ch2.published) != 1 {
			t.Errorf("ch2 published count = %d, want 1", len(ch2.published))
		}
	})
}

func TestSubscriberRetryTopologyAndDispatch(t *testing.T) {
	t.Run("declares per-service retry exchanges and fixed-TTL wait queues", func(t *testing.T) {
		ch := newFakeSubscriberChannel()
		schedule := []time.Duration{50 * time.Millisecond, 200 * time.Millisecond}
		s, err := NewSubscriber(ch, "ship-service", WithRetrySchedule(schedule))
		if err != nil {
			t.Fatalf("NewSubscriber returned error: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(ctx context.Context, eventType string, payload []byte) error { return nil })
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start returned error: %v", err)
		}

		retryEx, ok := exchangeDeclareByName(ch, "ship-service.retry")
		if !ok || retryEx.kind != "direct" || !retryEx.durable {
			t.Fatalf("expected durable direct exchange ship-service.retry, got ok=%v %+v", ok, retryEx)
		}

		wantTTLs := []int64{50, 200}
		for i, wantTTL := range wantTTLs {
			tier := i + 1
			tierExName := retryTierExchangeName("ship-service", tier)
			tierEx, ok := exchangeDeclareByName(ch, tierExName)
			if !ok || tierEx.kind != "fanout" || !tierEx.durable {
				t.Fatalf("expected durable fanout exchange %s, got ok=%v %+v", tierExName, ok, tierEx)
			}

			waitQName := retryWaitQueueName("ship-service", tier)
			waitQ, ok := queueDeclareByName(ch, waitQName)
			if !ok || !waitQ.durable {
				t.Fatalf("expected durable wait queue %s, got ok=%v %+v", waitQName, ok, waitQ)
			}
			if gotTTL := waitQ.args["x-message-ttl"]; gotTTL != wantTTL {
				t.Errorf("%s x-message-ttl = %v, want %d", waitQName, gotTTL, wantTTL)
			}
			if gotDLX := waitQ.args["x-dead-letter-exchange"]; gotDLX != "ship-service.retry" {
				t.Errorf("%s x-dead-letter-exchange = %v, want %q", waitQName, gotDLX, "ship-service.retry")
			}
			if _, hasRK := waitQ.args["x-dead-letter-routing-key"]; hasRK {
				t.Errorf("%s must not set x-dead-letter-routing-key so original event_type is preserved", waitQName)
			}
			if _, ok := queueBindByNames(ch, waitQName, tierExName); !ok {
				t.Errorf("expected %s bound to %s", waitQName, tierExName)
			}
		}

		// Service queue stays bound to galaxify.events AND binds to ship-service.retry.
		if _, ok := queueBindByNames(ch, "ship-service.daily.completed", "ship-service.retry"); !ok {
			t.Error("expected ship-service.daily.completed bound to ship-service.retry")
		}
	})

	t.Run("schedules retryable errors across tiers preserving body and headers", func(t *testing.T) {
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithRetrySchedule([]time.Duration{10 * time.Millisecond, 50 * time.Millisecond}),
			WithRetryPublisher(rp),
		)
		if err != nil {
			t.Fatalf("NewSubscriber returned error: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(ctx context.Context, eventType string, payload []byte) error {
			return Retryable(errors.New("ship not provisioned\nyet"))
		})

		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start returned error: %v", err)
		}

		// Attempt 0 -> tier 1
		rec1 := newFakeAcknowledger()
		body := []byte(`{"event_id":"11111111-1111-1111-1111-111111111111","event_type":"daily.completed","occurred_at":"2026-12-17T00:00:00Z","payload":{}}`)
		ch.deliveries <- amqp091.Delivery{
			RoutingKey:  "daily.completed",
			ContentType: "application/json",
			Body:        body,
			Headers: amqp091.Table{
				"x-request-id": "req-123",
				"traceparent":  "00-abc-def-01",
			},
			Acknowledger: rec1,
		}

		<-rec1.acked
		if rp.count() != 1 {
			t.Fatalf("expected 1 retry publish, got %d", rp.count())
		}
		p1 := rp.last()
		if p1.exchange != "ship-service.retry.tier.1" {
			t.Errorf("tier 1 exchange = %q, want %q", p1.exchange, "ship-service.retry.tier.1")
		}
		if p1.routingKey != "daily.completed" {
			t.Errorf("routingKey = %q, want %q", p1.routingKey, "daily.completed")
		}
		if p1.msg.DeliveryMode != amqp091.Persistent {
			t.Errorf("DeliveryMode = %d, want Persistent", p1.msg.DeliveryMode)
		}
		if string(p1.msg.Body) != string(body) {
			t.Errorf("Body mutated: got %s, want %s", p1.msg.Body, body)
		}
		if p1.msg.Headers["x-request-id"] != "req-123" || p1.msg.Headers["traceparent"] != "00-abc-def-01" {
			t.Errorf("expected incoming headers preserved, got %+v", p1.msg.Headers)
		}
		if p1.msg.Headers["x-retry-count"] != int32(1) {
			t.Errorf("x-retry-count = %v, want int32(1)", p1.msg.Headers["x-retry-count"])
		}
		if p1.msg.Headers["x-origin-queue"] != "ship-service.daily.completed" {
			t.Errorf("x-origin-queue = %v, want ship-service.daily.completed", p1.msg.Headers["x-origin-queue"])
		}
		firstFailAt, ok := p1.msg.Headers["x-first-failure-at"].(string)
		if !ok || firstFailAt == "" {
			t.Fatalf("expected non-empty x-first-failure-at, got %v", p1.msg.Headers["x-first-failure-at"])
		}
		lastErr, _ := p1.msg.Headers["x-last-error"].(string)
		if strings.Contains(lastErr, "\n") {
			t.Errorf("expected sanitized x-last-error without newlines, got %q", lastErr)
		}

		// Attempt 1 -> tier 2, preserving x-first-failure-at
		rec2 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{
			RoutingKey:   "daily.completed",
			Body:         body,
			Headers:      p1.msg.Headers,
			Acknowledger: rec2,
		}
		<-rec2.acked
		p2 := rp.last()
		if p2.exchange != "ship-service.retry.tier.2" {
			t.Errorf("tier 2 exchange = %q, want %q", p2.exchange, "ship-service.retry.tier.2")
		}
		if p2.msg.Headers["x-retry-count"] != int32(2) {
			t.Errorf("x-retry-count = %v, want int32(2)", p2.msg.Headers["x-retry-count"])
		}
		if p2.msg.Headers["x-first-failure-at"] != firstFailAt {
			t.Errorf("x-first-failure-at changed: got %v, want %v", p2.msg.Headers["x-first-failure-at"], firstFailAt)
		}

		// Attempt 2 -> budget exhausted -> Nack(false, false) to DLX
		rec3 := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{
			RoutingKey:   "daily.completed",
			Body:         body,
			Headers:      p2.msg.Headers,
			Acknowledger: rec3,
		}
		<-rec3.nacked
		if rec3.requeue {
			t.Error("expected exhausted retry to nack with requeue=false to DLX")
		}
		if rp.count() != 2 {
			t.Errorf("expected no extra retry publish on exhaustion, got %d", rp.count())
		}
	})

	t.Run("non-retryable error dead-letters immediately without retry publish", func(t *testing.T) {
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
			WithRetryPublisher(rp),
		)
		if err != nil {
			t.Fatalf("NewSubscriber returned error: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(ctx context.Context, eventType string, payload []byte) error {
			return NonRetryable(errors.New("invalid payload"))
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start returned error: %v", err)
		}

		rec := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{}`), Acknowledger: rec}
		<-rec.nacked
		if rec.requeue {
			t.Error("expected non-retryable error to nack with requeue=false")
		}
		if rp.count() != 0 {
			t.Errorf("expected 0 retry publishes for non-retryable error, got %d", rp.count())
		}
	})

	t.Run("requeues source delivery when retry publish fails", func(t *testing.T) {
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{err: errors.New("broker confirm failed")}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
			WithRetryPublisher(rp),
			WithRetryPublishBackoff(1*time.Millisecond),
		)
		if err != nil {
			t.Fatalf("NewSubscriber returned error: %v", err)
		}
		defer shutdownSubscriber(t, s)

		s.On("daily.completed", func(ctx context.Context, eventType string, payload []byte) error {
			return Retryable(errors.New("transient error"))
		})
		if err := s.Start(context.Background()); err != nil {
			t.Fatalf("Start returned error: %v", err)
		}

		rec := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{}`), Acknowledger: rec}
		<-rec.nacked
		if !rec.requeue {
			t.Error("expected requeue=true when retry publish fails so message is not lost")
		}
	})

	t.Run("requeues without retry burn when handler fails during shutdown", func(t *testing.T) {
		ch := newFakeSubscriberChannel()
		rp := &recordingRetryPublisher{}
		s, err := NewSubscriber(
			ch,
			"ship-service",
			WithRetrySchedule([]time.Duration{10 * time.Millisecond}),
			WithRetryPublisher(rp),
		)
		if err != nil {
			t.Fatalf("NewSubscriber returned error: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		handlerStarted := make(chan struct{})
		s.On("daily.completed", func(hCtx context.Context, eventType string, payload []byte) error {
			close(handlerStarted)
			<-hCtx.Done()
			return Retryable(hCtx.Err())
		})
		if err := s.Start(ctx); err != nil {
			t.Fatalf("Start returned error: %v", err)
		}

		rec := newFakeAcknowledger()
		ch.deliveries <- amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{}`), Acknowledger: rec}
		<-handlerStarted

		cancel()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), time.Second)
		defer shutdownCancel()
		if err := s.Shutdown(shutdownCtx); err != nil {
			t.Fatalf("Shutdown returned error: %v", err)
		}

		<-rec.nacked
		if !rec.requeue {
			t.Error("expected requeue=true during shutdown without burning retry budget")
		}
		if rp.count() != 0 {
			t.Errorf("expected 0 retry publishes during shutdown, got %d", rp.count())
		}
	})
}
