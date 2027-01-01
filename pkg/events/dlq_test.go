package events

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rabbitmq/amqp091-go"
)

type fakeAck struct {
	mu      sync.Mutex
	onAck   func(tag uint64, multiple bool) error
	acks    []uint64
	nacks   []fakeNack
	rejects []uint64
}

type fakeNack struct {
	tag      uint64
	multiple bool
	requeue  bool
}

func (a *fakeAck) Ack(tag uint64, multiple bool) error {
	a.mu.Lock()
	a.acks = append(a.acks, tag)
	cb := a.onAck
	a.mu.Unlock()
	if cb != nil {
		return cb(tag, multiple)
	}
	return nil
}

func (a *fakeAck) Nack(tag uint64, multiple, requeue bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nacks = append(a.nacks, fakeNack{tag: tag, multiple: multiple, requeue: requeue})
	return nil
}

func (a *fakeAck) Reject(tag uint64, _ bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rejects = append(a.rejects, tag)
	return nil
}

func (a *fakeAck) ackCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.acks)
}

func (a *fakeAck) nackCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.nacks)
}

func (a *fakeAck) rejectCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.rejects)
}

type fakeDLQChannel struct {
	mu           sync.Mutex
	messages     []amqp091.Delivery
	getAutoAcks  []bool
	getQueues    []string
	getErrAtCall int // 1-based; 0 means none
	getErr       error
	closed       bool
	acks         *fakeAck
}

func newFakeDLQChannel(msgs ...amqp091.Delivery) *fakeDLQChannel {
	ack := &fakeAck{}
	cloned := make([]amqp091.Delivery, len(msgs))
	for i, m := range msgs {
		if m.DeliveryTag == 0 {
			m.DeliveryTag = uint64(i + 1)
		}
		if m.Acknowledger == nil {
			m.Acknowledger = ack
		}
		cloned[i] = m
	}
	return &fakeDLQChannel{messages: cloned, acks: ack}
}

func (f *fakeDLQChannel) Get(queue string, autoAck bool) (amqp091.Delivery, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getQueues = append(f.getQueues, queue)
	f.getAutoAcks = append(f.getAutoAcks, autoAck)
	if f.getErrAtCall > 0 && len(f.getQueues) == f.getErrAtCall {
		return amqp091.Delivery{}, false, f.getErr
	}
	if len(f.messages) == 0 {
		return amqp091.Delivery{}, false, nil
	}
	msg := f.messages[0]
	f.messages = f.messages[1:]
	return msg, true, nil
}

func (f *fakeDLQChannel) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

type fakeReplayPublisher struct {
	mu        sync.Mutex
	published []publishedRetry
	failAt    int // 1-based; 0 means never
	failErr   error
	onPublish func(exchange, routingKey string, msg amqp091.Publishing) error
	closed    bool
}

func (p *fakeReplayPublisher) PublishRetry(_ context.Context, exchange, routingKey string, msg amqp091.Publishing) error {
	p.mu.Lock()
	call := len(p.published) + 1
	fail := p.failAt > 0 && call == p.failAt
	failErr := p.failErr
	cb := p.onPublish
	if !fail {
		p.published = append(p.published, publishedRetry{
			exchange:   exchange,
			routingKey: routingKey,
			msg:        msg,
		})
	}
	p.mu.Unlock()
	if fail {
		return failErr
	}
	if cb != nil {
		return cb(exchange, routingKey, msg)
	}
	return nil
}

func (p *fakeReplayPublisher) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	return nil
}

func makeEnvelopeDelivery(routingKey, eventID, eventType string, occurredAt time.Time, payload any, headers amqp091.Table) amqp091.Delivery {
	rawPayload, _ := json.Marshal(payload)
	body, _ := json.Marshal(Envelope{
		EventId:    eventID,
		EventType:  eventType,
		OccurredAt: occurredAt,
		Version:    1,
		Payload:    rawPayload,
	})
	return amqp091.Delivery{
		RoutingKey:  routingKey,
		ContentType: "application/json",
		Headers:     headers,
		Body:        body,
	}
}

func TestRedactPayloadAllowlist(t *testing.T) {
	t.Run("preserves allowlisted fields and redacts PII and unknown fields", func(t *testing.T) {
		body := []byte(`{
			"version": 2,
			"user_id": "11111111-1111-4111-8111-111111111111",
			"daily_id": "22222222-2222-4222-8222-222222222222",
			"expedition_id": "33333333-3333-4333-8333-333333333333",
			"difficulty": "HARD",
			"outcome": "SUCCESS",
			"resolve_at": "2027-01-01T12:00:00Z",
			"reward_materials": 15,
			"damage_amount": 10,
			"hull_health": 85,
			"materials_balance": 120,
			"revision": 9007199254740993,
			"materials_invested": 25,
			"success_chance": 0.75,
			"materials_reward": 50,
			"email": "alice@example.com",
			"username": "alice_secret",
			"future_token": "tok_live_12345",
			"nested_pii": {"ssn": "123-45-6789"},
			"secret_pin": 9999
		}`)

		redacted := RedactPayload("user.created", body)
		if redacted.Malformed {
			t.Fatalf("expected valid payload, got malformed: %+v", redacted)
		}

		// Safe fields preserved verbatim.
		if got := redacted.Fields["user_id"]; got != "11111111-1111-4111-8111-111111111111" {
			t.Errorf("user_id = %v, want preserved UUID", got)
		}
		if got := redacted.Fields["difficulty"]; got != "HARD" {
			t.Errorf("difficulty = %v, want HARD", got)
		}
		if got := redacted.Fields["revision"]; got != json.Number("9007199254740993") {
			t.Errorf("revision = %v (%T), want json.Number(9007199254740993)", got, got)
		}

		// All non-allowlisted fields redacted.
		for _, secretKey := range []string{"email", "username", "future_token", "nested_pii", "secret_pin"} {
			if got := redacted.Fields[secretKey]; got != RedactedValue {
				t.Errorf("field %q = %v, want %q", secretKey, got, RedactedValue)
			}
		}

		encoded, err := json.Marshal(redacted)
		if err != nil {
			t.Fatalf("marshal redacted payload: %v", err)
		}
		for _, leak := range []string{"alice@example.com", "alice_secret", "tok_live_12345", "123-45-6789", "9999"} {
			if strings.Contains(string(encoded), leak) {
				t.Errorf("redacted output leaked %q: %s", leak, string(encoded))
			}
		}
	})

	t.Run("redacts nested object unexpectedly placed under allowlisted key", func(t *testing.T) {
		body := []byte(`{"user_id": {"email": "alice@example.com"}}`)
		redacted := RedactPayload("user.created", body)
		if redacted.Fields["user_id"] != RedactedValue {
			t.Errorf("expected nested object under allowlisted key to be redacted, got %v", redacted.Fields["user_id"])
		}
	})

	t.Run("malformed non-JSON outputs length sha256 prefix and sanitized preview", func(t *testing.T) {
		raw := []byte("bad\x00\x07\n\xffpayload-" + strings.Repeat("x", 200))
		sum := sha256.Sum256(raw)
		wantPrefix := fmt.Sprintf("%x", sum[:8])

		redacted := RedactPayload("daily.completed", raw)
		if !redacted.Malformed {
			t.Fatal("expected Malformed=true for non-JSON body")
		}
		if redacted.ByteLength != len(raw) {
			t.Errorf("ByteLength = %d, want %d", redacted.ByteLength, len(raw))
		}
		if redacted.SHA256Prefix != wantPrefix {
			t.Errorf("SHA256Prefix = %q, want %q", redacted.SHA256Prefix, wantPrefix)
		}
		if len(redacted.Preview) > maxMalformedPreviewLen {
			t.Errorf("Preview len = %d, want <= %d", len(redacted.Preview), maxMalformedPreviewLen)
		}
		for i := 0; i < len(redacted.Preview); i++ {
			b := redacted.Preview[i]
			if b < 0x20 || b > 0x7e {
				t.Errorf("Preview contains non-printable/non-ASCII byte 0x%02x at index %d", b, i)
			}
		}
	})

	t.Run("non-object JSON and empty body are marked malformed", func(t *testing.T) {
		for _, raw := range [][]byte{nil, []byte(""), []byte("   "), []byte(`["secret"]`), []byte(`"secret"`)} {
			r := RedactPayload("user.created", raw)
			if !r.Malformed {
				t.Errorf("expected Malformed=true for %q", string(raw))
			}
		}
	})
}

func TestResolveReplayTarget(t *testing.T) {
	tests := []struct {
		name         string
		msg          amqp091.Delivery
		mode         TargetMode
		wantExchange string
		wantKey      string
		wantErr      bool
	}{
		{
			name: "x-origin-queue with dotted routing key",
			msg: makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Now(), map[string]any{}, amqp091.Table{
				headerOriginQueue: "ship-service.daily.completed",
			}),
			mode:         TargetOrigin,
			wantExchange: "ship-service.retry",
			wantKey:      "daily.completed",
		},
		{
			name: "x-origin-queue with multi-dot service suffix",
			msg: makeEnvelopeDelivery("ship.status_updated", uuid.NewString(), "ship.status_updated", time.Now(), map[string]any{}, amqp091.Table{
				headerOriginQueue: "expedition-service.ship.status_updated",
			}),
			mode:         TargetOrigin,
			wantExchange: "expedition-service.retry",
			wantKey:      "ship.status_updated",
		},
		{
			name: "x-death[0].queue fallback for attempt-1 non-retryable rejection",
			msg: makeEnvelopeDelivery("expedition.launched", uuid.NewString(), "expedition.launched", time.Now(), map[string]any{}, amqp091.Table{
				headerDeath: []any{
					amqp091.Table{
						"queue":  "ship-service.expedition.launched",
						"reason": "rejected",
						"count":  int64(1),
					},
				},
			}),
			mode:         TargetOrigin,
			wantExchange: "ship-service.retry",
			wantKey:      "expedition.launched",
		},
		{
			name: "x-origin-queue wins over x-death[0].queue",
			msg: makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Now(), map[string]any{}, amqp091.Table{
				headerOriginQueue: "daily-service.daily.completed",
				headerDeath: []any{
					amqp091.Table{"queue": "ship-service.daily.completed"},
				},
			}),
			mode:         TargetOrigin,
			wantExchange: "daily-service.retry",
			wantKey:      "daily.completed",
		},
		{
			name: "wait queue origin resolves to service retry exchange",
			msg: makeEnvelopeDelivery("daily.missed", uuid.NewString(), "daily.missed", time.Now(), map[string]any{}, amqp091.Table{
				headerDeath: []any{
					amqp091.Table{"queue": "ship-service.retry.wait.2"},
				},
			}),
			mode:         TargetOrigin,
			wantExchange: "ship-service.retry",
			wantKey:      "daily.missed",
		},
		{
			name:         "no origin falls back to galaxify.events",
			msg:          makeEnvelopeDelivery("unmapped.event", uuid.NewString(), "unmapped.event", time.Now(), map[string]any{}, nil),
			mode:         TargetOrigin,
			wantExchange: DefaultEventsExchange,
			wantKey:      "unmapped.event",
		},
		{
			name: "galaxify.dead_letters in x-death is ignored as service origin",
			msg: makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Now(), map[string]any{}, amqp091.Table{
				headerDeath: []any{
					amqp091.Table{"queue": DefaultDLQQueue},
				},
			}),
			mode:         TargetOrigin,
			wantExchange: DefaultEventsExchange,
			wantKey:      "daily.completed",
		},
		{
			name: "explicit target events overrides origin",
			msg: makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Now(), map[string]any{}, amqp091.Table{
				headerOriginQueue: "ship-service.daily.completed",
			}),
			mode:         TargetEvents,
			wantExchange: DefaultEventsExchange,
			wantKey:      "daily.completed",
		},
		{
			name: "missing AMQP routing key falls back to envelope event_type",
			msg: makeEnvelopeDelivery("", uuid.NewString(), "user.created", time.Now(), map[string]any{}, amqp091.Table{
				headerOriginQueue: "daily-service.user.created",
			}),
			mode:         TargetOrigin,
			wantExchange: "daily-service.retry",
			wantKey:      "user.created",
		},
		{
			name: "missing both routing key and envelope event_type fails",
			msg: amqp091.Delivery{
				RoutingKey: "",
				Body:       []byte(`not json`),
			},
			mode:    TargetOrigin,
			wantErr: true,
		},
		{
			name:    "invalid target mode fails",
			msg:     makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Now(), map[string]any{}, nil),
			mode:    TargetMode("bogus"),
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ex, key, err := ResolveReplayTarget(tc.msg, tc.mode)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got exchange=%q key=%q", ex, key)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if ex != tc.wantExchange || key != tc.wantKey {
				t.Errorf("got (%q, %q), want (%q, %q)", ex, key, tc.wantExchange, tc.wantKey)
			}
		})
	}
}

func TestInspectDLQ(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	m1 := makeEnvelopeDelivery("user.created", uuid.NewString(), "user.created", now, map[string]any{
		"version":  1,
		"user_id":  "u-1",
		"email":    "secret@example.com",
		"username": "secret_user",
	}, amqp091.Table{
		headerOriginQueue:    "daily-service.user.created",
		headerRetryCount:     int32(5),
		headerFirstFailureAt: now.Add(-2 * time.Minute).Format(time.RFC3339Nano),
		headerLastError:      "db timeout",
		headerRequestID:      "req-123",
		headerDeath: []any{
			amqp091.Table{
				"queue":        "daily-service.user.created",
				"exchange":     "galaxify.dlx",
				"reason":       "rejected",
				"count":        int64(1),
				"routing-keys": []any{"user.created"},
			},
		},
	})
	m2 := amqp091.Delivery{
		RoutingKey: "daily.completed",
		Body:       []byte("{corrupt\x01payload"),
	}
	m3 := makeEnvelopeDelivery("daily.missed", uuid.NewString(), "daily.missed", now, map[string]any{"damage_amount": 5}, nil)

	ch := newFakeDLQChannel(m1, m2, m3)
	res, err := InspectDLQ(t.Context(), ch, InspectOptions{
		Queue: DefaultDLQQueue,
		Limit: 2,
	})
	if err != nil {
		t.Fatalf("InspectDLQ: %v", err)
	}
	if !ch.closed {
		t.Error("expected InspectDLQ to close channel")
	}
	if ch.acks.ackCount() != 0 || ch.acks.nackCount() != 0 || ch.acks.rejectCount() != 0 {
		t.Errorf("expected zero ack/nack/reject calls, got ack=%d nack=%d reject=%d",
			ch.acks.ackCount(), ch.acks.nackCount(), ch.acks.rejectCount())
	}
	for i, autoAck := range ch.getAutoAcks {
		if autoAck {
			t.Errorf("call %d used autoAck=true, want false", i)
		}
	}
	if len(res.Messages) != 2 {
		t.Fatalf("expected 2 inspected messages (bounded by limit), got %d", len(res.Messages))
	}
	if !res.Truncated {
		t.Error("expected Truncated=true when limit reached")
	}

	rawJSON, _ := json.Marshal(res)
	if strings.Contains(string(rawJSON), "secret@example.com") || strings.Contains(string(rawJSON), "secret_user") {
		t.Fatalf("inspect output leaked PII: %s", string(rawJSON))
	}
	if res.Messages[0].OriginQueue != "daily-service.user.created" {
		t.Errorf("msg[0].OriginQueue = %q", res.Messages[0].OriginQueue)
	}
	if res.Messages[0].RetryCount != 5 {
		t.Errorf("msg[0].RetryCount = %d, want 5", res.Messages[0].RetryCount)
	}
	if len(res.Messages[0].Death) != 1 || res.Messages[0].Death[0].Queue != "daily-service.user.created" {
		t.Errorf("msg[0].Death = %+v", res.Messages[0].Death)
	}
	if !res.Messages[1].Malformed || !res.Messages[1].Payload.Malformed {
		t.Errorf("expected msg[1] to be marked malformed: %+v", res.Messages[1])
	}
}

func TestReplayDLQSafetyInvariants(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)

	t.Run("requires explicit selector", func(t *testing.T) {
		ch := newFakeDLQChannel()
		pub := &fakeReplayPublisher{}
		_, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{Execute: false})
		if err == nil {
			t.Fatal("expected error when no selector is provided")
		}
		if !ch.closed {
			t.Error("expected channel to be closed on validation error")
		}
	})

	t.Run("execute requires publisher", func(t *testing.T) {
		ch := newFakeDLQChannel()
		_, err := ReplayDLQ(t.Context(), ch, nil, ReplayOptions{
			Execute: true,
			Filter:  ReplayFilter{EventID: "abc"},
		})
		if err == nil {
			t.Fatal("expected error when Execute=true with nil publisher")
		}
		if len(ch.getQueues) != 0 {
			t.Error("expected no ch.Get calls when publisher is nil")
		}
	})

	t.Run("dry-run defaults to non-mutating WOULD_REPLAY", func(t *testing.T) {
		evID := uuid.NewString()
		m := makeEnvelopeDelivery("user.created", evID, "user.created", now, map[string]any{
			"version": 1, "user_id": "u-1", "email": "hidden@example.com", "username": "hidden_name",
		}, amqp091.Table{
			headerOriginQueue: "daily-service.user.created",
			headerRetryCount:  int32(5),
		})
		ch := newFakeDLQChannel(m)
		pub := &fakeReplayPublisher{}

		res, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{
			Execute: false,
			Now:     now,
			Filter:  ReplayFilter{EventID: evID},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ dry-run: %v", err)
		}
		if len(pub.published) != 0 {
			t.Errorf("expected 0 publishes in dry-run, got %d", len(pub.published))
		}
		if ch.acks.ackCount() != 0 || ch.acks.nackCount() != 0 {
			t.Errorf("expected 0 ack/nack in dry-run, got ack=%d nack=%d", ch.acks.ackCount(), ch.acks.nackCount())
		}
		if res.WouldReplay != 1 || res.Replayed != 0 {
			t.Errorf("counts: would_replay=%d replayed=%d, want 1/0", res.WouldReplay, res.Replayed)
		}
		if !ch.closed {
			t.Error("expected channel closed")
		}
		auditJSON, _ := json.Marshal(res)
		if strings.Contains(string(auditJSON), "hidden@example.com") || strings.Contains(string(auditJSON), "hidden_name") {
			t.Errorf("dry-run audit leaked PII: %s", string(auditJSON))
		}
	})

	t.Run("all with execute requires confirm matching eligible count", func(t *testing.T) {
		m1 := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now, map[string]any{"user_id": "u1"}, nil)
		m2 := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now, map[string]any{"user_id": "u2"}, nil)

		// Missing confirm count.
		ch0 := newFakeDLQChannel(m1, m2)
		pub0 := &fakeReplayPublisher{}
		if _, err := ReplayDLQ(t.Context(), ch0, pub0, ReplayOptions{
			Execute: true,
			Now:     now,
			Filter:  ReplayFilter{All: true},
		}); err == nil {
			t.Fatal("expected error when --all --execute has no confirm count")
		}

		// Mismatched confirm count must replay ZERO messages.
		ch := newFakeDLQChannel(m1, m2)
		pub := &fakeReplayPublisher{}
		res, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{
			Execute:      true,
			ConfirmCount: 1,
			Now:          now,
			Filter:       ReplayFilter{All: true},
		})
		if err == nil {
			t.Fatal("expected error when confirm count does not match eligible count")
		}
		if len(pub.published) != 0 || ch.acks.ackCount() != 0 {
			t.Errorf("confirm mismatch must not publish or ack: published=%d acked=%d", len(pub.published), ch.acks.ackCount())
		}
		if res.Replayed != 0 {
			t.Errorf("res.Replayed = %d, want 0", res.Replayed)
		}
	})

	t.Run("preserves identity and metadata resets retry count and acks strictly after confirm", func(t *testing.T) {
		evID := uuid.NewString()
		firstFail := now.Add(-10 * time.Minute).Format(time.RFC3339Nano)
		priorTP := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
		traceparent := "00-4bf92f3577b34da6a3ce929d0e0e4736-1111111111111111-01"

		m := makeEnvelopeDelivery("daily.completed", evID, "daily.completed", now.Add(-1*time.Hour), map[string]any{
			"version": 1, "user_id": "u-1", "reward_materials": 10,
		}, amqp091.Table{
			headerRetryCount:       int32(5),
			headerRequestID:        "req-xyz",
			headerFirstFailureAt:   firstFail,
			"traceparent":          traceparent,
			"tracestate":           "vendor=abc",
			"x-prior-span-context": priorTP,
			headerDeath: []any{
				amqp091.Table{"queue": "ship-service.daily.completed", "reason": "rejected", "count": int64(1)},
			},
		})
		originalBody := append([]byte(nil), m.Body...)

		var eventsOrder []string
		ch := newFakeDLQChannel(m)
		ch.acks.onAck = func(_ uint64, _ bool) error {
			eventsOrder = append(eventsOrder, "ack")
			return nil
		}
		pub := &fakeReplayPublisher{
			onPublish: func(_, _ string, _ amqp091.Publishing) error {
				eventsOrder = append(eventsOrder, "publish_confirmed")
				return nil
			},
		}

		res, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{
			Execute: true,
			Now:     now,
			Filter:  ReplayFilter{OriginQueue: "ship-service.daily.completed"},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ: %v", err)
		}
		if res.Replayed != 1 {
			t.Fatalf("res.Replayed = %d, want 1", res.Replayed)
		}
		if len(eventsOrder) != 2 || eventsOrder[0] != "publish_confirmed" || eventsOrder[1] != "ack" {
			t.Fatalf("unexpected publish/ack ordering: %v", eventsOrder)
		}
		got := pub.published[0]
		if got.exchange != "ship-service.retry" || got.routingKey != "daily.completed" {
			t.Errorf("target = (%q, %q), want (ship-service.retry, daily.completed)", got.exchange, got.routingKey)
		}
		if string(got.msg.Body) != string(originalBody) {
			t.Errorf("replayed body mutated:\ngot:  %s\nwant: %s", got.msg.Body, originalBody)
		}
		if got.msg.DeliveryMode != amqp091.Persistent {
			t.Errorf("DeliveryMode = %d, want Persistent", got.msg.DeliveryMode)
		}
		if got.msg.Headers[headerRetryCount] != int32(0) {
			t.Errorf("x-retry-count = %v (%T), want int32(0)", got.msg.Headers[headerRetryCount], got.msg.Headers[headerRetryCount])
		}
		if got.msg.Headers[headerOriginQueue] != "ship-service.daily.completed" {
			t.Errorf("x-origin-queue = %v, want ship-service.daily.completed", got.msg.Headers[headerOriginQueue])
		}
		if got.msg.Headers[headerRequestID] != "req-xyz" {
			t.Errorf("x-request-id = %v", got.msg.Headers[headerRequestID])
		}
		if got.msg.Headers["traceparent"] != traceparent || got.msg.Headers["tracestate"] != "vendor=abc" || got.msg.Headers["x-prior-span-context"] != priorTP {
			t.Errorf("trace headers not preserved: %+v", got.msg.Headers)
		}
		if got.msg.Headers[headerFirstFailureAt] != firstFail {
			t.Errorf("x-first-failure-at = %v, want %q", got.msg.Headers[headerFirstFailureAt], firstFail)
		}
		replayedAt, ok := got.msg.Headers[headerReplayedAt].(string)
		if !ok {
			t.Fatalf("x-replayed-at missing or not string: %T", got.msg.Headers[headerReplayedAt])
		}
		if _, err := time.Parse(time.RFC3339Nano, replayedAt); err != nil {
			t.Errorf("invalid x-replayed-at %q: %v", replayedAt, err)
		}
		replayID, ok := got.msg.Headers[headerReplayID].(string)
		if !ok {
			t.Fatalf("x-replay-id missing or not string: %T", got.msg.Headers[headerReplayID])
		}
		if _, err := uuid.Parse(replayID); err != nil {
			t.Errorf("invalid x-replay-id %q: %v", replayID, err)
		}
	})

	t.Run("publish failure leaves source unacked and aborts", func(t *testing.T) {
		m1 := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now, map[string]any{"user_id": "u1"}, nil)
		m2 := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now, map[string]any{"user_id": "u2"}, nil)
		ch := newFakeDLQChannel(m1, m2)
		pub := &fakeReplayPublisher{
			failAt:  1,
			failErr: errors.New("broker nack"),
		}

		res, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{
			Execute:      true,
			ConfirmCount: 2,
			Now:          now,
			Filter:       ReplayFilter{All: true},
		})
		if err == nil {
			t.Fatal("expected error on publish failure")
		}
		if ch.acks.ackCount() != 0 || ch.acks.nackCount() != 0 {
			t.Errorf("expected 0 ack/nack on publish failure, got ack=%d nack=%d", ch.acks.ackCount(), ch.acks.nackCount())
		}
		if !ch.closed {
			t.Error("expected channel closed so unacked message requeues")
		}
		if res.FailedPublish != 1 || res.Replayed != 0 {
			t.Errorf("counts: failed=%d replayed=%d, want 1/0", res.FailedPublish, res.Replayed)
		}
		if len(pub.published) != 0 {
			t.Errorf("expected abort before second message, got %d successful publishes", len(pub.published))
		}
	})

	t.Run("stale beyond 30-day retention and malformed skipped without mid-loop nack", func(t *testing.T) {
		staleByOccurred := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now.Add(-31*24*time.Hour), map[string]any{"user_id": "u1"}, nil)
		staleByHeader := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Time{}, map[string]any{"user_id": "u2"}, amqp091.Table{
			headerFirstFailureAt: now.Add(-32 * 24 * time.Hour).Format(time.RFC3339Nano),
		})
		malformed := amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{bad json`)}
		fresh := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now.Add(-24*time.Hour), map[string]any{"user_id": "u3"}, nil)
		otherType := makeEnvelopeDelivery("daily.missed", uuid.NewString(), "daily.missed", now, map[string]any{"user_id": "u4"}, nil)

		ch := newFakeDLQChannel(staleByOccurred, staleByHeader, malformed, fresh, otherType)
		pub := &fakeReplayPublisher{}

		res, err := ReplayDLQ(t.Context(), ch, pub, ReplayOptions{
			Execute: true,
			Now:     now,
			Filter:  ReplayFilter{EventType: "daily.completed"},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ: %v", err)
		}
		if ch.acks.nackCount() != 0 {
			t.Errorf("expected zero mid-loop Nack calls, got %d", ch.acks.nackCount())
		}
		if res.Replayed != 1 {
			t.Errorf("Replayed = %d, want 1", res.Replayed)
		}
		if res.SkippedStale != 2 {
			t.Errorf("SkippedStale = %d, want 2", res.SkippedStale)
		}
		if res.SkippedMalformed != 1 {
			t.Errorf("SkippedMalformed = %d, want 1", res.SkippedMalformed)
		}
		if res.SkippedFilter != 1 {
			t.Errorf("SkippedFilter = %d, want 1", res.SkippedFilter)
		}
		if ch.acks.ackCount() != 1 {
			t.Errorf("ackCount = %d, want 1 (only fresh message)", ch.acks.ackCount())
		}

		// With AllowStale=true, stale messages ARE replayed.
		chStale := newFakeDLQChannel(staleByOccurred)
		pubStale := &fakeReplayPublisher{}
		resStale, err := ReplayDLQ(t.Context(), chStale, pubStale, ReplayOptions{
			Execute:    true,
			AllowStale: true,
			Now:        now,
			Filter:     ReplayFilter{EventType: "daily.completed"},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ allow-stale: %v", err)
		}
		if resStale.Replayed != 1 || resStale.SkippedStale != 0 {
			t.Errorf("allow-stale: replayed=%d skipped_stale=%d, want 1/0", resStale.Replayed, resStale.SkippedStale)
		}
	})

	t.Run("purge malformed requires execute and non-event-id selector", func(t *testing.T) {
		malformed := amqp091.Delivery{RoutingKey: "daily.completed", Body: []byte(`{bad`)}

		// Dry-run does not ack.
		chDry := newFakeDLQChannel(malformed)
		resDry, err := ReplayDLQ(t.Context(), chDry, &fakeReplayPublisher{}, ReplayOptions{
			Execute:        false,
			PurgeMalformed: true,
			Now:            now,
			Filter:         ReplayFilter{EventType: "daily.completed"},
		})
		if err != nil {
			t.Fatalf("dry-run purge: %v", err)
		}
		if chDry.acks.ackCount() != 0 {
			t.Errorf("dry-run purge must not ack, got %d", chDry.acks.ackCount())
		}
		if len(resDry.Entries) != 1 || resDry.Entries[0].Outcome != ReplayOutcomeWouldPurgeMalformed {
			t.Errorf("entries = %+v, want WOULD_PURGE_MALFORMED", resDry.Entries)
		}

		// Execute with matching event-type purges (acks) without publishing.
		chExec := newFakeDLQChannel(malformed)
		pubExec := &fakeReplayPublisher{}
		resExec, err := ReplayDLQ(t.Context(), chExec, pubExec, ReplayOptions{
			Execute:        true,
			PurgeMalformed: true,
			Now:            now,
			Filter:         ReplayFilter{EventType: "daily.completed"},
		})
		if err != nil {
			t.Fatalf("execute purge: %v", err)
		}
		if chExec.acks.ackCount() != 1 || len(pubExec.published) != 0 {
			t.Errorf("purge: ack=%d published=%d, want 1/0", chExec.acks.ackCount(), len(pubExec.published))
		}
		if resExec.PurgedMalformed != 1 {
			t.Errorf("PurgedMalformed = %d, want 1", resExec.PurgedMalformed)
		}

		// Execute with --event-id must NOT purge an unparseable message.
		chByID := newFakeDLQChannel(malformed)
		resByID, err := ReplayDLQ(t.Context(), chByID, &fakeReplayPublisher{}, ReplayOptions{
			Execute:        true,
			PurgeMalformed: true,
			Now:            now,
			Filter:         ReplayFilter{EventID: uuid.NewString()},
		})
		if err != nil {
			t.Fatalf("execute purge with event-id: %v", err)
		}
		if chByID.acks.ackCount() != 0 || resByID.SkippedMalformed != 1 {
			t.Errorf("event-id purge must skip malformed: ack=%d skipped_malformed=%d", chByID.acks.ackCount(), resByID.SkippedMalformed)
		}
	})

	t.Run("scan limit bounds reads without mid-loop requeue", func(t *testing.T) {
		msgs := make([]amqp091.Delivery, 5)
		for i := range msgs {
			msgs[i] = makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", now, map[string]any{"user_id": "u"}, nil)
		}
		ch := newFakeDLQChannel(msgs...)
		res, err := ReplayDLQ(t.Context(), ch, &fakeReplayPublisher{}, ReplayOptions{
			Execute:   false,
			ScanLimit: 2,
			Now:       now,
			Filter:    ReplayFilter{All: true},
		})
		if err != nil {
			t.Fatalf("scan limit replay: %v", err)
		}
		if res.Scanned != 2 || !res.Truncated {
			t.Errorf("scanned=%d truncated=%v, want 2/true", res.Scanned, res.Truncated)
		}
		if len(ch.getQueues) != 2 {
			t.Errorf("ch.Get called %d times, want 2", len(ch.getQueues))
		}
		if ch.acks.nackCount() != 0 {
			t.Errorf("nackCount=%d, want 0", ch.acks.nackCount())
		}
	})

	t.Run("since and until filter falls back to x-first-failure-at", func(t *testing.T) {
		t0 := now.Add(-48 * time.Hour)
		t1 := now.Add(-24 * time.Hour)
		t2 := now.Add(-1 * time.Hour)

		mOld := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", t0, map[string]any{"user_id": "u0"}, nil)
		mMid := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", time.Time{}, map[string]any{"user_id": "u1"}, amqp091.Table{
			headerFirstFailureAt: t1.Format(time.RFC3339Nano),
		})
		mNew := makeEnvelopeDelivery("daily.completed", uuid.NewString(), "daily.completed", t2, map[string]any{"user_id": "u2"}, nil)

		ch := newFakeDLQChannel(mOld, mMid, mNew)
		res, err := ReplayDLQ(t.Context(), ch, &fakeReplayPublisher{}, ReplayOptions{
			Execute: false,
			Now:     now,
			Filter: ReplayFilter{
				Since: t1.Add(-time.Minute),
				Until: t1.Add(time.Minute),
			},
		})
		if err != nil {
			t.Fatalf("since/until replay: %v", err)
		}
		if res.WouldReplay != 1 || res.SkippedFilter != 2 {
			t.Errorf("would_replay=%d skipped_filter=%d, want 1/2", res.WouldReplay, res.SkippedFilter)
		}
	})
}
