package consumer_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
)

type queryErrRow struct {
	err error
}

func (r queryErrRow) Scan(dest ...any) error {
	return r.err
}

type queryErrTx struct {
	pgx.Tx
	queryErr   error
	execErr    error
	committed  bool
	rolledBack bool
	queryCalls int
	execCalls  int
}

func (t *queryErrTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	t.queryCalls++
	return queryErrRow{err: t.queryErr}
}

func (t *queryErrTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.execCalls++
	if t.execErr != nil {
		return pgconn.CommandTag{}, t.execErr
	}
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (t *queryErrTx) Commit(ctx context.Context) error {
	t.committed = true
	return nil
}

func (t *queryErrTx) Rollback(ctx context.Context) error {
	t.rolledBack = true
	return nil
}

func newDailyCompletedEnvelope(eventID string, occurredAt time.Time) events.Envelope {
	return events.Envelope{
		EventId:    eventID,
		EventType:  "daily.completed",
		OccurredAt: occurredAt,
		Version:    1,
	}
}

func TestHandleDailyCompleted_ValidationAndClassification(t *testing.T) {
	now := time.Now().UTC()
	validEventID := uuid.New().String()
	validUserID := uuid.New().String()
	transientErr := errors.New("connection reset")
	constraintErr := &pgconn.PgError{Code: "23505", Message: "duplicate key"}
	dataErr := &pgconn.PgError{Code: "22P02", Message: "invalid input syntax"}

	tests := []struct {
		name          string
		env           events.Envelope
		data          events.DailyCompleted
		queryErr      error
		wantErr       string
		wantRetryable bool
		wantQueryCall bool
	}{
		{
			name: "rejects unsupported version as non-retryable",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 2,
				UserID:  validUserID,
			},
			wantErr:       "unsupported daily.completed version",
			wantRetryable: false,
		},
		{
			name: "rejects invalid event_id UUID as non-retryable",
			env:  newDailyCompletedEnvelope("not-a-uuid", now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			wantErr:       "invalid event_id",
			wantRetryable: false,
		},
		{
			name: "rejects zero occurred_at as non-retryable",
			env:  newDailyCompletedEnvelope(validEventID, time.Time{}),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			wantErr:       "missing occurred_at",
			wantRetryable: false,
		},
		{
			name: "rejects invalid user_id UUID as non-retryable",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  "bad-user-id",
			},
			wantErr:       "invalid user_id",
			wantRetryable: false,
		},
		{
			name: "classifies transient DB error as retryable",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      transientErr,
			wantErr:       "record fleet daily contribution",
			wantRetryable: true,
			wantQueryCall: true,
		},
		{
			name: "classifies 23xxx integrity error as non-retryable",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      constraintErr,
			wantErr:       "record fleet daily contribution",
			wantRetryable: false,
			wantQueryCall: true,
		},
		{
			name: "classifies 22xxx data error as non-retryable",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      dataErr,
			wantErr:       "record fleet daily contribution",
			wantRetryable: false,
			wantQueryCall: true,
		},
		{
			name: "player not in fleet acks cleanly",
			env:  newDailyCompletedEnvelope(validEventID, now),
			data: events.DailyCompleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      pgx.ErrNoRows,
			wantQueryCall: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := &queryErrTx{queryErr: tc.queryErr}
			err := consumer.HandleDailyCompleted(t.Context(), tx, tc.env, tc.data)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("HandleDailyCompleted() error = %v, want containing %q", err, tc.wantErr)
				}
				if got := events.IsRetryable(err); got != tc.wantRetryable {
					t.Fatalf("events.IsRetryable(%v) = %v, want %v", err, got, tc.wantRetryable)
				}
			} else if err != nil {
				t.Fatalf("HandleDailyCompleted() unexpected error: %v", err)
			}
			wantCalls := 0
			if tc.wantQueryCall {
				wantCalls = 1
			}
			if tx.queryCalls != wantCalls {
				t.Fatalf("query calls = %d, want %d", tx.queryCalls, wantCalls)
			}
		})
	}
}

func TestNewDailyCompletedHandler_FastFailAndDuplicate(t *testing.T) {
	t.Run("malformed envelope is non-retryable and skips begin", func(t *testing.T) {
		starter := &seedTxStarter{tx: &queryErrTx{}}
		store := &fakeIdempotencyStore{rowsAffected: 1}
		h := consumer.NewDailyCompletedHandler(starter, func(pgx.Tx) events.IdempotencyStore { return store })

		err := h(t.Context(), "daily.completed", []byte("{bad"))
		if err == nil {
			t.Fatal("expected error, got nil")
		}
		if events.IsRetryable(err) {
			t.Fatalf("expected non-retryable error, got retryable: %v", err)
		}
		if starter.beginCalls != 0 {
			t.Fatalf("begin calls = %d, want 0", starter.beginCalls)
		}
	})

	t.Run("duplicate event skips domain handler and rolls back", func(t *testing.T) {
		tx := &queryErrTx{queryErr: errors.New("must not be called")}
		store := &fakeIdempotencyStore{rowsAffected: 0}
		h := consumer.NewDailyCompletedHandler(
			fakeTxStarter{tx: tx},
			func(pgx.Tx) events.IdempotencyStore { return store },
		)
		payload, _ := json.Marshal(events.DailyCompleted{
			Version: 1,
			UserID:  uuid.New().String(),
		})
		envBytes, _ := json.Marshal(events.Envelope{
			EventId:    uuid.New().String(),
			EventType:  "daily.completed",
			OccurredAt: time.Now().UTC(),
			Version:    1,
			Payload:    payload,
		})

		if err := h(t.Context(), "daily.completed", envBytes); err != nil {
			t.Fatalf("duplicate handler error = %v", err)
		}
		if tx.queryCalls != 0 {
			t.Fatalf("expected 0 domain queries on duplicate, got %d", tx.queryCalls)
		}
		if !tx.rolledBack {
			t.Fatal("expected duplicate tx rollback")
		}
	})
}
