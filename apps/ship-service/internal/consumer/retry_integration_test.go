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
	var seen []string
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
		seen = append(seen, string(msg.Body))
	}
	t.Fatalf("timed out waiting for dead letter matching %q (discarded %d other msgs: %v)", matchEventID, len(seen), seen)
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

	// Dedicated non-confirm channel for raw/malformed test publishes so publisher's
	// confirm channel is never filled or desynchronized.
	rawPubCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open raw publisher channel: %v", err)
	}
	defer rawPubCh.Close()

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

	validator := events.DefaultSchemaValidator()
	idempotencyFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	subscriber.On("user.created", consumer.NewUserCreatedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator)))
	subscriber.On("daily.completed", consumer.NewDailyCompletedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator)))
	subscriber.On("daily.missed", consumer.NewDailyMissedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator)))
	subscriber.On("expedition.launched", consumer.NewExpeditionLaunchedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator)))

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

	waitForShip := func(t *testing.T, userID string) database.Ship {
		t.Helper()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			ship, err := database.New(pool).GetByUser(t.Context(), parsedUserID)
			if err == nil {
				return ship
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for ship provisioning for user %s", userID)
		return database.Ship{}
	}

	countProcessed := func(t *testing.T, eventID string) int {
		t.Helper()
		parsedEventID, _ := sharedhttp.ParseUUID(eventID)
		var count int
		if err := pool.QueryRow(t.Context(), `SELECT COUNT(*) FROM processed_events WHERE event_id = $1`, parsedEventID).Scan(&count); err != nil {
			t.Fatalf("count processed_events: %v", err)
		}
		return count
	}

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
			Version:  1,
			UserID:   userID,
			Email:    "pilot@galaxify.io",
			Username: "pilot",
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

	t.Run("2_poison_payload_schema_violation_and_constraint_rejection_dead_letter_immediately", func(t *testing.T) {
		// Poison envelope JSON published directly to exchange.
		poisonMarker := "poison-" + uuid.New().String()
		if err := rawPubCh.Publish("galaxify.events", "daily.completed", false, false, amqp091.Publishing{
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

		// Schema violations must also dead-letter on attempt 1 without entering retry wait queues.
		schemaCases := []struct {
			name       string
			routingKey string
			body       func(eventID string) []byte
		}{
			{
				name:       "unsupported_envelope_version",
				routingKey: "daily.completed",
				body: func(eventID string) []byte {
					b, _ := json.Marshal(events.Envelope{
						EventId:    eventID,
						EventType:  "daily.completed",
						OccurredAt: time.Now().UTC(),
						Version:    2,
						Payload:    json.RawMessage(`{"version":1,"user_id":"` + uuid.New().String() + `","daily_id":"` + uuid.New().String() + `","difficulty":"EASY","reward_materials":5}`),
					})
					return b
				},
			},
			{
				name:       "unsupported_payload_version",
				routingKey: "daily.missed",
				body: func(eventID string) []byte {
					b, _ := json.Marshal(events.Envelope{
						EventId:    eventID,
						EventType:  "daily.missed",
						OccurredAt: time.Now().UTC(),
						Version:    1,
						Payload:    json.RawMessage(`{"version":99,"user_id":"` + uuid.New().String() + `","daily_id":"` + uuid.New().String() + `","damage_amount":5}`),
					})
					return b
				},
			},
			{
				name:       "mismatched_event_type",
				routingKey: "daily.completed",
				body: func(eventID string) []byte {
					b, _ := json.Marshal(events.Envelope{
						EventId:    eventID,
						EventType:  "user.deleted",
						OccurredAt: time.Now().UTC(),
						Version:    1,
						Payload:    json.RawMessage(`{"version":1,"user_id":"` + uuid.New().String() + `"}`),
					})
					return b
				},
			},
			{
				name:       "unexpected_additional_property",
				routingKey: "daily.completed",
				body: func(eventID string) []byte {
					b, _ := json.Marshal(events.Envelope{
						EventId:    eventID,
						EventType:  "daily.completed",
						OccurredAt: time.Now().UTC(),
						Version:    1,
						Payload:    json.RawMessage(`{"version":1,"user_id":"` + uuid.New().String() + `","daily_id":"` + uuid.New().String() + `","difficulty":"EASY","reward_materials":5,"extra":true}`),
					})
					return b
				},
			},
		}
		for _, tc := range schemaCases {
			evID := uuid.New().String()
			if err := rawPubCh.Publish("galaxify.events", tc.routingKey, false, false, amqp091.Publishing{
				ContentType: "application/json",
				Body:        tc.body(evID),
			}); err != nil {
				t.Fatalf("%s: publish: %v", tc.name, err)
			}
			schemaDL := waitForDeadLetter(t, inspectCh, evID, 3*time.Second)
			if schemaDL.RoutingKey != tc.routingKey {
				t.Errorf("%s: DLQ routing key = %q, want %q", tc.name, schemaDL.RoutingKey, tc.routingKey)
			}
			if _, hasRetry := schemaDL.Headers["x-retry-count"]; hasRetry {
				t.Errorf("%s: expected attempt-1 DLQ without x-retry-count, got %v", tc.name, schemaDL.Headers["x-retry-count"])
			}
		}

		// Constraint rejection (23514): launch expedition investing more than balance.
		userID := uuid.New().String()
		if err := publisher.Publish(t.Context(), "user.created", events.UserCreated{
			Version:  1,
			UserID:   userID,
			Email:    "constraint@galaxify.io",
			Username: "constraint",
		}); err != nil {
			t.Fatalf("publish user.created: %v", err)
		}
		waitForShip(t, userID)

		rejectEventID := uuid.New().String()
		if err := publisher.Publish(t.Context(), "expedition.launched", events.ExpeditionLaunched{
			Version:           1,
			UserID:            userID,
			ExpeditionID:      uuid.New().String(),
			MaterialsInvested: 9999,
			SuccessChance:     0.5,
			ResolveAt:         time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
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
		if err := rawPubCh.Publish("galaxify.events", "ship.test_recover", false, false, amqp091.Publishing{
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
		if err := publisher.Publish(t.Context(), "user.created", events.UserCreated{
			Version:  1,
			UserID:   userID,
			Email:    "dup@galaxify.io",
			Username: "dup",
		}); err != nil {
			t.Fatalf("publish user.created: %v", err)
		}
		waitForShip(t, userID)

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
		ship := waitForShip(t, userID)
		if ship.MaterialsBalance != 5 || ship.Revision != 1 {
			t.Errorf("ship = (balance=%d, rev=%d), want (5, 1)", ship.MaterialsBalance, ship.Revision)
		}
		if got := countProcessed(t, dupEventID); got != 1 {
			t.Errorf("processed_events count = %d, want 1", got)
		}
	})

	t.Run("6_expedition_launched_before_provisioning_retries_and_applies", func(t *testing.T) {
		userID := uuid.New().String()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		launchEventID := uuid.New().String()

		if err := publisher.Publish(t.Context(), "expedition.launched", events.ExpeditionLaunched{
			Version:           1,
			UserID:            userID,
			ExpeditionID:      uuid.New().String(),
			MaterialsInvested: 12,
			SuccessChance:     0.65,
			ResolveAt:         time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		}, events.WithEventID(launchEventID)); err != nil {
			t.Fatalf("publish expedition.launched: %v", err)
		}

		// Wait one retry hop, then seed the ship with sufficient materials.
		time.Sleep(30 * time.Millisecond)
		if _, err := pool.Exec(t.Context(), `INSERT INTO ships (user_id, hull_health, materials_balance, revision) VALUES ($1, 100, 20, 0)`, parsedUserID); err != nil {
			t.Fatalf("seed ship: %v", err)
		}

		deadline := time.Now().Add(5 * time.Second)
		var ship database.Ship
		for time.Now().Before(deadline) {
			s, err := database.New(pool).GetByUser(t.Context(), parsedUserID)
			if err == nil && s.MaterialsBalance == 8 {
				ship = s
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if ship.MaterialsBalance != 8 || ship.Revision != 1 {
			t.Fatalf("expected ship (balance=8, rev=1) after delayed expedition.launched retry, got (balance=%d, rev=%d)", ship.MaterialsBalance, ship.Revision)
		}
		if got := countProcessed(t, launchEventID); got != 1 {
			t.Fatalf("processed_events count = %d, want 1", got)
		}
	})

	t.Run("7_restart_redelivery_pre_commit_shutdown_preserves_retry_budget", func(t *testing.T) {
		userID := uuid.New().String()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		if _, err := pool.Exec(t.Context(), `INSERT INTO ships (user_id, hull_health, materials_balance, revision) VALUES ($1, 100, 0, 0)`, parsedUserID); err != nil {
			t.Fatalf("seed ship: %v", err)
		}

		const restartSvc = "ship-service-restart-a"
		const restartExchange = "test.restart.events"
		if err := inspectCh.ExchangeDeclare(restartExchange, "direct", true, false, false, false, nil); err != nil {
			t.Fatalf("declare restart exchange: %v", err)
		}
		if _, err := inspectCh.QueueDeclare(restartSvc+".daily.completed", true, false, false, false, amqp091.Table{"x-dead-letter-exchange": "galaxify.dlx"}); err != nil {
			t.Fatalf("declare restart queue: %v", err)
		}
		if err := inspectCh.QueueBind(restartSvc+".daily.completed", "daily.completed", restartExchange, false, nil); err != nil {
			t.Fatalf("bind restart queue: %v", err)
		}
		sub1Ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open sub1 channel: %v", err)
		}
		sub1, err := events.NewSubscriber(
			sub1Ch,
			restartSvc,
			events.WithRetrySchedule([]time.Duration{50 * time.Millisecond}),
			events.WithRetryChannelOpener(func() (events.PublisherChannel, error) {
				return conn.Channel()
			}),
		)
		if err != nil {
			t.Fatalf("new sub1: %v", err)
		}

		entered := make(chan struct{}, 1)
		sub1.On("daily.completed", func(ctx context.Context, eventType string, payload []byte) error {
			if err := validator.ValidateEnvelope(eventType, payload); err != nil {
				return events.NonRetryable(err)
			}
			select {
			case entered <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return events.Retryable(ctx.Err())
		})

		sub1Ctx, sub1Cancel := context.WithCancel(t.Context())
		if err := sub1.Start(sub1Ctx); err != nil {
			t.Fatalf("start sub1: %v", err)
		}

		eventID := uuid.New().String()
		payloadBytes, err := json.Marshal(events.DailyCompleted{
			Version:         1,
			UserID:          userID,
			DailyID:         uuid.New().String(),
			Difficulty:      "MEDIUM",
			RewardMaterials: 10,
		})
		if err != nil {
			t.Fatalf("marshal daily.completed payload: %v", err)
		}
		envBytes, err := json.Marshal(events.Envelope{
			EventId:    eventID,
			EventType:  "daily.completed",
			OccurredAt: time.Now().UTC(),
			Version:    1,
			Payload:    payloadBytes,
		})
		if err != nil {
			t.Fatalf("marshal daily.completed envelope: %v", err)
		}
		if err := rawPubCh.Publish(restartExchange, "daily.completed", false, false, amqp091.Publishing{
			ContentType: "application/json",
			Body:        envBytes,
		}); err != nil {
			t.Fatalf("publish daily.completed to restart exchange: %v", err)
		}

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for sub1 handler entry")
		}

		// Trigger graceful shutdown cleanly: start Shutdown (which stops deliveries
		// via channel.Cancel), then cancel the handler context so the in-flight
		// handler fails with context.Canceled and requeues without burning retry budget.
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutCancel()
		shutDone := make(chan error, 1)
		go func() {
			shutDone <- sub1.Shutdown(shutCtx)
		}()
		time.Sleep(50 * time.Millisecond)
		sub1Cancel()
		if err := <-shutDone; err != nil {
			t.Fatalf("shutdown sub1: %v", err)
		}

		// Inspect requeued message without losing it: read it, verify no x-retry-count, republish to queue.
		requeued, ok, err := inspectCh.Get(restartSvc+".daily.completed", false)
		if err != nil {
			t.Fatalf("get requeued message: %v", err)
		}
		if !ok {
			t.Fatalf("expected requeued message in %s.daily.completed", restartSvc)
		}
		if _, hasRetry := requeued.Headers["x-retry-count"]; hasRetry {
			t.Fatalf("graceful shutdown must not increment x-retry-count, got %v", requeued.Headers["x-retry-count"])
		}
		if err := requeued.Nack(false, true); err != nil {
			t.Fatalf("requeue inspected message: %v", err)
		}

		// Start subscriber 2 (restart) with the real idempotent consumer and schema validation.
		sub2Ch, err := conn.Channel()
		if err != nil {
			t.Fatalf("open sub2 channel: %v", err)
		}
		sub2, err := events.NewSubscriber(
			sub2Ch,
			restartSvc,
			events.WithRetrySchedule([]time.Duration{50 * time.Millisecond}),
			events.WithRetryChannelOpener(func() (events.PublisherChannel, error) {
				return conn.Channel()
			}),
		)
		if err != nil {
			t.Fatalf("new sub2: %v", err)
		}
		sub2.On("daily.completed", consumer.NewDailyCompletedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator)))
		sub2Ctx, sub2Cancel := context.WithCancel(t.Context())
		defer sub2Cancel()
		if err := sub2.Start(sub2Ctx); err != nil {
			t.Fatalf("start sub2: %v", err)
		}
		defer func() {
			sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer sCancel()
			_ = sub2.Shutdown(sCtx)
		}()

		deadline := time.Now().Add(5 * time.Second)
		var ship database.Ship
		for time.Now().Before(deadline) {
			s, err := database.New(pool).GetByUser(t.Context(), parsedUserID)
			if err == nil && s.MaterialsBalance == 10 {
				ship = s
				break
			}
			time.Sleep(30 * time.Millisecond)
		}
		if ship.MaterialsBalance != 10 || ship.Revision != 1 {
			t.Fatalf("after restart expected ship (balance=10, rev=1), got (balance=%d, rev=%d)", ship.MaterialsBalance, ship.Revision)
		}
		if got := countProcessed(t, eventID); got != 1 {
			t.Fatalf("after restart processed_events count = %d, want 1", got)
		}
	})

	t.Run("8_restart_redelivery_post_commit_pre_ack_deduplicates", func(t *testing.T) {
		userID := uuid.New().String()
		parsedUserID, _ := sharedhttp.ParseUUID(userID)
		if _, err := pool.Exec(t.Context(), `INSERT INTO ships (user_id, hull_health, materials_balance, revision) VALUES ($1, 100, 0, 0)`, parsedUserID); err != nil {
			t.Fatalf("seed ship: %v", err)
		}

		eventID := uuid.New().String()
		payload := events.DailyCompleted{
			Version:         1,
			UserID:          userID,
			DailyID:         uuid.New().String(),
			Difficulty:      "EASY",
			RewardMaterials: 7,
		}
		payloadBytes, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}
		envBytes, err := json.Marshal(events.Envelope{
			EventId:    eventID,
			EventType:  "daily.completed",
			OccurredAt: time.Now().UTC(),
			Version:    1,
			Payload:    payloadBytes,
		})
		if err != nil {
			t.Fatalf("marshal envelope: %v", err)
		}

		// Delivery 1 commits to PostgreSQL, simulating a crash before AMQP Ack.
		directHandler := consumer.NewDailyCompletedHandler(pool, idempotencyFactory, events.WithSchemaValidation(validator))
		if err := directHandler(t.Context(), "daily.completed", envBytes); err != nil {
			t.Fatalf("initial commit failed: %v", err)
		}
		shipBefore := waitForShip(t, userID)
		if shipBefore.MaterialsBalance != 7 || shipBefore.Revision != 1 {
			t.Fatalf("before redelivery ship = (balance=%d, rev=%d), want (7, 1)", shipBefore.MaterialsBalance, shipBefore.Revision)
		}

		// Delivery 2 arrives via RabbitMQ after restart with the exact same event_id.
		if err := rawPubCh.Publish("galaxify.events", "daily.completed", false, false, amqp091.Publishing{
			ContentType: "application/json",
			Body:        envBytes,
		}); err != nil {
			t.Fatalf("publish redelivery: %v", err)
		}

		time.Sleep(300 * time.Millisecond)
		shipAfter := waitForShip(t, userID)
		if shipAfter.MaterialsBalance != 7 || shipAfter.Revision != 1 {
			t.Fatalf("after redelivery ship = (balance=%d, rev=%d), want (7, 1)", shipAfter.MaterialsBalance, shipAfter.Revision)
		}
		if got := countProcessed(t, eventID); got != 1 {
			t.Fatalf("after redelivery processed_events count = %d, want 1", got)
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
