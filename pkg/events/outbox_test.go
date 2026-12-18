package events

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
)

type outboxBatchMock struct {
	records     []OutboxRecord
	marked      []int64
	committed   bool
	rolledBack  bool
	listErr     error
	markErr     error
	markErrOnID int64
	commitErr   error
}

func (m *outboxBatchMock) ListPending(context.Context, int32) ([]OutboxRecord, error) {
	if m.listErr != nil {
		return nil, m.listErr
	}
	return m.records, nil
}

func (m *outboxBatchMock) MarkPublished(_ context.Context, id int64) error {
	if m.markErr != nil && (m.markErrOnID == 0 || m.markErrOnID == id) {
		return m.markErr
	}
	m.marked = append(m.marked, id)
	return nil
}

func (m *outboxBatchMock) Commit(context.Context) error {
	if m.commitErr != nil {
		return m.commitErr
	}
	m.committed = true
	return nil
}

func (m *outboxBatchMock) Rollback(context.Context) error {
	m.rolledBack = true
	return nil
}

type outboxPublisherMock struct {
	err        error
	errByID    map[string]error
	eventType  string
	payload    any
	requestID  string
	occurredAt time.Time
	published  []string
}

func (m *outboxPublisherMock) Publish(ctx context.Context, eventType string, payload any, opts ...PublishOption) error {
	applied := applyPublishOptions(opts)
	m.eventType = eventType
	m.payload = payload
	m.requestID = sharedhttp.RequestIDFromContext(ctx)
	m.occurredAt = applied.occurredAt
	if err := m.errByID[applied.eventID]; err != nil {
		return err
	}
	if m.err != nil {
		return m.err
	}
	m.published = append(m.published, applied.eventID)
	return nil
}

func TestOutboxDrainerDrain(t *testing.T) {
	tests := []struct {
		name       string
		publishErr error
		wantMarked bool
	}{
		{name: "publishes and marks pending event", wantMarked: true},
		{name: "leaves event pending when publish fails", publishErr: errors.New("broker unavailable")},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			batch := &outboxBatchMock{records: []OutboxRecord{{
				ID: 7, EventID: "7e850eae-c44e-45f8-9392-492e7b6b3c10",
				EventType: "expedition.launched", Payload: []byte(`{"version":1}`), RequestID: "launch-request",
				OccurredAt: time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC),
			}}}
			publisher := &outboxPublisherMock{err: test.publishErr}
			drainer := NewOutboxDrainer(
				func(context.Context) (OutboxBatch, error) { return batch, nil },
				publisher,
				slog.New(slog.NewTextHandler(io.Discard, nil)),
			)

			drainer.Drain(t.Context(), 50)

			if !batch.committed {
				t.Error("transaction was not committed")
			}
			if got := len(batch.marked) == 1; got != test.wantMarked {
				t.Errorf("marked = %v, want marked %t", batch.marked, test.wantMarked)
			}
			if publisher.eventType != "expedition.launched" {
				t.Errorf("event type = %q, want expedition.launched", publisher.eventType)
			}
			if publisher.requestID != "launch-request" {
				t.Errorf("request ID = %q, want launch-request", publisher.requestID)
			}
			wantOccurredAt := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
			if !publisher.occurredAt.Equal(wantOccurredAt) {
				t.Errorf("occurred_at = %s, want %s", publisher.occurredAt, wantOccurredAt)
			}
		})
	}
}

type fakeOutboxRow struct {
	ID        int64
	EventID   pgtype.UUID
	EventType string
	Payload   []byte
	CreatedAt time.Time
}

type fakeOutboxQueries struct {
	rows   []fakeOutboxRow
	limit  int32
	marked []int64
}

func (q *fakeOutboxQueries) ListPendingOutbox(_ context.Context, limit int32) ([]fakeOutboxRow, error) {
	q.limit = limit
	return q.rows, nil
}

func (q *fakeOutboxQueries) MarkOutboxPublished(_ context.Context, id int64) error {
	q.marked = append(q.marked, id)
	return nil
}

type fakeOutboxTx struct {
	pgx.Tx
	committed  bool
	rolledBack bool
}

func (tx *fakeOutboxTx) Commit(context.Context) error   { tx.committed = true; return nil }
func (tx *fakeOutboxTx) Rollback(context.Context) error { tx.rolledBack = true; return nil }

func TestNewOutboxBatch(t *testing.T) {
	eventID := uuid.MustParse("7e850eae-c44e-45f8-9392-492e7b6b3c10")
	createdAt := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	queries := &fakeOutboxQueries{rows: []fakeOutboxRow{{
		ID: 7, EventID: pgtype.UUID{Bytes: eventID, Valid: true},
		EventType: "daily.completed", Payload: []byte(`{"version":1}`), CreatedAt: createdAt,
	}}}
	tx := &fakeOutboxTx{}
	batch := NewOutboxBatch(tx, queries, func(row fakeOutboxRow) OutboxRecord {
		return NewOutboxRecord(row.ID, row.EventID, row.EventType, row.Payload, "req-1", row.CreatedAt)
	})

	records, err := batch.ListPending(t.Context(), 25)
	if err != nil {
		t.Fatalf("ListPending() error = %v", err)
	}
	if queries.limit != 25 {
		t.Errorf("limit = %d, want 25", queries.limit)
	}
	if len(records) != 1 {
		t.Fatalf("records = %d, want 1", len(records))
	}
	if records[0].ID != 7 || records[0].EventID != eventID.String() || records[0].EventType != "daily.completed" {
		t.Errorf("record = %+v", records[0])
	}
	if records[0].RequestID != "req-1" || !records[0].OccurredAt.Equal(createdAt) {
		t.Errorf("record metadata = %+v", records[0])
	}

	if err := batch.MarkPublished(t.Context(), 7); err != nil {
		t.Fatalf("MarkPublished() error = %v", err)
	}
	if len(queries.marked) != 1 || queries.marked[0] != 7 {
		t.Errorf("marked = %v, want [7]", queries.marked)
	}

	if err := batch.Commit(t.Context()); err != nil {
		t.Fatalf("Commit() error = %v", err)
	}
	if !tx.committed {
		t.Error("transaction was not committed")
	}
	if err := batch.Rollback(t.Context()); err != nil {
		t.Fatalf("Rollback() error = %v", err)
	}
	if !tx.rolledBack {
		t.Error("transaction was not rolled back")
	}
}

func TestNewOutboxRecordCopiesPayload(t *testing.T) {
	eventID := uuid.MustParse("7e850eae-c44e-45f8-9392-492e7b6b3c10")
	payload := []byte(`{"version":1}`)

	record := NewOutboxRecord(1, pgtype.UUID{Bytes: eventID, Valid: true}, "user.created", payload, "", time.Time{})
	payload[0] = 'X'

	if string(record.Payload) != `{"version":1}` {
		t.Errorf("payload = %q, want an independent copy", record.Payload)
	}
	if record.EventID != eventID.String() {
		t.Errorf("event id = %q, want %q", record.EventID, eventID.String())
	}
}

func TestOutboxDrainerDrainAfterRequest(t *testing.T) {
	drainStarted := make(chan struct{}, 1)
	batch := &outboxBatchMock{}
	drainer := NewOutboxDrainer(func(context.Context) (OutboxBatch, error) {
		drainStarted <- struct{}{}
		return batch, nil
	}, &outboxPublisherMock{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	nextCalled := false
	handler := drainer.DrainAfterRequest(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusNoContent)
	}), 50)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/health", nil))

	if !nextCalled || recorder.Code != http.StatusNoContent {
		t.Fatalf("wrapped handler response = called %t, status %d", nextCalled, recorder.Code)
	}
	select {
	case <-drainStarted:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("drain was not triggered after request")
	}
}

func TestOutboxDrainerDrainBatch(t *testing.T) {
	occurredAt := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	rec1 := OutboxRecord{
		ID: 1, EventID: "11111111-1111-1111-1111-111111111111",
		EventType: "daily.completed", Payload: []byte(`{"version":1}`), RequestID: "req-1", OccurredAt: occurredAt,
	}
	rec2 := OutboxRecord{
		ID: 2, EventID: "22222222-2222-2222-2222-222222222222",
		EventType: "daily.completed", Payload: []byte(`{"version":1}`), RequestID: "req-2", OccurredAt: occurredAt,
	}

	t.Run("empty batch", func(t *testing.T) {
		batch := &outboxBatchMock{}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			&outboxPublisherMock{},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if !res.Empty() || !res.Succeeded() || res.HasFailure() {
			t.Fatalf("result = %+v, want empty succeeded", res)
		}
		if res.Claimed != 0 || res.Published != 0 || res.Failed != 0 || res.Err != nil {
			t.Fatalf("unexpected counts in %+v", res)
		}
	})

	t.Run("full batch success", func(t *testing.T) {
		batch := &outboxBatchMock{records: []OutboxRecord{rec1, rec2}}
		pub := &outboxPublisherMock{}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			pub,
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if res.Empty() || !res.Succeeded() || res.HasFailure() {
			t.Fatalf("result = %+v, want succeeded non-empty", res)
		}
		if res.Claimed != 2 || res.Published != 2 || res.Failed != 0 {
			t.Fatalf("counts = %+v, want Claimed=2 Published=2 Failed=0", res)
		}
		if !batch.committed || len(batch.marked) != 2 {
			t.Fatalf("batch committed=%t marked=%v, want committed=true marked=[1 2]", batch.committed, batch.marked)
		}
	})

	t.Run("partial publication failure counts as failure and leaves failed row pending", func(t *testing.T) {
		batch := &outboxBatchMock{records: []OutboxRecord{rec1, rec2}}
		pub := &outboxPublisherMock{errByID: map[string]error{rec1.EventID: errors.New("broker nack")}}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			pub,
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if res.Succeeded() || !res.HasFailure() || res.Empty() {
			t.Fatalf("result = %+v, want HasFailure=true Succeeded=false", res)
		}
		if res.Claimed != 2 || res.Published != 1 || res.Failed != 1 || res.Err != nil {
			t.Fatalf("counts = %+v, want Claimed=2 Published=1 Failed=1 Err=nil", res)
		}
		if !batch.committed || len(batch.marked) != 1 || batch.marked[0] != rec2.ID {
			t.Fatalf("batch committed=%t marked=%v, want committed=true marked=[2]", batch.committed, batch.marked)
		}
	})

	t.Run("begin batch failure", func(t *testing.T) {
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return nil, errors.New("db down") },
			&outboxPublisherMock{},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if !res.HasFailure() || res.Succeeded() || res.Empty() || res.Err == nil {
			t.Fatalf("result = %+v, want Err != nil and HasFailure=true", res)
		}
	})

	t.Run("list pending failure", func(t *testing.T) {
		batch := &outboxBatchMock{listErr: errors.New("query failed")}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			&outboxPublisherMock{},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if !res.HasFailure() || res.Err == nil || !batch.rolledBack || batch.committed {
			t.Fatalf("result = %+v, rolledBack=%t committed=%t", res, batch.rolledBack, batch.committed)
		}
	})

	t.Run("mark published failure rolls back", func(t *testing.T) {
		batch := &outboxBatchMock{records: []OutboxRecord{rec1}, markErr: errors.New("mark failed")}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			&outboxPublisherMock{},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if !res.HasFailure() || res.Err == nil || !batch.rolledBack || batch.committed {
			t.Fatalf("result = %+v, rolledBack=%t committed=%t", res, batch.rolledBack, batch.committed)
		}
	})

	t.Run("commit failure", func(t *testing.T) {
		batch := &outboxBatchMock{records: []OutboxRecord{rec1}, commitErr: errors.New("commit failed")}
		drainer := NewOutboxDrainer(
			func(context.Context) (OutboxBatch, error) { return batch, nil },
			&outboxPublisherMock{},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
		)

		res := drainer.DrainBatch(t.Context(), 50)
		if !res.HasFailure() || res.Err == nil || !batch.rolledBack {
			t.Fatalf("result = %+v, rolledBack=%t", res, batch.rolledBack)
		}
	})
}
