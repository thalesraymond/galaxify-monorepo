//go:build integration

package consumer_test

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
	"github.com/rabbitmq/amqp091-go"

	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/apps/ship-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
	"github.com/thalesraymond/galaxify-monorepo/pkg/rabbitmq"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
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

func drainQueue(t *testing.T, ch *amqp091.Channel, queue string, timeout time.Duration) []amqp091.Delivery {
	t.Helper()
	var out []amqp091.Delivery
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msg, ok, err := ch.Get(queue, true)
		if err != nil {
			t.Fatalf("get from %s: %v", queue, err)
		}
		if !ok {
			if len(out) > 0 {
				return out
			}
			time.Sleep(30 * time.Millisecond)
			continue
		}
		out = append(out, msg)
	}
	return out
}

func waitForDeadLetter(t *testing.T, ch *amqp091.Channel, matchEventID string, timeout time.Duration) amqp091.Delivery {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msg, ok, err := ch.Get("galaxify.dead_letters", true)
		if err != nil {
			t.Fatalf("get from galaxify.dead_letters: %v", err)
		}
		if !ok {
			time.Sleep(30 * time.Millisecond)
			continue
		}
		if matchEventID == "" || strings.Contains(string(msg.Body), matchEventID) {
			return msg
		}
	}
	t.Fatalf("timed out waiting for dead letter matching %q", matchEventID)
	return amqp091.Delivery{}
}

func TestBoundedConsumerRetriesIntegration(t *testing.T) {
	amqpURL := startTestRabbitMQ(t)
	pool := pgtest.New(t, filepath.Join("..", "..", "sql", "schema"))

	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		t.Fatalf("connect rabbitmq: %v", err)
	}
	defer conn.Close()

	pubCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open publisher channel: %v", err)
	}
	defer pubCh.Close()
	publisher, err := events.NewPublisher(pubCh)
	if err != nil {
		t.Fatalf("new publisher: %v", err)
	}

	subCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open subscriber channel: %v", err)
	}

	// Declare a sibling service queue to verify retries never cross-deliver to other services.
	inspectCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open inspect channel: %v", err)
	}
	defer inspectCh.Close()
	if _, err := inspectCh.QueueDeclare("other-service.daily.completed", true, false, false, false, nil); err != nil {
		t.Fatalf("declare sibling queue: %v", err)
	}
	if err := inspectCh.QueueBind("other-service.daily.completed", "daily.completed", "galaxify.events", false, nil); err != nil {
		t.Fatalf("bind sibling queue: %v", err)
	}

	var flakyPubCalls atomic.Int32
	subscriber, err := events.NewSubscriber(
		subCh,
		"ship-service",
		events.WithRetrySchedule([]time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 150 * time.Millisecond}),
		events.WithRetryPublishBackoff(20*time.Millisecond),
		events.WithRetryChannelOpener(func() (events.PublisherChannel, error) {
			return conn.Channel()
		}),
	)
	if err != nil {
		t.Fatalf("new subscriber: %v", err)
	}

	idempotencyFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	subscriber.On("user.created", consumer.NewUserCreatedHandler(pool, idempotencyFactory))
	subscriber.On("daily.completed", consumer.NewDailyCompletedHandler(pool, idempotencyFactory))
	subscriber.On("daily.missed", consumer.NewDailyMissedHandler(pool, idempotencyFactory))
	subscriber.On("expedition.launched", consumer.NewExpeditionLaunchedHandler(pool, idempotencyFactory))

	subCtx, subCancel := context.WithCancel(t.Context())
	defer subCancel()
	if err := subscriber.Start(subCtx); err != nil {
		t.Fatalf("start subscriber: %v", err)
	}
	defer func() {
		sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = subscriber.Shutdown(sCtx)
	}()

	// Drain initial sibling queue message helper.
	t.Run("1_missing_provisioning_retries_and_succeeds_without_cross_service_delivery", func(t *testing.T) {
		userID := uuid.New().String()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		dailyEventID := uuid.New().String()

		// Publish daily.completed BEFORE user.created.
		if err := publisher.Publish(t.Context(), "daily.completed", events.DailyCompleted{
			Version:         1,
			UserID:          userID,
			DailyID:         uuid.New().String(),
			Difficulty:      "MEDIUM",
			RewardMaterials: 12,
		}, events.WithEventID(dailyEventID)); err != nil {
			t.Fatalf("publish daily.completed: %v", err)
		}

		// Wait one retry hop, then provision the ship via user.created.
		time.Sleep(30 * time.Millisecond)
		if err := publisher.Publish(t.Context(), "user.created", events.UserCreated{
			UserID: userID,
		}); err != nil {
			t.Fatalf("publish user.created: %v", err)
		}

		// Poll PostgreSQL until the ship has starting 0 + 12 = 12 materials.
		deadline := time.Now().Add(5 * time.Second)
		var balance int32
		for time.Now().Before(deadline) {
			ship, err := database.New(pool).GetByUser(t.Context(), parsedUserID)
			if err == nil && ship.MaterialsBalance == 12 {
				balance = ship.MaterialsBalance
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if balance != 12 {
			t.Fatalf("expected ship materials_balance = 12 after delayed retry, got %d", balance)
		}

		// Sibling queue must have received only the original galaxify.events publish (1), never retry hops.
		siblingMsgs := drainQueue(t, inspectCh, "other-service.daily.completed", 250*time.Millisecond)
		if len(siblingMsgs) != 1 {
			t.Errorf("expected sibling service queue to receive exactly 1 original message (no retry cross-delivery), got %d", len(siblingMsgs))
		}
	})

	t.Run("2_poison_payload_and_constraint_rejection_dead_letter_immediately", func(t *testing.T) {
		// Poison envelope JSON published directly to exchange.
		poisonMarker := "poison-" + uuid.New().String()
		if err := pubCh.Publish("galaxify.events", "daily.completed", false, false, amqp091.Publishing{
			ContentType: "application/json",
			Body:        []byte(`{"event_id":"` + poisonMarker + `", invalid json`),
		}); err != nil {
			t.Fatalf("publish poison: %v", err)
		}

		dl := waitForDeadLetter(t, inspectCh, poisonMarker, 3*time.Second)
		if dl.RoutingKey != "daily.completed" {
			t.Errorf("poison DLQ routing key = %q, want daily.completed", dl.RoutingKey)
		}
		if _, hasRetry := dl.Headers["x-retry-count"]; hasRetry {
			t.Errorf("expected poison message to dead-letter on attempt 1 without x-retry-count, got %v", dl.Headers["x-retry-count"])
		}

		// Constraint rejection (23514): launch expedition investing more than balance.
		userID := uuid.New().String()
		if err := publisher.Publish(t.Context(), "user.created", events.UserCreated{UserID: userID}); err != nil {
			t.Fatalf("publish user.created: %v", err)
		}
		time.Sleep(100 * time.Millisecond)

		rejectEventID := uuid.New().String()
		if err := publisher.Publish(t.Context(), "expedition.launched", events.ExpeditionLaunched{
			Version:           1,
			UserID:            userID,
			ExpeditionID:      uuid.New().String(),
			MaterialsInvested: 9999,
		}, events.WithEventID(rejectEventID)); err != nil {
			t.Fatalf("publish expedition.launched: %v", err)
		}

		dlReject := waitForDeadLetter(t, inspectCh, rejectEventID, 3*time.Second)
		if dlReject.RoutingKey != "expedition.launched" {
			t.Errorf("constraint DLQ routing key = %q, want expedition.launched", dlReject.RoutingKey)
		}
		if _, hasRetry := dlReject.Headers["x-retry-count"]; hasRetry {
			t.Errorf("expected 23514 constraint error to dead-letter immediately, got x-retry-count=%v", dlReject.Headers["x-retry-count"])
		}
	})

	t.Run("3_exhausted_retryable_failure_lands_in_dlq_with_headers", func(t *testing.T) {
		unprovisionedUserID := uuid.New().String()
		exhaustEventID := uuid.New().String()
		if err := publisher.Publish(t.Context(), "daily.missed", events.DailyMissed{
			Version:      1,
			UserID:       unprovisionedUserID,
			DailyID:      uuid.New().String(),
			DamageAmount: 5,
		}, events.WithEventID(exhaustEventID)); err != nil {
			t.Fatalf("publish daily.missed: %v", err)
		}

		dl := waitForDeadLetter(t, inspectCh, exhaustEventID, 5*time.Second)
		if dl.RoutingKey != "daily.missed" {
			t.Errorf("exhausted DLQ routing key = %q, want daily.missed", dl.RoutingKey)
		}
		if dl.Headers["x-retry-count"] != int32(3) {
			t.Errorf("exhausted x-retry-count = %v (%T), want int32(3)", dl.Headers["x-retry-count"], dl.Headers["x-retry-count"])
		}
		if _, ok := dl.Headers["x-death"]; !ok {
			t.Error("expected x-death header on exhausted dead letter")
		}
		if dl.Headers["x-origin-queue"] != "ship-service.daily.missed" {
			t.Errorf("x-origin-queue = %v, want ship-service.daily.missed", dl.Headers["x-origin-queue"])
		}
	})

	t.Run("4_publish_confirm_failure_recovers_without_dropping_message", func(t *testing.T) {
		// Create an isolated subscriber with a flaky RetryPublisher that fails its first publish call.
		flakySubCh, err := conn.Channel()
		if err != nil {
			t.Fatalf("open flaky subscriber channel: %v", err)
		}
		realRP, err := events.NewConfirmedRetryPublisher(func() (events.PublisherChannel, error) {
			return conn.Channel()
		})
		if err != nil {
			t.Fatalf("new confirmed retry publisher: %v", err)
		}
		flakyRP := &flakyTestRetryPublisher{
			delegate: realRP,
			failIf:   func() bool { return flakyPubCalls.Add(1) == 1 },
		}

		flakySub, err := events.NewSubscriber(
			flakySubCh,
			"ship-service-flaky",
			events.WithRetrySchedule([]time.Duration{40 * time.Millisecond}),
			events.WithRetryPublishBackoff(20*time.Millisecond),
			events.WithRetryPublisher(flakyRP),
		)
		if err != nil {
			t.Fatalf("new flaky subscriber: %v", err)
		}
		var attempts atomic.Int32
		applied := make(chan struct{}, 1)
		flakySub.On("ship.test_recover", func(ctx context.Context, eventType string, payload []byte) error {
			if attempts.Add(1) <= 2 {
				return events.Retryable(errors.New("temporary downstream outage"))
			}
			select {
			case applied <- struct{}{}:
			default:
			}
			return nil
		})
		flakyCtx, flakyCancel := context.WithCancel(t.Context())
		defer flakyCancel()
		if err := flakySub.Start(flakyCtx); err != nil {
			t.Fatalf("start flaky subscriber: %v", err)
		}
		defer func() {
			sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer sCancel()
			_ = flakySub.Shutdown(sCtx)
		}()

		envBytes, _ := json.Marshal(events.Envelope{
			EventId:    uuid.New().String(),
			EventType:  "ship.test_recover",
			OccurredAt: time.Now().UTC(),
			Payload:    json.RawMessage(`{}`),
		})
		if err := pubCh.Publish("galaxify.events", "ship.test_recover", false, false, amqp091.Publishing{
			ContentType: "application/json",
			Body:        envBytes,
		}); err != nil {
			t.Fatalf("publish ship.test_recover: %v", err)
		}

		select {
		case <-applied:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for flaky retry recovery (attempts=%d)", attempts.Load())
		}
	})

	t.Run("5_duplicate_deliveries_apply_at_most_once", func(t *testing.T) {
		userID := uuid.New().String()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		if err := publisher.Publish(t.Context(), "user.created", events.UserCreated{UserID: userID}); err != nil {
			t.Fatalf("publish user.created: %v", err)
		}
		time.Sleep(100 * time.Millisecond)

		dupEventID := uuid.New().String()
		for range 3 {
			if err := publisher.Publish(t.Context(), "daily.completed", events.DailyCompleted{
				Version:         1,
				UserID:          userID,
				DailyID:         uuid.New().String(),
				Difficulty:      "EASY",
				RewardMaterials: 5,
			}, events.WithEventID(dupEventID)); err != nil {
				t.Fatalf("publish duplicate daily.completed: %v", err)
			}
		}

		time.Sleep(300 * time.Millisecond)
		ship, err := database.New(pool).GetByUser(t.Context(), parsedUserID)
		if err != nil {
			t.Fatalf("get ship: %v", err)
		}
		if ship.MaterialsBalance != 5 {
			t.Errorf("materials_balance = %d, want 5 (exactly once)", ship.MaterialsBalance)
		}
	})
}

type flakyTestRetryPublisher struct {
	delegate events.RetryPublisher
	failIf   func() bool
}

func (f *flakyTestRetryPublisher) PublishRetry(ctx context.Context, exchange, routingKey string, msg amqp091.Publishing) error {
	if f.failIf() {
		return errors.New("simulated broker confirm outage")
	}
	return f.delegate.PublishRetry(ctx, exchange, routingKey, msg)
}

func (f *flakyTestRetryPublisher) Close() error {
	return f.delegate.Close()
}
