package account

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/user-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/pkg/sharedhttp"
	"github.com/thalesraymond/galaxify-monorepo/pkg/telemetry"
)

const (
	userCreatedEventType = "user.created"
	userDeletedEventType = "user.deleted"
)

func insertOutboxEvent(ctx context.Context, store Store, eventType string, payload any) error {
	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s payload: %w", eventType, err)
	}

	requestID := sharedhttp.RequestIDFromContext(ctx)
	traceparent, tracestate := telemetry.InjectTraceContext(ctx)
	if err := store.InsertOutbox(ctx, database.InsertOutboxParams{
		EventID:     pgtype.UUID{Bytes: uuid.New(), Valid: true},
		EventType:   eventType,
		Payload:     data,
		RequestID:   pgtype.Text{String: requestID, Valid: requestID != ""},
		Traceparent: pgtype.Text{String: traceparent, Valid: traceparent != ""},
		Tracestate:  pgtype.Text{String: tracestate, Valid: tracestate != ""},
	}); err != nil {
		return fmt.Errorf("insert %s outbox row: %w", eventType, err)
	}
	return nil
}
