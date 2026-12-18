package events

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

type fakeTx struct {
	pgx.Tx
	committed   bool
	rolledBack  bool
	commitErr   error
	rollbackErr error
}

func (f *fakeTx) Commit(ctx context.Context) error {
	f.committed = true
	return f.commitErr
}

func (f *fakeTx) Rollback(ctx context.Context) error {
	f.rolledBack = true
	return f.rollbackErr
}

type fakeTxStarter struct {
	beginCalls int
	beginErr   error
	tx         *fakeTx
}

func (f *fakeTxStarter) Begin(ctx context.Context) (pgx.Tx, error) {
	f.beginCalls++
	if f.beginErr != nil {
		return nil, f.beginErr
	}
	return f.tx, nil
}

type fakeIdempotencyStore struct {
	rowsAffected int64
	insertErr    error
	insertedIDs  []pgtype.UUID
}

func (f *fakeIdempotencyStore) InsertProcessedEvent(ctx context.Context, eventID pgtype.UUID) (int64, error) {
	f.insertedIDs = append(f.insertedIDs, eventID)
	if f.insertErr != nil {
		return 0, f.insertErr
	}
	return f.rowsAffected, nil
}

type testPayload struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

func newTestEnvelopeBytes(t *testing.T, eventID, eventType string, payload any) []byte {
	t.Helper()
	var payloadBytes []byte
	switch p := payload.(type) {
	case []byte:
		payloadBytes = p
	case json.RawMessage:
		payloadBytes = p
	default:
		var err error
		payloadBytes, err = json.Marshal(payload)
		if err != nil {
			t.Fatalf("failed to marshal test payload: %v", err)
		}
	}

	env := Envelope{
		EventId:    eventID,
		EventType:  eventType,
		OccurredAt: time.Now().UTC(),
		Version:    1,
		Payload:    payloadBytes,
	}
	envBytes, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("failed to marshal test envelope: %v", err)
	}
	return envBytes
}

func TestIdempotentHandler_FastFailValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("malformed envelope JSON returns error without opening transaction", func(t *testing.T) {
		txStarter := &fakeTxStarter{tx: &fakeTx{}}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		handlerCalled := false

		handler := NewIdempotentHandler(
			txStarter,
			func(tx pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				handlerCalled = true
				return nil
			},
		)

		err := handler(ctx, "test.event", []byte("invalid-json"))
		if err == nil {
			t.Fatal("expected error on malformed envelope JSON, got nil")
		}
		if txStarter.beginCalls != 0 {
			t.Fatalf("expected 0 Begin calls, got %d", txStarter.beginCalls)
		}
		if handlerCalled {
			t.Fatal("expected handler not to be called")
		}
	})

	t.Run("invalid UUID in event_id returns error without opening transaction", func(t *testing.T) {
		txStarter := &fakeTxStarter{tx: &fakeTx{}}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		handlerCalled := false

		handler := NewIdempotentHandler(
			txStarter,
			func(tx pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				handlerCalled = true
				return nil
			},
		)

		envBytes := newTestEnvelopeBytes(t, "not-a-valid-uuid", "test.event", testPayload{Name: "alice", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error on invalid UUID, got nil")
		}
		if txStarter.beginCalls != 0 {
			t.Fatalf("expected 0 Begin calls, got %d", txStarter.beginCalls)
		}
		if handlerCalled {
			t.Fatal("expected handler not to be called")
		}
	})

	t.Run("malformed inner payload JSON returns error without opening transaction", func(t *testing.T) {
		txStarter := &fakeTxStarter{tx: &fakeTx{}}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		handlerCalled := false

		handler := NewIdempotentHandler(
			txStarter,
			func(tx pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				handlerCalled = true
				return nil
			},
		)

		envBytes := newTestEnvelopeBytes(t, uuid.New().String(), "test.event", json.RawMessage(`{"count": "not-an-int"}`))

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error on malformed inner payload JSON, got nil")
		}
		if txStarter.beginCalls != 0 {
			t.Fatalf("expected 0 Begin calls, got %d", txStarter.beginCalls)
		}
		if handlerCalled {
			t.Fatal("expected handler not to be called")
		}
	})
}

func TestIdempotentHandler_ExecutionLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("first time event invokes handler, commits tx, and returns nil", func(t *testing.T) {
		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		var receivedData testPayload
		var receivedEnv Envelope
		var receivedTx pgx.Tx

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				receivedTx = tx
				receivedEnv = env
				receivedData = data
				return nil
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "bob", Count: 42})

		err := handler(ctx, "test.event", envBytes)
		if err != nil {
			t.Fatalf("expected nil error, got %v", err)
		}

		if txStarter.beginCalls != 1 {
			t.Fatalf("expected 1 Begin call, got %d", txStarter.beginCalls)
		}
		if len(store.insertedIDs) != 1 {
			t.Fatalf("expected 1 event inserted, got %d", len(store.insertedIDs))
		}
		if receivedTx != tx {
			t.Fatalf("expected handler to receive tx")
		}
		if receivedEnv.EventId != eventID {
			t.Fatalf("expected env.EventId %q, got %q", eventID, receivedEnv.EventId)
		}
		if receivedData.Name != "bob" || receivedData.Count != 42 {
			t.Fatalf("expected deserialized data bob/42, got %+v", receivedData)
		}
		if !tx.committed {
			t.Fatal("expected tx to be committed")
		}
	})

	t.Run("duplicate event skips handler, rolls back tx, and returns nil", func(t *testing.T) {
		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 0}
		handlerCalled := false

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				handlerCalled = true
				return nil
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "charlie", Count: 3})

		err := handler(ctx, "test.event", envBytes)
		if err != nil {
			t.Fatalf("expected nil error (Ack), got %v", err)
		}

		if handlerCalled {
			t.Fatal("expected handler NOT to be called for duplicate event")
		}
		if !tx.rolledBack {
			t.Fatal("expected tx to be rolled back")
		}
		if tx.committed {
			t.Fatal("expected tx NOT to be committed")
		}
	})

	t.Run("pool.Begin error returns error immediately", func(t *testing.T) {
		beginErr := errors.New("db connection down")
		txStarter := &fakeTxStarter{beginErr: beginErr}
		store := &fakeIdempotencyStore{rowsAffected: 1}

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return nil
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "dave", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, beginErr) {
			t.Fatalf("expected wrapped beginErr, got %v", err)
		}
	})

	t.Run("store.InsertProcessedEvent error rolls back and returns error", func(t *testing.T) {
		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		insertErr := errors.New("unique constraint query error")
		store := &fakeIdempotencyStore{insertErr: insertErr}
		handlerCalled := false

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				handlerCalled = true
				return nil
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "eve", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, insertErr) {
			t.Fatalf("expected wrapped insertErr, got %v", err)
		}
		if handlerCalled {
			t.Fatal("expected handler NOT to be called")
		}
		if !tx.rolledBack {
			t.Fatal("expected tx to be rolled back")
		}
	})

	t.Run("handler error rolls back and returns error", func(t *testing.T) {
		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		domainErr := errors.New("domain validation failed")

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return domainErr
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "frank", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, domainErr) {
			t.Fatalf("expected wrapped domainErr, got %v", err)
		}
		if !tx.rolledBack {
			t.Fatal("expected tx to be rolled back")
		}
		if tx.committed {
			t.Fatal("expected tx NOT to be committed")
		}
	})

	t.Run("commit error returns error", func(t *testing.T) {
		commitErr := errors.New("commit failed")
		tx := &fakeTx{commitErr: commitErr}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 1}

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return nil
			},
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "grace", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if !errors.Is(err, commitErr) {
			t.Fatalf("expected wrapped commitErr, got %v", err)
		}
		if !tx.committed {
			t.Fatal("expected Commit to have been called")
		}
	})

	t.Run("custom logger option records logs", func(t *testing.T) {
		var buf bytes.Buffer
		customLogger := slog.New(slog.NewTextHandler(&buf, nil))

		tx := &fakeTx{}
		txStarter := &fakeTxStarter{tx: tx}
		store := &fakeIdempotencyStore{rowsAffected: 1}

		handler := NewIdempotentHandler(
			txStarter,
			func(t pgx.Tx) IdempotencyStore { return store },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return nil
			},
			WithLogger(customLogger),
		)

		eventID := uuid.New().String()
		envBytes := newTestEnvelopeBytes(t, eventID, "test.event", testPayload{Name: "heidi", Count: 1})

		err := handler(ctx, "test.event", envBytes)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		logOutput := buf.String()
		if !bytes.Contains(buf.Bytes(), []byte("successfully processed event")) {
			t.Fatalf("expected custom logger to contain success log, got: %s", logOutput)
		}
	})
}

func TestNewIdempotentHandlerClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("malformed envelope, invalid event_id, and malformed payload are non-retryable", func(t *testing.T) {
		handler := NewIdempotentHandler(
			&fakeTxStarter{},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error { return nil },
		)

		cases := []struct {
			name string
			body []byte
		}{
			{name: "bad envelope json", body: []byte("not-json")},
			{name: "invalid uuid", body: newTestEnvelopeBytes(t, "bad-uuid", "test.event", testPayload{})},
			{name: "bad inner payload", body: []byte(`{"event_id":"` + uuid.New().String() + `","event_type":"test.event","payload":{"count":"oops"}}`)},
		}
		for _, tc := range cases {
			err := handler(ctx, "test.event", tc.body)
			if err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
			if IsRetryable(err) {
				t.Errorf("%s: expected non-retryable error, got retryable: %v", tc.name, err)
			}
		}
	})

	t.Run("transaction Begin, InsertProcessedEvent, and Commit failures are retryable", func(t *testing.T) {
		envBytes := newTestEnvelopeBytes(t, uuid.New().String(), "test.event", testPayload{Name: "a", Count: 1})

		beginHandler := NewIdempotentHandler(
			&fakeTxStarter{beginErr: errors.New("pool exhausted")},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error { return nil },
		)
		if err := beginHandler(ctx, "test.event", envBytes); !IsRetryable(err) {
			t.Errorf("Begin error should be retryable, got %v", err)
		}

		insertHandler := NewIdempotentHandler(
			&fakeTxStarter{tx: &fakeTx{}},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{insertErr: errors.New("connection reset")} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error { return nil },
		)
		if err := insertHandler(ctx, "test.event", envBytes); !IsRetryable(err) {
			t.Errorf("InsertProcessedEvent error should be retryable, got %v", err)
		}

		commitHandler := NewIdempotentHandler(
			&fakeTxStarter{tx: &fakeTx{commitErr: errors.New("commit timeout")}},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{rowsAffected: 1} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error { return nil },
		)
		if err := commitHandler(ctx, "test.event", envBytes); !IsRetryable(err) {
			t.Errorf("Commit error should be retryable, got %v", err)
		}
	})

	t.Run("preserves domain handler Retryable and unmarked non-retryable classification", func(t *testing.T) {
		envBytes := newTestEnvelopeBytes(t, uuid.New().String(), "test.event", testPayload{Name: "a", Count: 1})

		retryHandler := NewIdempotentHandler(
			&fakeTxStarter{tx: &fakeTx{}},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{rowsAffected: 1} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return Retryable(errors.New("missing provisioning"))
			},
		)
		if err := retryHandler(ctx, "test.event", envBytes); !IsRetryable(err) {
			t.Errorf("expected Retryable domain error to stay retryable, got %v", err)
		}

		failClosedHandler := NewIdempotentHandler(
			&fakeTxStarter{tx: &fakeTx{}},
			func(t pgx.Tx) IdempotencyStore { return &fakeIdempotencyStore{rowsAffected: 1} },
			func(ctx context.Context, tx pgx.Tx, env Envelope, data testPayload) error {
				return errors.New("terminal business rejection")
			},
		)
		if err := failClosedHandler(ctx, "test.event", envBytes); IsRetryable(err) {
			t.Errorf("expected unmarked domain error to fail closed (non-retryable), got %v", err)
		}
	})
}
