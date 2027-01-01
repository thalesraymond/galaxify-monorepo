//go:build integration

package expedition_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/expedition"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

const schemaDir = "../../sql/schema"

func extractGooseSection(t *testing.T, path, marker string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	content := string(raw)
	idx := strings.Index(content, marker)
	if idx < 0 {
		t.Fatalf("%s missing marker %q", path, marker)
	}
	body := content[idx+len(marker):]
	if marker == "-- +goose Up" {
		if downIdx := strings.Index(body, "-- +goose Down"); downIdx >= 0 {
			body = body[:downIdx]
		}
	}
	return strings.TrimSpace(body)
}

func TestMigration009PreservesExistingRowsAndEnforcesConstraints(t *testing.T) {
	// Copy migrations 001..008 to a temp directory so we can seed pre-009 rows first.
	tmpSchemaDir := t.TempDir()
	entries, err := os.ReadDir(schemaDir)
	if err != nil {
		t.Fatalf("read schema dir: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") || strings.HasPrefix(entry.Name(), "009_") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(schemaDir, entry.Name()))
		if err != nil {
			t.Fatalf("read %s: %v", entry.Name(), err)
		}
		if err := os.WriteFile(filepath.Join(tmpSchemaDir, entry.Name()), raw, 0o644); err != nil {
			t.Fatalf("write %s: %v", entry.Name(), err)
		}
	}

	pool := pgtest.New(t, tmpSchemaDir)
	ctx := t.Context()

	userInFlight := uuid.New()
	expInFlight := uuid.New()
	userResolved := uuid.New()
	expResolved := uuid.New()
	expFailed := uuid.New()
	resolveAt := time.Date(2026, 9, 20, 12, 0, 0, 0, time.UTC)

	seed := func(id, userID uuid.UUID, status string, resolvedAt *time.Time) {
		t.Helper()
		if _, err := pool.Exec(ctx,
			`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status, resolved_at)
			 VALUES ($1, $2, 10, 0.5, $3, $4, $5)`,
			id, userID, resolveAt, status, resolvedAt); err != nil {
			t.Fatalf("seed %s: %v", status, err)
		}
	}
	seed(expInFlight, userInFlight, expedition.StatusInFlight, nil)
	seed(expResolved, userResolved, expedition.StatusResolved, &resolveAt)
	seed(expFailed, userResolved, expedition.StatusFailed, &resolveAt)

	upSQL := extractGooseSection(t, filepath.Join(schemaDir, "009_expedition_funding_lifecycle.sql"), "-- +goose Up")
	if _, err := pool.Exec(ctx, upSQL); err != nil {
		t.Fatalf("apply 009 up: %v", err)
	}

	// Verify existing rows were preserved untouched.
	for _, tc := range []struct {
		id     uuid.UUID
		status string
	}{
		{expInFlight, expedition.StatusInFlight},
		{expResolved, expedition.StatusResolved},
		{expFailed, expedition.StatusFailed},
	} {
		var gotStatus string
		var gotResolveAt *time.Time
		if err := pool.QueryRow(ctx, `SELECT status, resolve_at FROM expeditions WHERE id = $1`, tc.id).
			Scan(&gotStatus, &gotResolveAt); err != nil {
			t.Fatalf("read preserved row %s: %v", tc.status, err)
		}
		if gotStatus != tc.status || gotResolveAt == nil || !gotResolveAt.Equal(resolveAt) {
			t.Fatalf("row %s = (%s, %v), want (%s, %s)", tc.id, gotStatus, gotResolveAt, tc.status, resolveAt)
		}
	}

	// Active-slot index must block adding a FUNDING_PENDING row for a user with an IN_FLIGHT row.
	_, err = pool.Exec(ctx,
		`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status)
		 VALUES ($1, $2, 10, 0.5, NULL, 'FUNDING_PENDING')`,
		uuid.New(), userInFlight)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.ConstraintName != "expeditions_current_idx" {
		t.Fatalf("FUNDING_PENDING alongside IN_FLIGHT err = %v, want expeditions_current_idx violation", err)
	}

	// Status/nullability CHECK constraint must reject invalid combinations.
	invalidRows := []struct {
		name      string
		status    string
		resolveAt any
	}{
		{"funding pending with resolve_at", "FUNDING_PENDING", resolveAt},
		{"funding rejected with resolve_at", "FUNDING_REJECTED", resolveAt},
		{"in flight with null resolve_at", "IN_FLIGHT", nil},
		{"resolved with null resolve_at", "RESOLVED", nil},
		{"failed with null resolve_at", "FAILED", nil},
	}
	for _, tc := range invalidRows {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(ctx,
				`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status)
				 VALUES ($1, $2, 10, 0.5, $3, $4)`,
				uuid.New(), uuid.New(), tc.resolveAt, tc.status)
			var checkErr *pgconn.PgError
			if !errors.As(err, &checkErr) || checkErr.Code != "23514" {
				t.Fatalf("%s err = %v, want SQLSTATE 23514 check violation", tc.name, err)
			}
		})
	}

	// Down migration should succeed when only Phase 1 statuses exist.
	downSQL := extractGooseSection(t, filepath.Join(schemaDir, "009_expedition_funding_lifecycle.sql"), "-- +goose Down")
	if _, err := pool.Exec(ctx, downSQL); err != nil {
		t.Fatalf("apply 009 down: %v", err)
	}
	if _, err := pool.Exec(ctx, upSQL); err != nil {
		t.Fatalf("re-apply 009 up: %v", err)
	}
}

func TestLaunchAndCooldownQueriesIntegration(t *testing.T) {
	pool := pgtest.New(t, schemaDir)
	ctx := t.Context()
	queries := database.New(pool)
	launchStoreFactory := func(tx pgx.Tx) expedition.LaunchStore { return database.New(tx) }

	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	mgr := expedition.NewManager(queries, pool, launchStoreFactory, expedition.WithClock(func() time.Time { return now }))

	userID := uuid.New()
	pgUserID := pgtype.UUID{Bytes: userID, Valid: true}

	if _, err := queries.UpsertShipCache(ctx, database.UpsertShipCacheParams{
		UserID: pgUserID, HullHealth: 80, MaterialsBalance: 50, Revision: 1,
	}); err != nil {
		t.Fatalf("seed ship cache: %v", err)
	}

	// Seed an older RESOLVED flight (past cooldown) and a newer FUNDING_REJECTED row.
	oldResolveAt := now.Add(-10 * 24 * time.Hour)
	if _, err := pool.Exec(ctx,
		`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status, created_at, resolved_at)
		 VALUES ($1, $2, 10, 0.4, $3, 'RESOLVED', $4, $3)`,
		uuid.New(), userID, oldResolveAt, now.Add(-17*24*time.Hour)); err != nil {
		t.Fatalf("seed old resolved expedition: %v", err)
	}
	rejectedID := uuid.New()
	if _, err := pool.Exec(ctx,
		`INSERT INTO expeditions (id, user_id, materials_invested, success_chance, resolve_at, status, created_at)
		 VALUES ($1, $2, 15, 0.5, NULL, 'FUNDING_REJECTED', $3)`,
		rejectedID, userID, now.Add(-time.Hour)); err != nil {
		t.Fatalf("seed rejected expedition: %v", err)
	}

	// GetCurrentByUser must ignore FUNDING_REJECTED.
	if _, err := mgr.Current(ctx, userID); !errors.Is(err, expedition.ErrNotFound) {
		t.Fatalf("Current() with only rejected/resolved = %v, want ErrNotFound", err)
	}
	// Get and List must still expose FUNDING_REJECTED with nil ResolveAt.
	gotRejected, err := mgr.Get(ctx, userID, rejectedID)
	if err != nil {
		t.Fatalf("Get(rejected) error = %v", err)
	}
	if gotRejected.Status != expedition.StatusFundingRejected || gotRejected.ResolveAt != nil {
		t.Fatalf("Get(rejected) = %+v, want FUNDING_REJECTED with nil ResolveAt", gotRejected)
	}

	// GetLastResolveAt must ignore FUNDING_REJECTED and return oldResolveAt.
	lastResolveAt, err := queries.GetLastResolveAt(ctx, pgUserID)
	if err != nil {
		t.Fatalf("GetLastResolveAt() error = %v", err)
	}
	if !lastResolveAt.Valid || !lastResolveAt.Time.Equal(oldResolveAt) {
		t.Fatalf("GetLastResolveAt() = %+v, want %s", lastResolveAt, oldResolveAt)
	}

	// Launch must succeed immediately after FUNDING_REJECTED (no cooldown), creating FUNDING_PENDING.
	launched, err := mgr.Launch(ctx, userID, expedition.LaunchInput{MaterialsInvested: 10, RequestID: "req-1"})
	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if launched.Status != expedition.StatusFundingPending || launched.ResolveAt != nil {
		t.Fatalf("launched = %+v, want FUNDING_PENDING with nil ResolveAt", launched)
	}

	// Outbox must contain expedition.funding_requested (v1).
	var eventType string
	var rawPayload []byte
	if err := pool.QueryRow(ctx, `SELECT event_type, payload FROM outbox`).Scan(&eventType, &rawPayload); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	if eventType != events.ExpeditionFundingRequestedEventType {
		t.Fatalf("outbox event_type = %q, want %q", eventType, events.ExpeditionFundingRequestedEventType)
	}
	var evt events.ExpeditionFundingRequested
	if err := json.Unmarshal(rawPayload, &evt); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}
	if evt.Version != events.ExpeditionFundingVersion1 || evt.ExpeditionID != launched.ID.String() || evt.UserID != userID.String() || evt.MaterialsInvested != 10 {
		t.Fatalf("event = %+v", evt)
	}

	// Current must return the FUNDING_PENDING expedition.
	current, err := mgr.Current(ctx, userID)
	if err != nil {
		t.Fatalf("Current() error = %v", err)
	}
	if current.ID != launched.ID || current.Status != expedition.StatusFundingPending || current.ResolveAt != nil {
		t.Fatalf("Current() = %+v, want launched FUNDING_PENDING", current)
	}

	// Second launch must fail with ErrAlreadyActive.
	if _, err := mgr.Launch(ctx, userID, expedition.LaunchInput{MaterialsInvested: 5}); !errors.Is(err, expedition.ErrAlreadyActive) {
		t.Fatalf("second Launch() error = %v, want ErrAlreadyActive", err)
	}

	// Quote must report EXPEDITION_ALREADY_ACTIVE while FUNDING_PENDING.
	quote, err := mgr.Quote(ctx, userID, 5)
	if err != nil {
		t.Fatalf("Quote() error = %v", err)
	}
	if quote.Eligible || quote.Blocker != expedition.BlockerAlreadyActive {
		t.Fatalf("Quote() = %+v, want EXPEDITION_ALREADY_ACTIVE", quote)
	}

	// GetLastResolveAt must still return oldResolveAt (ignoring FUNDING_PENDING too).
	lastResolveAt, err = queries.GetLastResolveAt(ctx, pgUserID)
	if err != nil {
		t.Fatalf("GetLastResolveAt() with FUNDING_PENDING error = %v", err)
	}
	if !lastResolveAt.Valid || !lastResolveAt.Time.Equal(oldResolveAt) {
		t.Fatalf("GetLastResolveAt() = %+v, want %s", lastResolveAt, oldResolveAt)
	}

	// List must return all 3 records (FUNDING_PENDING, FUNDING_REJECTED, RESOLVED).
	records, err := mgr.List(ctx, userID, expedition.ListFilter{Limit: 10})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(records) != 3 {
		t.Fatalf("List() len = %d, want 3", len(records))
	}
}
