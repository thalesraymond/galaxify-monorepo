//go:build integration

package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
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

type faultyPublisher struct {
	delegate    events.EventPublisher
	unavailable atomic.Bool
}

func (p *faultyPublisher) Publish(ctx context.Context, eventType string, payload any, opts ...events.PublishOption) error {
	if p.unavailable.Load() {
		return errors.New("simulated broker unavailable")
	}
	return p.delegate.Publish(ctx, eventType, payload, opts...)
}

type recordingPublisher struct {
	delegate  events.EventPublisher
	mu        sync.Mutex
	published []string
}

func (p *recordingPublisher) Publish(ctx context.Context, eventType string, payload any, opts ...events.PublishOption) error {
	if err := p.delegate.Publish(ctx, eventType, payload, opts...); err != nil {
		return err
	}
	raw, _ := payload.(json.RawMessage)
	p.mu.Lock()
	p.published = append(p.published, string(raw))
	p.mu.Unlock()
	return nil
}

func (p *recordingPublisher) payloads() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, len(p.published))
	copy(out, p.published)
	return out
}

type barrierBatch struct {
	events.OutboxBatch
	listed     chan struct{}
	release    <-chan struct{}
	listedOnce sync.Once
}

func (b *barrierBatch) ListPending(ctx context.Context, maxRows int32) ([]events.OutboxRecord, error) {
	records, err := b.OutboxBatch.ListPending(ctx, maxRows)
	if err != nil {
		return nil, err
	}
	if len(records) > 0 {
		b.listedOnce.Do(func() { close(b.listed) })
	}
	return records, nil
}

func (b *barrierBatch) MarkPublished(ctx context.Context, id int64) error {
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.OutboxBatch.MarkPublished(ctx, id)
}

func (b *barrierBatch) Commit(ctx context.Context) error {
	select {
	case <-b.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.OutboxBatch.Commit(ctx)
}

type crashMode string

const (
	crashOnMarkPublished crashMode = "mark_published"
	crashOnCommit        crashMode = "commit"
)

type crashAfterPublishBatch struct {
	events.OutboxBatch
	mode crashMode
	err  error
}

func (b *crashAfterPublishBatch) MarkPublished(ctx context.Context, id int64) error {
	if b.mode == crashOnMarkPublished {
		return b.err
	}
	return b.OutboxBatch.MarkPublished(ctx, id)
}

func (b *crashAfterPublishBatch) Commit(ctx context.Context) error {
	if b.mode == crashOnCommit {
		return b.err
	}
	return b.OutboxBatch.Commit(ctx)
}

type outboxSeedRow struct {
	eventID     uuid.UUID
	eventType   string
	payload     string
	requestID   string
	traceparent string
	tracestate  string
	createdAt   time.Time
}

type recoveryDomainPayload struct {
	Version int `json:"version"`
	Amount  int `json:"amount"`
}

type testIdempotencyStore struct {
	tx pgx.Tx
}

func (s *testIdempotencyStore) InsertProcessedEvent(ctx context.Context, eventID pgtype.UUID) (int64, error) {
	tag, err := s.tx.Exec(ctx, `
		INSERT INTO processed_events (event_id)
		VALUES ($1)
		ON CONFLICT (event_id) DO NOTHING
	`, eventID)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

func newPgDrainer(pool *pgxpool.Pool, pub events.EventPublisher, logger *slog.Logger, wrap func(events.OutboxBatch) events.OutboxBatch) *events.OutboxDrainer {
	return events.NewOutboxDrainer(func(ctx context.Context) (events.OutboxBatch, error) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			return nil, err
		}
		batch := NewPgBatch(tx)
		if wrap != nil {
			batch = wrap(batch)
		}
		return batch, nil
	}, pub, logger)
}

func insertOutboxRows(t *testing.T, pool *pgxpool.Pool, rows []outboxSeedRow) {
	t.Helper()
	ctx := t.Context()
	for _, r := range rows {
		var reqID any
		if r.requestID != "" {
			reqID = r.requestID
		}
		var tp, ts any
		if r.traceparent != "" {
			tp = r.traceparent
		}
		if r.tracestate != "" {
			ts = r.tracestate
		}
		if _, err := pool.Exec(ctx, `
			INSERT INTO outbox (event_id, event_type, payload, request_id, status, created_at, traceparent, tracestate)
			VALUES ($1, $2, $3::jsonb, $4, 'PENDING', $5, $6, $7)
		`, r.eventID, r.eventType, r.payload, reqID, r.createdAt, tp, ts); err != nil {
			t.Fatalf("insert outbox row %s: %v", r.eventID, err)
		}
	}
}

func countOutboxByStatus(t *testing.T, pool *pgxpool.Pool, status string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM outbox WHERE status = $1`, status).Scan(&n); err != nil {
		t.Fatalf("count outbox status=%s: %v", status, err)
	}
	return n
}

func declareAndBindQueue(t *testing.T, ch *amqp091.Channel, queueName, routingKey string) {
	t.Helper()
	if _, err := ch.QueueDeclare(queueName, true, false, false, false, nil); err != nil {
		t.Fatalf("declare queue %s: %v", queueName, err)
	}
	if err := ch.QueueBind(queueName, routingKey, "galaxify.events", false, nil); err != nil {
		t.Fatalf("bind queue %s to %s: %v", queueName, routingKey, err)
	}
}

func waitForDeliveries(t *testing.T, ch *amqp091.Channel, queueName string, want int, timeout time.Duration) []amqp091.Delivery {
	t.Helper()
	var out []amqp091.Delivery
	deadline := time.Now().Add(timeout)
	for len(out) < want && time.Now().Before(deadline) {
		msg, ok, err := ch.Get(queueName, true)
		if err != nil {
			t.Fatalf("get from %s: %v", queueName, err)
		}
		if !ok {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		out = append(out, msg)
	}
	if len(out) != want {
		t.Fatalf("queue %s received %d deliveries, want %d", queueName, len(out), want)
	}
	return out
}

func decodeEnvelope(t *testing.T, body []byte) events.Envelope {
	t.Helper()
	var env events.Envelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("unmarshal envelope %q: %v", string(body), err)
	}
	return env
}

func headerStr(headers amqp091.Table, key string) string {
	if headers == nil {
		return ""
	}
	v, ok := headers[key]
	if !ok {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	case []byte:
		return string(s)
	default:
		return fmt.Sprint(v)
	}
}

func newTestPublisher(t *testing.T, conn *amqp091.Connection, logger *slog.Logger) (*events.Publisher, *amqp091.Channel) {
	t.Helper()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatalf("open publisher channel: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })

	pub, err := events.NewPublisher(ch, events.WithLogger(logger))
	if err != nil {
		t.Fatalf("new publisher: %v", err)
	}
	return pub, ch
}

func truncateOutbox(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `TRUNCATE TABLE outbox RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate outbox: %v", err)
	}
}

func TestOutboxRecoveryIntegration(t *testing.T) {
	amqpURL := startTestRabbitMQ(t)
	schemaDir := filepath.Join("..", "..", "..", "..", "apps", "user-service", "sql", "schema")
	pool := pgtest.New(t, schemaDir)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	conn, err := rabbitmq.Connect(amqpURL)
	if err != nil {
		t.Fatalf("connect rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	inspectCh, err := conn.Channel()
	if err != nil {
		t.Fatalf("open inspect channel: %v", err)
	}
	t.Cleanup(func() { _ = inspectCh.Close() })

	// Create a local domain-effect table with NO unique constraint on event_id so
	// deduplication is proven to come from events.NewIdempotentHandler + processed_events.
	if _, err := pool.Exec(t.Context(), `
		CREATE TABLE recovery_domain_effects (
			id       BIGSERIAL PRIMARY KEY,
			event_id UUID NOT NULL,
			amount   INT  NOT NULL
		)
	`); err != nil {
		t.Fatalf("create recovery_domain_effects: %v", err)
	}

	t.Run("1_broker_unavailability_and_recovery_without_http_or_domain_work", func(t *testing.T) {
		truncateOutbox(t, pool)
		pub, _ := newTestPublisher(t, conn, logger)

		eventType := "recovery.outage." + uuid.New().String()
		queueName := "test." + eventType
		declareAndBindQueue(t, inspectCh, queueName, eventType)

		base := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
		seeds := []outboxSeedRow{
			{
				eventID:     uuid.MustParse("10000000-0000-0000-0000-000000000001"),
				eventType:   eventType,
				payload:     `{"version":1,"seq":1}`,
				requestID:   "req-outage-1",
				traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
				tracestate:  "vendor=alpha",
				createdAt:   base,
			},
			{
				eventID:     uuid.MustParse("10000000-0000-0000-0000-000000000002"),
				eventType:   eventType,
				payload:     `{"version":1,"seq":2}`,
				requestID:   "req-outage-2",
				traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4737-00f067aa0ba902b8-01",
				tracestate:  "vendor=beta",
				createdAt:   base.Add(time.Minute),
			},
			{
				eventID:     uuid.MustParse("10000000-0000-0000-0000-000000000003"),
				eventType:   eventType,
				payload:     `{"version":1,"seq":3}`,
				requestID:   "req-outage-3",
				traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4738-00f067aa0ba902b9-01",
				tracestate:  "vendor=gamma",
				createdAt:   base.Add(2 * time.Minute),
			},
		}
		insertOutboxRows(t, pool, seeds)

		faulty := &faultyPublisher{delegate: pub}
		faulty.unavailable.Store(true)

		drainerOutage := newPgDrainer(pool, faulty, logger, nil)
		runnerOutage := NewRunner(
			drainerOutage,
			WithLogger(logger),
			WithSleep(func(context.Context, time.Duration) error { return nil }),
		)

		summary, err := runnerOutage.Run(t.Context(), t.Context())
		if err == nil {
			t.Fatal("outage Run() error = nil, want retry exhaustion error")
		}
		if summary.StopReason != StopReasonRetryExhaustion {
			t.Errorf("outage StopReason = %q, want %q", summary.StopReason, StopReasonRetryExhaustion)
		}
		if summary.AttemptedBatches != DefaultMaxConsecutiveFailures {
			t.Errorf("outage AttemptedBatches = %d, want %d", summary.AttemptedBatches, DefaultMaxConsecutiveFailures)
		}
		if summary.PublishedEvents != 0 || summary.FailedEvents == 0 {
			t.Errorf("outage summary = %+v, want PublishedEvents=0 FailedEvents>0", summary)
		}
		if got := countOutboxByStatus(t, pool, "PENDING"); got != len(seeds) {
			t.Fatalf("pending count after outage = %d, want %d", got, len(seeds))
		}

		// Confirm zero broker deliveries occurred during outage.
		if _, ok, err := inspectCh.Get(queueName, true); err != nil {
			t.Fatalf("check queue during outage: %v", err)
		} else if ok {
			t.Fatal("unexpected message delivered to broker during outage")
		}

		// Verify stored metadata in PostgreSQL is completely unchanged after rollback/failures.
		for _, want := range seeds {
			var status, reqID, tp, ts string
			var createdAt time.Time
			var publishedAt pgtype.Timestamptz
			if err := pool.QueryRow(t.Context(), `
				SELECT status, request_id, created_at, traceparent, tracestate, published_at
				FROM outbox WHERE event_id = $1
			`, want.eventID).Scan(&status, &reqID, &createdAt, &tp, &ts, &publishedAt); err != nil {
				t.Fatalf("query row %s: %v", want.eventID, err)
			}
			if status != "PENDING" || publishedAt.Valid {
				t.Errorf("row %s status=%s published_at.Valid=%t, want PENDING and NULL", want.eventID, status, publishedAt.Valid)
			}
			if reqID != want.requestID || !createdAt.Equal(want.createdAt) || tp != want.traceparent || ts != want.tracestate {
				t.Errorf("row %s metadata mutated: got req=%q created=%s tp=%q ts=%q", want.eventID, reqID, createdAt, tp, ts)
			}
		}

		// Broker recovers; run a fresh Relay invocation with zero HTTP traffic and zero new domain writes.
		faulty.unavailable.Store(false)
		drainerRecover := newPgDrainer(pool, faulty, logger, nil)
		runnerRecover := NewRunner(
			drainerRecover,
			WithLogger(logger),
			WithSleep(func(context.Context, time.Duration) error { return nil }),
		)

		recSummary, err := runnerRecover.Run(t.Context(), t.Context())
		if err != nil {
			t.Fatalf("recovery Run() error = %v", err)
		}
		if recSummary.StopReason != StopReasonEmpty {
			t.Errorf("recovery StopReason = %q, want %q", recSummary.StopReason, StopReasonEmpty)
		}
		if recSummary.PublishedEvents != len(seeds) || recSummary.FailedEvents != 0 {
			t.Errorf("recovery summary = %+v, want PublishedEvents=%d FailedEvents=0", recSummary, len(seeds))
		}
		if got := countOutboxByStatus(t, pool, "PENDING"); got != 0 {
			t.Errorf("pending count after recovery = %d, want 0", got)
		}
		if got := countOutboxByStatus(t, pool, "PUBLISHED"); got != len(seeds) {
			t.Errorf("published count after recovery = %d, want %d", got, len(seeds))
		}

		deliveries := waitForDeliveries(t, inspectCh, queueName, len(seeds), 5*time.Second)
		byID := make(map[string]amqp091.Delivery, len(deliveries))
		for _, d := range deliveries {
			env := decodeEnvelope(t, d.Body)
			byID[env.EventId] = d
		}
		for _, want := range seeds {
			d, ok := byID[want.eventID.String()]
			if !ok {
				t.Errorf("missing recovered event %s", want.eventID)
				continue
			}
			env := decodeEnvelope(t, d.Body)
			if env.EventType != want.eventType {
				t.Errorf("event %s type = %q, want %q", want.eventID, env.EventType, want.eventType)
			}
			if !env.OccurredAt.Equal(want.createdAt) {
				t.Errorf("event %s occurred_at = %s, want %s", want.eventID, env.OccurredAt, want.createdAt)
			}
			if got := headerStr(d.Headers, "x-request-id"); got != want.requestID {
				t.Errorf("event %s x-request-id = %q, want %q", want.eventID, got, want.requestID)
			}
			if got := headerStr(d.Headers, "traceparent"); got != want.traceparent {
				t.Errorf("event %s traceparent = %q, want %q", want.eventID, got, want.traceparent)
			}
			if got := headerStr(d.Headers, "tracestate"); got != want.tracestate {
				t.Errorf("event %s tracestate = %q, want %q", want.eventID, got, want.tracestate)
			}
		}
	})

	t.Run("2_concurrent_drainers_skip_locked_overlap", func(t *testing.T) {
		truncateOutbox(t, pool)
		pubA, _ := newTestPublisher(t, conn, logger)
		pubB, _ := newTestPublisher(t, conn, logger)

		eventType := "recovery.concurrent." + uuid.New().String()
		queueName := "test." + eventType
		declareAndBindQueue(t, inspectCh, queueName, eventType)

		base := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		const totalRows = 10
		const batchSize = int32(5)
		seeds := make([]outboxSeedRow, totalRows)
		for i := range totalRows {
			seeds[i] = outboxSeedRow{
				eventID:   uuid.New(),
				eventType: eventType,
				payload:   fmt.Sprintf(`{"version":1,"seq":%d}`, i+1),
				requestID: fmt.Sprintf("req-conc-%d", i+1),
				createdAt: base.Add(time.Duration(i) * time.Second),
			}
		}
		insertOutboxRows(t, pool, seeds)

		recA := &recordingPublisher{delegate: pubA}
		recB := &recordingPublisher{delegate: pubB}

		listedA := make(chan struct{})
		releaseA := make(chan struct{})
		drainerA := newPgDrainer(pool, recA, logger, func(b events.OutboxBatch) events.OutboxBatch {
			return &barrierBatch{
				OutboxBatch: b,
				listed:      listedA,
				release:     releaseA,
			}
		})
		drainerB := newPgDrainer(pool, recB, logger, nil)

		resACh := make(chan events.DrainResult, 1)
		drainCtx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()

		go func() {
			resACh <- drainerA.DrainBatch(drainCtx, batchSize)
		}()

		select {
		case <-listedA:
		case <-drainCtx.Done():
			t.Fatal("timed out waiting for drainer A to hold row locks after ListPending")
		}

		// Drainer B runs while A still holds FOR UPDATE SKIP LOCKED locks on rows 1..5.
		bCtx, bCancel := context.WithTimeout(drainCtx, 5*time.Second)
		defer bCancel()
		resB := drainerB.DrainBatch(bCtx, batchSize)
		if resB.HasFailure() || resB.Claimed != int(batchSize) || resB.Published != int(batchSize) {
			t.Fatalf("drainer B result = %+v, want Claimed=5 Published=5 no failure", resB)
		}

		// While A is still paused, rows 6..10 must already be PUBLISHED and rows 1..5 still PENDING.
		if got := countOutboxByStatus(t, pool, "PUBLISHED"); got != 5 {
			t.Errorf("published count before releasing A = %d, want 5", got)
		}
		if got := countOutboxByStatus(t, pool, "PENDING"); got != 5 {
			t.Errorf("pending count before releasing A = %d, want 5", got)
		}

		close(releaseA)
		resA := <-resACh
		if resA.HasFailure() || resA.Claimed != int(batchSize) || resA.Published != int(batchSize) {
			t.Fatalf("drainer A result = %+v, want Claimed=5 Published=5 no failure", resA)
		}

		// Assert A claimed/published rows 1..5 and B claimed/published rows 6..10 with zero overlap.
		// Compare decoded seq values because PostgreSQL jsonb normalizes key order and whitespace.
		extractSeq := func(raw string) int {
			var p struct {
				Seq int `json:"seq"`
			}
			if err := json.Unmarshal([]byte(raw), &p); err != nil {
				t.Fatalf("unmarshal published payload %q: %v", raw, err)
			}
			return p.Seq
		}
		wantA := make(map[int]bool, 5)
		wantB := make(map[int]bool, 5)
		for i := range 5 {
			wantA[i+1] = true
			wantB[i+6] = true
		}
		for _, p := range recA.payloads() {
			seq := extractSeq(p)
			if !wantA[seq] {
				t.Errorf("drainer A published unexpected seq %d (%s)", seq, p)
			}
			delete(wantA, seq)
		}
		for _, p := range recB.payloads() {
			seq := extractSeq(p)
			if !wantB[seq] {
				t.Errorf("drainer B published unexpected seq %d (%s)", seq, p)
			}
			delete(wantB, seq)
		}
		if len(wantA) != 0 || len(wantB) != 0 {
			t.Errorf("missing seq values: A=%v B=%v", wantA, wantB)
		}

		deliveries := waitForDeliveries(t, inspectCh, queueName, totalRows, 5*time.Second)
		seen := make(map[string]int, totalRows)
		for _, d := range deliveries {
			env := decodeEnvelope(t, d.Body)
			seen[env.EventId]++
		}
		if len(seen) != totalRows {
			t.Errorf("unique delivered event IDs = %d, want %d", len(seen), totalRows)
		}
		for id, count := range seen {
			if count != 1 {
				t.Errorf("event %s delivered %d times, want 1", id, count)
			}
		}
		if got := countOutboxByStatus(t, pool, "PENDING"); got != 0 {
			t.Errorf("pending count after concurrent drain = %d, want 0", got)
		}
	})

	t.Run("3_restart_after_publish_before_commit_one_domain_effect", func(t *testing.T) {
		for _, mode := range []crashMode{crashOnMarkPublished, crashOnCommit} {
			t.Run(string(mode), func(t *testing.T) {
				truncateOutbox(t, pool)
				pub, _ := newTestPublisher(t, conn, logger)

				eventType := fmt.Sprintf("recovery.crash.%s.%s", mode, uuid.New().String())
				tapQueue := "tap." + eventType
				declareAndBindQueue(t, inspectCh, tapQueue, eventType)

				subCh, err := conn.Channel()
				if err != nil {
					t.Fatalf("open subscriber channel: %v", err)
				}
				serviceName := "recovery-svc-" + string(mode)
				sub, err := events.NewSubscriber(subCh, serviceName, events.WithLogger(logger))
				if err != nil {
					t.Fatalf("new subscriber: %v", err)
				}

				processedCh := make(chan error, 4)
				idempotent := events.NewIdempotentHandler[recoveryDomainPayload](
					pool,
					func(tx pgx.Tx) events.IdempotencyStore { return &testIdempotencyStore{tx: tx} },
					func(ctx context.Context, tx pgx.Tx, env events.Envelope, data recoveryDomainPayload) error {
						evUUID, err := uuid.Parse(env.EventId)
						if err != nil {
							return err
						}
						_, err = tx.Exec(ctx, `
							INSERT INTO recovery_domain_effects (event_id, amount)
							VALUES ($1, $2)
						`, evUUID, data.Amount)
						return err
					},
					events.WithLogger(logger),
				)
				sub.On(eventType, func(ctx context.Context, et string, payload []byte) error {
					err := idempotent(ctx, et, payload)
					processedCh <- err
					return err
				})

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

				e1 := uuid.New()
				occurredAt := time.Date(2026, 12, 1, 10, 15, 30, 0, time.UTC)
				seed := outboxSeedRow{
					eventID:     e1,
					eventType:   eventType,
					payload:     `{"version":1,"amount":42}`,
					requestID:   "req-crash-" + string(mode),
					traceparent: "00-4bf92f3577b34da6a3ce929d0e0e4740-00f067aa0ba902c1-01",
					tracestate:  "vendor=crash",
					createdAt:   occurredAt,
				}
				insertOutboxRows(t, pool, []outboxSeedRow{seed})

				// Drainer 1 publishes to real RabbitMQ, then crashes before DB commit.
				drainer1 := newPgDrainer(pool, pub, logger, func(b events.OutboxBatch) events.OutboxBatch {
					return &crashAfterPublishBatch{
						OutboxBatch: b,
						mode:        mode,
						err:         fmt.Errorf("simulated crash during %s", mode),
					}
				})
				res1 := drainer1.DrainBatch(t.Context(), DefaultBatchSize)
				if !res1.HasFailure() || res1.Err == nil {
					t.Fatalf("drainer 1 result = %+v, want HasFailure=true Err!=nil", res1)
				}
				if got := countOutboxByStatus(t, pool, "PENDING"); got != 1 {
					t.Fatalf("pending count after crash = %d, want 1", got)
				}

				// Drainer 2 simulates the restarted relay job draining the still-PENDING row.
				drainer2 := newPgDrainer(pool, pub, logger, nil)
				runner2 := NewRunner(drainer2, WithLogger(logger))
				summary2, err := runner2.Run(t.Context(), t.Context())
				if err != nil {
					t.Fatalf("restarted Run() error = %v", err)
				}
				if summary2.StopReason != StopReasonEmpty || summary2.PublishedEvents != 1 {
					t.Fatalf("restarted summary = %+v, want StopReasonEmpty PublishedEvents=1", summary2)
				}
				if got := countOutboxByStatus(t, pool, "PENDING"); got != 0 {
					t.Errorf("pending count after restart = %d, want 0", got)
				}
				if got := countOutboxByStatus(t, pool, "PUBLISHED"); got != 1 {
					t.Errorf("published count after restart = %d, want 1", got)
				}

				// Verify the tap queue observed BOTH deliveries with identical immutable metadata.
				deliveries := waitForDeliveries(t, inspectCh, tapQueue, 2, 5*time.Second)
				env1 := decodeEnvelope(t, deliveries[0].Body)
				env2 := decodeEnvelope(t, deliveries[1].Body)
				if env1.EventId != e1.String() || env2.EventId != e1.String() {
					t.Errorf("event IDs = (%s, %s), want both %s", env1.EventId, env2.EventId, e1)
				}
				if env1.EventType != env2.EventType || env1.Version != env2.Version {
					t.Errorf("envelope type/version mismatch: %+v vs %+v", env1, env2)
				}
				if !env1.OccurredAt.Equal(occurredAt) || !env2.OccurredAt.Equal(occurredAt) {
					t.Errorf("occurred_at mismatch: got (%s, %s), want %s", env1.OccurredAt, env2.OccurredAt, occurredAt)
				}
				if string(env1.Payload) != string(env2.Payload) {
					t.Errorf("payload mismatch: %s vs %s", env1.Payload, env2.Payload)
				}
				for _, hdr := range []string{"x-request-id", "traceparent", "tracestate"} {
					h1 := headerStr(deliveries[0].Headers, hdr)
					h2 := headerStr(deliveries[1].Headers, hdr)
					if h1 == "" || h1 != h2 {
						t.Errorf("header %s mismatch across replay: %q vs %q", hdr, h1, h2)
					}
				}

				// Wait for the real Subscriber + NewIdempotentHandler to process BOTH deliveries.
				for i := range 2 {
					select {
					case hErr := <-processedCh:
						if hErr != nil {
							t.Fatalf("subscriber delivery %d returned error: %v", i+1, hErr)
						}
					case <-time.After(5 * time.Second):
						t.Fatalf("timed out waiting for subscriber delivery %d", i+1)
					}
				}

				var processedCount int
				if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM processed_events WHERE event_id = $1`, e1).Scan(&processedCount); err != nil {
					t.Fatalf("count processed_events: %v", err)
				}
				if processedCount != 1 {
					t.Errorf("processed_events count for %s = %d, want 1", e1, processedCount)
				}

				var effectCount, effectSum int
				if err := pool.QueryRow(t.Context(), `
					SELECT count(*), coalesce(sum(amount), 0)
					FROM recovery_domain_effects
					WHERE event_id = $1
				`, e1).Scan(&effectCount, &effectSum); err != nil {
					t.Fatalf("count recovery_domain_effects: %v", err)
				}
				if effectCount != 1 || effectSum != 42 {
					t.Errorf("domain effects = (count=%d, sum=%d), want (1, 42)", effectCount, effectSum)
				}
			})
		}
	})

	t.Run("4_backlog_larger_than_one_batch_and_batch_cap_continuation", func(t *testing.T) {
		t.Run("single_run_drains_125_rows", func(t *testing.T) {
			truncateOutbox(t, pool)
			pub, _ := newTestPublisher(t, conn, logger)

			eventType := "recovery.backlog125." + uuid.New().String()
			queueName := "test." + eventType
			declareAndBindQueue(t, inspectCh, queueName, eventType)

			const total = 125
			base := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
			seeds := make([]outboxSeedRow, total)
			wantIDs := make(map[string]bool, total)
			for i := range total {
				id := uuid.New()
				wantIDs[id.String()] = true
				seeds[i] = outboxSeedRow{
					eventID:   id,
					eventType: eventType,
					payload:   fmt.Sprintf(`{"version":1,"seq":%d}`, i+1),
					requestID: fmt.Sprintf("req-b125-%d", i+1),
					createdAt: base.Add(time.Duration(i) * time.Millisecond),
				}
			}
			insertOutboxRows(t, pool, seeds)

			drainer := newPgDrainer(pool, pub, logger, nil)
			runner := NewRunner(drainer, WithLogger(logger)) // Default BatchSize=50, MaxBatches=20

			summary, err := runner.Run(t.Context(), t.Context())
			if err != nil {
				t.Fatalf("Run() error = %v", err)
			}
			if summary.StopReason != StopReasonEmpty {
				t.Errorf("StopReason = %q, want %q", summary.StopReason, StopReasonEmpty)
			}
			if summary.CapacityLimited {
				t.Error("CapacityLimited = true, want false")
			}
			// 50 + 50 + 25 + empty check = 4 attempted batches.
			if summary.AttemptedBatches != 4 || summary.PublishedEvents != total || summary.FailedEvents != 0 {
				t.Errorf("summary = %+v, want AttemptedBatches=4 PublishedEvents=%d FailedEvents=0", summary, total)
			}
			if got := countOutboxByStatus(t, pool, "PENDING"); got != 0 {
				t.Errorf("pending count = %d, want 0", got)
			}

			deliveries := waitForDeliveries(t, inspectCh, queueName, total, 10*time.Second)
			for _, d := range deliveries {
				env := decodeEnvelope(t, d.Body)
				delete(wantIDs, env.EventId)
			}
			if len(wantIDs) != 0 {
				t.Errorf("missing %d delivered events", len(wantIDs))
			}
		})

		t.Run("batch_cap_continuation_120_rows", func(t *testing.T) {
			truncateOutbox(t, pool)
			pub, _ := newTestPublisher(t, conn, logger)

			eventType := "recovery.backlog120." + uuid.New().String()
			queueName := "test." + eventType
			declareAndBindQueue(t, inspectCh, queueName, eventType)

			const total = 120
			base := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
			seeds := make([]outboxSeedRow, total)
			wantIDs := make(map[string]bool, total)
			for i := range total {
				id := uuid.New()
				wantIDs[id.String()] = true
				seeds[i] = outboxSeedRow{
					eventID:   id,
					eventType: eventType,
					payload:   fmt.Sprintf(`{"version":1,"seq":%d}`, i+1),
					requestID: fmt.Sprintf("req-b120-%d", i+1),
					createdAt: base.Add(time.Duration(i) * time.Millisecond),
				}
			}
			insertOutboxRows(t, pool, seeds)

			cfg := DefaultConfig()
			cfg.BatchSize = 50
			cfg.MaxBatches = 2

			drainer1 := newPgDrainer(pool, pub, logger, nil)
			runner1 := NewRunner(drainer1, WithConfig(cfg), WithLogger(logger))
			summary1, err := runner1.Run(t.Context(), t.Context())
			if err != nil {
				t.Fatalf("Run 1 error = %v, want nil (capacity-limited)", err)
			}
			if summary1.StopReason != StopReasonBatchCap || !summary1.CapacityLimited {
				t.Errorf("Run 1 summary = %+v, want StopReasonBatchCap CapacityLimited=true", summary1)
			}
			if summary1.AttemptedBatches != 2 || summary1.PublishedEvents != 100 {
				t.Errorf("Run 1 summary = %+v, want AttemptedBatches=2 PublishedEvents=100", summary1)
			}
			if got := countOutboxByStatus(t, pool, "PENDING"); got != 20 {
				t.Fatalf("pending count after Run 1 = %d, want 20", got)
			}

			// Run 2 resumes without any HTTP traffic or new domain writes.
			drainer2 := newPgDrainer(pool, pub, logger, nil)
			runner2 := NewRunner(drainer2, WithConfig(cfg), WithLogger(logger))
			summary2, err := runner2.Run(t.Context(), t.Context())
			if err != nil {
				t.Fatalf("Run 2 error = %v", err)
			}
			if summary2.StopReason != StopReasonEmpty || summary2.CapacityLimited {
				t.Errorf("Run 2 summary = %+v, want StopReasonEmpty CapacityLimited=false", summary2)
			}
			if summary2.AttemptedBatches != 2 || summary2.PublishedEvents != 20 {
				t.Errorf("Run 2 summary = %+v, want AttemptedBatches=2 PublishedEvents=20", summary2)
			}
			if got := countOutboxByStatus(t, pool, "PENDING"); got != 0 {
				t.Errorf("pending count after Run 2 = %d, want 0", got)
			}

			deliveries := waitForDeliveries(t, inspectCh, queueName, total, 10*time.Second)
			for _, d := range deliveries {
				env := decodeEnvelope(t, d.Body)
				delete(wantIDs, env.EventId)
			}
			if len(wantIDs) != 0 {
				t.Errorf("missing %d delivered events", len(wantIDs))
			}
		})
	})
}
