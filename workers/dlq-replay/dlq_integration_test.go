//go:build integration

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/rabbitmq/amqp091-go"

	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
)

func startTestRabbitMQ(t *testing.T) string {
	t.Helper()
	if url := os.Getenv("RABBITMQ_URL"); url != "" {
		return url
	}
	dockerBin, err := exec.LookPath("docker")
	if err != nil {
		t.Fatalf("integration prerequisite missing: RABBITMQ_URL not set and docker not in PATH: %v", err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()

	out, err := exec.CommandContext(ctx, dockerBin, "run", "-d", "--rm", "-p", "127.0.0.1:0:5672", "rabbitmq:3-management-alpine").CombinedOutput()
	if err != nil {
		t.Fatalf("docker run rabbitmq: %v\n%s", err, out)
	}
	containerID := strings.TrimSpace(string(out))
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer stopCancel()
		_ = exec.CommandContext(stopCtx, dockerBin, "rm", "-f", containerID).Run()
	})

	portOut, err := exec.CommandContext(ctx, dockerBin, "port", containerID, "5672/tcp").CombinedOutput()
	if err != nil {
		t.Fatalf("docker port rabbitmq: %v\n%s", err, portOut)
	}
	addr := strings.TrimSpace(strings.Split(string(portOut), "\n")[0])
	amqpURL := fmt.Sprintf("amqp://guest:guest@%s/", addr)

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := rabbitmq.Connect(amqpURL)
		if err == nil {
			_ = conn.Close()
			return amqpURL
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("rabbitmq at %s did not become ready in time", amqpURL)
	return ""
}

type pgIdempotencyStore struct {
	tx pgx.Tx
}

func (s pgIdempotencyStore) InsertProcessedEvent(ctx context.Context, eventID pgtype.UUID) (int64, error) {
	tag, err := s.tx.Exec(ctx, `INSERT INTO processed_events (event_id) VALUES ($1) ON CONFLICT (event_id) DO NOTHING`, eventID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func writeProcessedEventsSchema(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	sql := `-- +goose Up
CREATE TABLE processed_events (
    event_id     UUID PRIMARY KEY,
    processed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX processed_events_processed_at_idx ON processed_events (processed_at);

-- +goose Down
DROP TABLE processed_events;
`
	if err := os.WriteFile(filepath.Join(dir, "001_processed_events.sql"), []byte(sql), 0o600); err != nil {
		t.Fatalf("write schema: %v", err)
	}
	return dir
}

func purgeQueue(t *testing.T, ch *amqp091.Channel, queue string) {
	t.Helper()
	if _, err := ch.QueuePurge(queue, false); err != nil {
		t.Fatalf("purge queue %s: %v", queue, err)
	}
}

func waitQueueCount(t *testing.T, ch *amqp091.Channel, queue string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
		if err == nil && q.Messages == want {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	q, err := ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	if err != nil {
		t.Fatalf("inspect queue %s: %v", queue, err)
	}
	t.Fatalf("queue %s message count = %d, want %d", queue, q.Messages, want)
}

func waitForDeadLetter(t *testing.T, conn *amqp091.Connection, matchEventID string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open inspect channel: %v", err)
		}
		res, err := events.InspectDLQ(t.Context(), ch, events.InspectOptions{Queue: events.DefaultDLQQueue, Limit: 20})
		if err != nil {
			t.Fatalf("inspect DLQ: %v", err)
		}
		for _, m := range res.Messages {
			if m.EventID == matchEventID {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for event %q in %s", matchEventID, events.DefaultDLQQueue)
}

type failingReplayPublisher struct {
	err error
}

func (f failingReplayPublisher) PublishRetry(_ context.Context, _, _ string, _ amqp091.Publishing) error {
	return f.err
}

func (f failingReplayPublisher) Close() error { return nil }

func TestDLQInspectionAndTargetedReplayIntegration(t *testing.T) {
	amqpURL := startTestRabbitMQ(t)
	pool := pgtest.New(t, writeProcessedEventsSchema(t))

	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		t.Fatalf("connect rabbitmq: %v", err)
	}
	defer conn.Close()

	adminCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open admin channel: %v", err)
	}
	defer adminCh.Close()

	publisher, err := events.NewPublisher(adminCh)
	if err != nil {
		t.Fatalf("new publisher: %v", err)
	}

	subCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open subscriber channel: %v", err)
	}
	sub, err := events.NewSubscriber(
		subCh,
		"ship-service",
		events.WithRetrySchedule([]time.Duration{50 * time.Millisecond}),
		events.WithRetryChannelOpener(func() (events.PublisherChannel, error) {
			return conn.Channel()
		}),
	)
	if err != nil {
		t.Fatalf("new subscriber: %v", err)
	}

	// Sibling queue proves targeted replay to ship-service.retry never fans out.
	if _, err := adminCh.QueueDeclare("other-service.daily.completed", true, false, false, false, nil); err != nil {
		t.Fatalf("declare sibling queue: %v", err)
	}
	if err := adminCh.QueueBind("other-service.daily.completed", "daily.completed", events.DefaultEventsExchange, false, nil); err != nil {
		t.Fatalf("bind sibling queue: %v", err)
	}

	var failNext atomic.Bool
	failNext.Store(true)
	var appliedCount atomic.Int32
	var receivedUserID atomic.Value

	sub.On("daily.completed", events.NewIdempotentHandler(
		pool,
		func(tx pgx.Tx) events.IdempotencyStore { return pgIdempotencyStore{tx: tx} },
		func(_ context.Context, _ pgx.Tx, _ events.Envelope, data events.DailyCompleted) error {
			if failNext.Load() {
				// Non-retryable attempt-1 rejection: Subscriber calls Nack(false, false)
				// directly WITHOUT setting x-origin-queue; only x-death[0].queue exists.
				return events.NonRetryable(errors.New("simulated permanent failure"))
			}
			appliedCount.Add(1)
			receivedUserID.Store(data.UserID)
			return nil
		},
	))

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	if err := sub.Start(subCtx); err != nil {
		t.Fatalf("start subscriber: %v", err)
	}
	defer func() {
		sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = sub.Shutdown(sCtx)
	}()

	// Trigger an attempt-1 NonRetryable dead-letter lacking x-origin-queue.
	eventID := uuid.NewString()
	userID := uuid.NewString()
	if err := publisher.Publish(t.Context(), "daily.completed", events.DailyCompleted{
		Version:         1,
		UserID:          userID,
		DailyID:         uuid.NewString(),
		Difficulty:      "HARD",
		RewardMaterials: 20,
	}, events.WithEventID(eventID)); err != nil {
		t.Fatalf("publish daily.completed: %v", err)
	}
	waitForDeadLetter(t, conn, eventID, 5*time.Second)
	// Drain the initial publish from the sibling queue so we can assert zero replay fan-out.
	purgeQueue(t, adminCh, "other-service.daily.completed")

	t.Run("1_inspect_leaves_messages_intact", func(t *testing.T) {
		ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open inspect channel: %v", err)
		}
		res, err := events.InspectDLQ(t.Context(), ch, events.InspectOptions{Queue: events.DefaultDLQQueue, Limit: 10})
		if err != nil {
			t.Fatalf("InspectDLQ: %v", err)
		}
		if res.Inspected != 1 || res.Messages[0].EventID != eventID {
			t.Fatalf("unexpected inspect result: %+v", res)
		}
		if res.Messages[0].OriginQueue != "ship-service.daily.completed" {
			t.Errorf("expected x-death[0].queue fallback origin ship-service.daily.completed, got %q", res.Messages[0].OriginQueue)
		}
		// Message must still be present in DLQ after InspectDLQ closes channel.
		waitQueueCount(t, adminCh, events.DefaultDLQQueue, 1, 2*time.Second)
	})

	t.Run("4_publish_failure_leaves_source_unacked_and_requeued", func(t *testing.T) {
		ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open replay channel: %v", err)
		}
		res, err := events.ReplayDLQ(t.Context(), ch, failingReplayPublisher{err: errors.New("simulated broker outage")}, events.ReplayOptions{
			Queue:      events.DefaultDLQQueue,
			TargetMode: events.TargetOrigin,
			Execute:    true,
			Filter:     events.ReplayFilter{EventID: eventID},
		})
		if err == nil {
			t.Fatal("expected publish failure error")
		}
		if res.FailedPublish != 1 || res.Replayed != 0 {
			t.Errorf("unexpected result: %+v", res)
		}
		waitQueueCount(t, adminCh, events.DefaultDLQQueue, 1, 2*time.Second)
	})

	t.Run("2_targeted_replay_delivers_to_service_retry_only_and_acks_after_confirm", func(t *testing.T) {
		failNext.Store(false)

		ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open replay channel: %v", err)
		}
		pub, err := events.NewConfirmedRetryPublisher(func() (events.PublisherChannel, error) {
			return conn.Channel()
		})
		if err != nil {
			t.Fatalf("open confirmed publisher: %v", err)
		}
		defer pub.Close()

		res, err := events.ReplayDLQ(t.Context(), ch, pub, events.ReplayOptions{
			Queue:      events.DefaultDLQQueue,
			TargetMode: events.TargetOrigin,
			Execute:    true,
			Filter:     events.ReplayFilter{EventID: eventID},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ: %v", err)
		}
		if res.Replayed != 1 || res.Entries[0].TargetExchange != "ship-service.retry" {
			t.Fatalf("unexpected replay result: %+v", res)
		}
		waitQueueCount(t, adminCh, events.DefaultDLQQueue, 0, 2*time.Second)

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if appliedCount.Load() == 1 {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if appliedCount.Load() != 1 {
			t.Fatalf("expected handler appliedCount=1, got %d", appliedCount.Load())
		}
		if got, _ := receivedUserID.Load().(string); got != userID {
			t.Errorf("replayed user_id = %q, want %q", got, userID)
		}

		// Sibling queue must remain empty (targeted to ship-service.retry only).
		time.Sleep(150 * time.Millisecond)
		waitQueueCount(t, adminCh, "other-service.daily.completed", 0, 1*time.Second)
	})

	t.Run("3_replaying_already_processed_event_is_noop_via_processed_events", func(t *testing.T) {
		// Re-inject a copy of the exact same already-processed event into galaxify.dead_letters.
		body, _ := json.Marshal(events.Envelope{
			EventId:    eventID,
			EventType:  "daily.completed",
			OccurredAt: time.Now().UTC(),
			Version:    1,
			Payload:    json.RawMessage(`{"version":1,"user_id":"` + userID + `","daily_id":"` + uuid.NewString() + `","difficulty":"HARD","reward_materials":20}`),
		})
		if err := adminCh.Publish("galaxify.dlx", "daily.completed", false, false, amqp091.Publishing{
			ContentType: "application/json",
			Headers: amqp091.Table{
				"x-origin-queue": "ship-service.daily.completed",
				"x-retry-count":  int32(5),
			},
			Body: body,
		}); err != nil {
			t.Fatalf("publish duplicate to DLX: %v", err)
		}
		waitQueueCount(t, adminCh, events.DefaultDLQQueue, 1, 2*time.Second)

		ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open replay channel: %v", err)
		}
		pub, err := events.NewConfirmedRetryPublisher(func() (events.PublisherChannel, error) {
			return conn.Channel()
		})
		if err != nil {
			t.Fatalf("open confirmed publisher: %v", err)
		}
		defer pub.Close()

		res, err := events.ReplayDLQ(t.Context(), ch, pub, events.ReplayOptions{
			Queue:      events.DefaultDLQQueue,
			TargetMode: events.TargetOrigin,
			Execute:    true,
			Filter:     events.ReplayFilter{EventID: eventID},
		})
		if err != nil {
			t.Fatalf("ReplayDLQ duplicate: %v", err)
		}
		if res.Replayed != 1 {
			t.Fatalf("expected Replayed=1, got %d", res.Replayed)
		}

		// Consumer should ack as idempotent duplicate without re-applying.
		waitQueueCount(t, adminCh, events.DefaultDLQQueue, 0, 2*time.Second)
		time.Sleep(250 * time.Millisecond)
		if appliedCount.Load() != 1 {
			t.Errorf("already-processed replay re-applied handler: appliedCount=%d, want 1", appliedCount.Load())
		}
	})
}
