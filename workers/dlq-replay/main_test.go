package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/rabbitmq/amqp091-go"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

type stubAck struct {
	acks  int
	nacks int
}

func (a *stubAck) Ack(_ uint64, _ bool) error     { a.acks++; return nil }
func (a *stubAck) Nack(_ uint64, _, _ bool) error { a.nacks++; return nil }
func (a *stubAck) Reject(_ uint64, _ bool) error  { return nil }

type stubDLQChannel struct {
	msgs   []amqp091.Delivery
	closed bool
	ack    *stubAck
}

func newStubDLQChannel(msgs ...amqp091.Delivery) *stubDLQChannel {
	ack := &stubAck{}
	out := make([]amqp091.Delivery, len(msgs))
	for i, m := range msgs {
		m.DeliveryTag = uint64(i + 1)
		m.Acknowledger = ack
		out[i] = m
	}
	return &stubDLQChannel{msgs: out, ack: ack}
}

func (s *stubDLQChannel) Get(_ string, autoAck bool) (amqp091.Delivery, bool, error) {
	if autoAck {
		return amqp091.Delivery{}, false, errors.New("autoAck must be false")
	}
	if len(s.msgs) == 0 {
		return amqp091.Delivery{}, false, nil
	}
	m := s.msgs[0]
	s.msgs = s.msgs[1:]
	return m, true, nil
}

func (s *stubDLQChannel) Close() error { s.closed = true; return nil }

type stubPublisher struct {
	published []amqp091.Publishing
	exchanges []string
	keys      []string
	err       error
	closed    bool
}

func (p *stubPublisher) PublishRetry(_ context.Context, ex, key string, msg amqp091.Publishing) error {
	if p.err != nil {
		return p.err
	}
	p.exchanges = append(p.exchanges, ex)
	p.keys = append(p.keys, key)
	p.published = append(p.published, msg)
	return nil
}

func (p *stubPublisher) Close() error { p.closed = true; return nil }

func sampleDelivery(eventID string) amqp091.Delivery {
	payload, _ := json.Marshal(map[string]any{
		"version":  1,
		"user_id":  "user-1",
		"email":    "topsecret@example.com",
		"username": "secret_nick",
	})
	body, _ := json.Marshal(events.Envelope{
		EventId:    eventID,
		EventType:  "user.created",
		OccurredAt: time.Now().UTC(),
		Version:    1,
		Payload:    payload,
	})
	return amqp091.Delivery{
		RoutingKey:  "user.created",
		ContentType: "application/json",
		Headers: amqp091.Table{
			"x-origin-queue": "daily-service.user.created",
			"x-retry-count":  int32(5),
		},
		Body: body,
	}
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestCLIInspectDefaultsAndRedaction(t *testing.T) {
	evID := uuid.NewString()
	ch := newStubDLQChannel(sampleDelivery(evID))
	var out, errBuf bytes.Buffer

	opener := func(_ string, needPub bool, _ *slog.Logger) (*amqpSession, error) {
		if needPub {
			t.Error("inspect must not open a publisher")
		}
		return &amqpSession{dlqCh: ch, close: func() error { return nil }}, nil
	}

	// Default invocation (no subcommand) runs read-only inspect.
	if err := run(t.Context(), []string{"--audit-format=json"}, &out, &errBuf, opener, testLogger()); err != nil {
		t.Fatalf("inspect json: %v", err)
	}
	if !ch.closed || ch.ack.acks != 0 || ch.ack.nacks != 0 {
		t.Errorf("inspect must close without ack/nack: closed=%t ack=%d nack=%d", ch.closed, ch.ack.acks, ch.ack.nacks)
	}
	if strings.Contains(out.String(), "topsecret@example.com") || strings.Contains(out.String(), "secret_nick") {
		t.Fatalf("inspect JSON leaked PII: %s", out.String())
	}

	// Table format also redacts PII.
	ch2 := newStubDLQChannel(sampleDelivery(evID))
	out.Reset()
	opener2 := func(_ string, _ bool, _ *slog.Logger) (*amqpSession, error) {
		return &amqpSession{dlqCh: ch2, close: func() error { return nil }}, nil
	}
	if err := run(t.Context(), []string{"inspect", "--audit-format=table"}, &out, &errBuf, opener2, testLogger()); err != nil {
		t.Fatalf("inspect table: %v", err)
	}
	if strings.Contains(out.String(), "topsecret@example.com") || strings.Contains(out.String(), "secret_nick") {
		t.Fatalf("inspect table leaked PII: %s", out.String())
	}
	if !strings.Contains(out.String(), evID) {
		t.Errorf("inspect table missing event ID %s: %s", evID, out.String())
	}
}

func TestCLIReplaySafetyGuards(t *testing.T) {
	failOpener := func(_ string, _ bool, _ *slog.Logger) (*amqpSession, error) {
		t.Fatal("opener must not be called on flag validation failure")
		return nil, nil
	}

	cases := []struct {
		name string
		args []string
	}{
		{"unknown subcommand", []string{"purge"}},
		{"disallowed live queue", []string{"inspect", "--queue=ship-service.daily.completed"}},
		{"replay missing selector", []string{"replay"}},
		{"dry-run false without execute", []string{"replay", "--event-id=123", "--dry-run=false"}},
		{"both execute and dry-run true", []string{"replay", "--event-id=123", "--execute", "--dry-run=true"}},
		{"all execute without confirm", []string{"replay", "--all", "--execute"}},
		{"invalid target", []string{"replay", "--event-id=123", "--target=bogus"}},
		{"zero max-age rejected", []string{"replay", "--event-id=123", "--max-age=0"}},
		{"invalid since timestamp", []string{"replay", "--since=not-a-time"}},
		{"since after until", []string{"replay", "--since=2027-01-02T00:00:00Z", "--until=2027-01-01T00:00:00Z"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var out, errBuf bytes.Buffer
			if err := run(t.Context(), tc.args, &out, &errBuf, failOpener, testLogger()); err == nil {
				t.Fatalf("expected validation error for args %v", tc.args)
			}
		})
	}
}

func TestCLIReplayDryRunAndExecute(t *testing.T) {
	evID := uuid.NewString()

	t.Run("dry-run default emits WOULD_REPLAY without publishing", func(t *testing.T) {
		ch := newStubDLQChannel(sampleDelivery(evID))
		var out, errBuf bytes.Buffer
		opener := func(_ string, needPub bool, _ *slog.Logger) (*amqpSession, error) {
			if needPub {
				t.Error("dry-run must not open publisher")
			}
			return &amqpSession{dlqCh: ch, close: func() error { return nil }}, nil
		}
		if err := run(t.Context(), []string{"replay", "--event-id=" + evID, "--audit-format=table"}, &out, &errBuf, opener, testLogger()); err != nil {
			t.Fatalf("dry-run replay: %v", err)
		}
		if !strings.Contains(out.String(), "WOULD_REPLAY") || ch.ack.acks != 0 {
			t.Errorf("unexpected dry-run output/acks: ack=%d out=%s", ch.ack.acks, out.String())
		}
	})

	t.Run("execute publishes to origin retry exchange and acks", func(t *testing.T) {
		ch := newStubDLQChannel(sampleDelivery(evID))
		pub := &stubPublisher{}
		var out, errBuf bytes.Buffer
		opener := func(_ string, needPub bool, _ *slog.Logger) (*amqpSession, error) {
			if !needPub {
				t.Error("execute must open publisher")
			}
			return &amqpSession{dlqCh: ch, pub: pub, close: func() error { return nil }}, nil
		}
		if err := run(t.Context(), []string{"replay", "--event-id=" + evID, "--execute"}, &out, &errBuf, opener, testLogger()); err != nil {
			t.Fatalf("execute replay: %v", err)
		}
		if len(pub.published) != 1 || pub.exchanges[0] != "daily-service.retry" || ch.ack.acks != 1 {
			t.Errorf("published=%d exchanges=%v acks=%d", len(pub.published), pub.exchanges, ch.ack.acks)
		}
		if strings.Contains(out.String(), "topsecret@example.com") {
			t.Errorf("replay audit leaked PII: %s", out.String())
		}
	})

	t.Run("publish failure exits nonzero and leaves message unacked", func(t *testing.T) {
		ch := newStubDLQChannel(sampleDelivery(evID))
		pub := &stubPublisher{err: errors.New("broker down")}
		var out, errBuf bytes.Buffer
		opener := func(_ string, _ bool, _ *slog.Logger) (*amqpSession, error) {
			return &amqpSession{dlqCh: ch, pub: pub, close: func() error { return nil }}, nil
		}
		err := run(t.Context(), []string{"replay", "--event-id=" + evID, "--execute"}, &out, &errBuf, opener, testLogger())
		if err == nil {
			t.Fatal("expected error on publish failure")
		}
		if ch.ack.acks != 0 || ch.ack.nacks != 0 {
			t.Errorf("expected 0 ack/nack on failure, got ack=%d nack=%d", ch.ack.acks, ch.ack.nacks)
		}
		if !strings.Contains(out.String(), "FAILED_PUBLISH") {
			t.Errorf("expected FAILED_PUBLISH audit entry in output: %s", out.String())
		}
	})
}
