package consumer_test

import (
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

func TestHandleUserDeleted_ValidationAndClassification(t *testing.T) {
	validUserID := uuid.New().String()
	transientErr := errors.New("db unavailable")
	constraintErr := &pgconn.PgError{Code: "23503", Message: "fk violation"}
	dataErr := &pgconn.PgError{Code: "22P02", Message: "invalid syntax"}

	tests := []struct {
		name          string
		data          events.UserDeleted
		queryErr      error
		execErr       error
		wantErr       string
		wantRetryable bool
		wantQueryCall int
		wantExecCall  int
	}{
		{
			name: "rejects unsupported version as non-retryable",
			data: events.UserDeleted{
				Version: 2,
				UserID:  validUserID,
			},
			wantErr:       "unsupported user.deleted version",
			wantRetryable: false,
		},
		{
			name: "rejects invalid user_id UUID as non-retryable",
			data: events.UserDeleted{
				Version: 1,
				UserID:  "not-a-uuid",
			},
			wantErr:       "invalid user_id",
			wantRetryable: false,
		},
		{
			name: "classifies fleet lookup transient DB error as retryable",
			data: events.UserDeleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      transientErr,
			wantErr:       "handle user deleted in fleet",
			wantRetryable: true,
			wantQueryCall: 1,
		},
		{
			name: "classifies fleet 23xxx error as non-retryable",
			data: events.UserDeleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      constraintErr,
			wantErr:       "handle user deleted in fleet",
			wantRetryable: false,
			wantQueryCall: 1,
		},
		{
			name: "classifies fleet 22xxx error as non-retryable",
			data: events.UserDeleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      dataErr,
			wantErr:       "handle user deleted in fleet",
			wantRetryable: false,
			wantQueryCall: 1,
		},
		{
			name: "classifies ship cache delete transient DB error as retryable",
			data: events.UserDeleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      pgx.ErrNoRows,
			execErr:       transientErr,
			wantErr:       "delete ship cache",
			wantRetryable: true,
			wantQueryCall: 1,
			wantExecCall:  1,
		},
		{
			name: "non-fleet user still deletes ship cache",
			data: events.UserDeleted{
				Version: 1,
				UserID:  validUserID,
			},
			queryErr:      pgx.ErrNoRows,
			wantQueryCall: 1,
			wantExecCall:  1,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tx := &queryErrTx{queryErr: tc.queryErr, execErr: tc.execErr}
			err := consumer.HandleUserDeleted(t.Context(), tx, events.Envelope{}, tc.data)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("HandleUserDeleted() error = %v, want containing %q", err, tc.wantErr)
				}
				if got := events.IsRetryable(err); got != tc.wantRetryable {
					t.Fatalf("events.IsRetryable(%v) = %v, want %v", err, got, tc.wantRetryable)
				}
			} else if err != nil {
				t.Fatalf("HandleUserDeleted() unexpected error: %v", err)
			}
			if tx.queryCalls != tc.wantQueryCall {
				t.Fatalf("query calls = %d, want %d", tx.queryCalls, tc.wantQueryCall)
			}
			if tx.execCalls != tc.wantExecCall {
				t.Fatalf("exec calls = %d, want %d", tx.execCalls, tc.wantExecCall)
			}
		})
	}
}

func TestNewUserDeletedHandler_InvalidUserIDRollsBack(t *testing.T) {
	tx := &queryErrTx{}
	store := &fakeIdempotencyStore{rowsAffected: 1}
	h := consumer.NewUserDeletedHandler(
		fakeTxStarter{tx: tx},
		func(pgx.Tx) events.IdempotencyStore { return store },
	)

	payload, _ := json.Marshal(events.UserDeleted{
		Version: 1,
		UserID:  "bad-uuid",
	})
	envBytes, _ := json.Marshal(events.Envelope{
		EventId:    uuid.New().String(),
		EventType:  "user.deleted",
		OccurredAt: time.Now().UTC(),
		Version:    1,
		Payload:    payload,
	})

	err := h(t.Context(), "user.deleted", envBytes)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if events.IsRetryable(err) {
		t.Fatalf("expected non-retryable error, got retryable: %v", err)
	}
	if !tx.rolledBack || tx.committed {
		t.Fatalf("expected rollback without commit: rolledBack=%v committed=%v", tx.rolledBack, tx.committed)
	}
	if tx.queryCalls != 0 || tx.execCalls != 0 {
		t.Fatalf("expected no DB mutations on invalid user_id, got query=%d exec=%d", tx.queryCalls, tx.execCalls)
	}
}
