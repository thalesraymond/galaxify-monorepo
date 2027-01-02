package database

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
)

type recordedDatabaseCall struct {
	statement string
	arguments []any
}

type recordingDBTX struct {
	calls []recordedDatabaseCall
	row   pgx.Row
	rows  pgx.Rows
}

// emptyRows embeds the pgx.Rows interface so a :many query can run to
// completion with no results without a live database.
type emptyRows struct {
	pgx.Rows
}

func (emptyRows) Close()            {}
func (emptyRows) Err() error        { return nil }
func (emptyRows) Next() bool        { return false }
func (emptyRows) Scan(...any) error { return nil }

func (db *recordingDBTX) Exec(_ context.Context, statement string, arguments ...any) (pgconn.CommandTag, error) {
	db.calls = append(db.calls, recordedDatabaseCall{statement: statement, arguments: arguments})
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (db *recordingDBTX) Query(_ context.Context, statement string, arguments ...any) (pgx.Rows, error) {
	db.calls = append(db.calls, recordedDatabaseCall{statement: statement, arguments: arguments})
	return db.rows, nil
}

func (db *recordingDBTX) QueryRow(_ context.Context, statement string, arguments ...any) pgx.Row {
	db.calls = append(db.calls, recordedDatabaseCall{statement: statement, arguments: arguments})
	return db.row
}

type dailyRow struct {
	daily Daily
}

func (r dailyRow) Scan(destinations ...any) error {
	values := []any{
		r.daily.ID,
		r.daily.UserID,
		r.daily.Title,
		r.daily.Description,
		r.daily.Difficulty,
		r.daily.DueDate,
		r.daily.Status,
		r.daily.CreatedAt,
		r.daily.UpdatedAt,
		r.daily.TimeZone,
	}
	for i, destination := range destinations {
		reflect.ValueOf(destination).Elem().Set(reflect.ValueOf(values[i]))
	}
	return nil
}

// TestCompletedDailyMutationQueryContract is the query-seam regression test
// that distinguishes the former conflict path. Before completed recurrent
// Dailies became mutable, UpdateDaily and DeleteDaily carried
// `AND status = 'PENDING'`, so a COMPLETED row matched zero rows and the
// domain surfaced ErrDailyNotPending (mapped to the now-retired 409
// DAILY_NOT_EDITABLE). These generated statements must stay status-agnostic,
// which is what makes a COMPLETED Daily editable and deletable while the
// separate daily_history table remains untouched.
func TestCompletedDailyMutationQueryContract(t *testing.T) {
	userID := uuid.New()
	dailyID := uuid.New()
	now := time.Date(2026, 9, 14, 12, 0, 0, 0, time.UTC)
	completed := Daily{
		ID:          pgtype.UUID{Bytes: dailyID, Valid: true},
		UserID:      pgtype.UUID{Bytes: userID, Valid: true},
		Title:       "Calibrate sensors",
		Description: "before launch",
		Difficulty:  "MEDIUM",
		DueDate:     pgtype.Timestamptz{Time: now, Valid: true},
		Status:      "COMPLETED",
		CreatedAt:   pgtype.Timestamptz{Time: now, Valid: true},
		UpdatedAt:   pgtype.Timestamptz{Time: now, Valid: true},
		TimeZone:    "America/New_York",
	}
	db := &recordingDBTX{row: dailyRow{daily: completed}}
	queries := New(db)

	updated, err := queries.UpdateDaily(context.Background(), UpdateDailyParams{
		ID:     completed.ID,
		UserID: completed.UserID,
		Title:  pgtype.Text{String: "Recalibrate sensors", Valid: true},
	})
	if err != nil {
		t.Fatalf("UpdateDaily() error = %v", err)
	}
	if updated.Status != "COMPLETED" {
		t.Errorf("updated status = %q, want COMPLETED", updated.Status)
	}
	if updated.TimeZone != "America/New_York" {
		t.Errorf("updated time zone = %q, want America/New_York", updated.TimeZone)
	}

	if _, err := queries.DeleteDaily(context.Background(), DeleteDailyParams{
		ID:     completed.ID,
		UserID: completed.UserID,
	}); err != nil {
		t.Fatalf("DeleteDaily() error = %v", err)
	}

	if len(db.calls) != 2 {
		t.Fatalf("database calls = %d, want 2", len(db.calls))
	}
	for _, call := range db.calls {
		assertCompletedDailyMutationStatement(t, call.statement)
		if strings.Contains(call.statement, "daily_history") {
			t.Errorf("statement unexpectedly touches daily_history: %s", call.statement)
		}
	}
}

func assertCompletedDailyMutationStatement(t *testing.T, statement string) {
	t.Helper()
	whereStart := strings.Index(statement, "WHERE")
	if whereStart == -1 {
		t.Fatalf("statement has no WHERE clause: %q", statement)
	}
	whereClause := strings.SplitN(statement[whereStart:], "RETURNING", 2)[0]
	if !strings.Contains(whereClause, "id = $1 AND user_id = $2") {
		t.Errorf("statement ownership predicate = %q, want id and user_id", whereClause)
	}
	if strings.Contains(whereClause, "status") {
		t.Errorf("statement must not restrict completed dailies by status (former pending-only conflict path): %q", whereClause)
	}
}

// TestDailyHistoryPaginationQueryContract is the query-seam regression test for
// stable descending continuation. It pins the generated statement to a keyset
// predicate over the unique (due_date, archived_at, id) tuple, the matching
// ORDER BY, an ownership filter, and a bounded LIMIT — the properties that make
// traversal duplicate-free and immune to inserts between pages.
func TestDailyHistoryPaginationQueryContract(t *testing.T) {
	userID := uuid.New()
	dailyID := uuid.New()
	cursorID := uuid.New()
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	dueDate := time.Date(2026, 9, 15, 10, 0, 0, 0, time.UTC)
	archivedAt := time.Date(2026, 9, 15, 11, 0, 0, 0, time.UTC)

	db := &recordingDBTX{rows: emptyRows{}}
	queries := New(db)

	if _, err := queries.ListDailyHistory(context.Background(), ListDailyHistoryParams{
		UserID:           pgtype.UUID{Bytes: userID, Valid: true},
		Status:           pgtype.Text{String: "SKIPPED", Valid: true},
		From:             pgtype.Timestamptz{Time: from, Valid: true},
		To:               pgtype.Timestamptz{Time: to, Valid: true},
		DailyID:          pgtype.UUID{Bytes: dailyID, Valid: true},
		CursorDueDate:    pgtype.Timestamptz{Time: dueDate, Valid: true},
		CursorArchivedAt: pgtype.Timestamptz{Time: archivedAt, Valid: true},
		CursorID:         pgtype.UUID{Bytes: cursorID, Valid: true},
		PageSize:         21,
	}); err != nil {
		t.Fatalf("ListDailyHistory() error = %v", err)
	}

	if len(db.calls) != 1 {
		t.Fatalf("database calls = %d, want 1", len(db.calls))
	}
	call := db.calls[0]
	assertDailyHistoryPaginationStatement(t, call.statement)

	if len(call.arguments) != 9 {
		t.Fatalf("arguments = %d, want 9", len(call.arguments))
	}
	if got, ok := call.arguments[0].(pgtype.UUID); !ok || got.Bytes != userID {
		t.Errorf("argument 1 = %#v, want user id %v", call.arguments[0], userID)
	}
	if got, ok := call.arguments[1].(pgtype.Text); !ok || !got.Valid || got.String != "SKIPPED" {
		t.Errorf("argument 2 = %#v, want status SKIPPED", call.arguments[1])
	}
	if got, ok := call.arguments[2].(pgtype.Timestamptz); !ok || !got.Time.Equal(from) {
		t.Errorf("argument 3 = %#v, want from %v", call.arguments[2], from)
	}
	if got, ok := call.arguments[3].(pgtype.Timestamptz); !ok || !got.Time.Equal(to) {
		t.Errorf("argument 4 = %#v, want to %v", call.arguments[3], to)
	}
	if got, ok := call.arguments[4].(pgtype.UUID); !ok || got.Bytes != dailyID {
		t.Errorf("argument 5 = %#v, want daily id %v", call.arguments[4], dailyID)
	}
	if got, ok := call.arguments[5].(pgtype.Timestamptz); !ok || !got.Time.Equal(dueDate) {
		t.Errorf("argument 6 = %#v, want cursor due date %v", call.arguments[5], dueDate)
	}
	if got, ok := call.arguments[6].(pgtype.Timestamptz); !ok || !got.Time.Equal(archivedAt) {
		t.Errorf("argument 7 = %#v, want cursor archived at %v", call.arguments[6], archivedAt)
	}
	if got, ok := call.arguments[7].(pgtype.UUID); !ok || got.Bytes != cursorID {
		t.Errorf("argument 8 = %#v, want cursor id %v", call.arguments[7], cursorID)
	}
	if got, ok := call.arguments[8].(int32); !ok || got != 21 {
		t.Errorf("argument 9 = %#v, want page size 21", call.arguments[8])
	}
}

func assertDailyHistoryPaginationStatement(t *testing.T, statement string) {
	t.Helper()
	if !strings.Contains(statement, "user_id = $1") {
		t.Errorf("statement is missing the ownership predicate: %q", statement)
	}
	if !strings.Contains(statement, "$2::text IS NULL OR status = $2") {
		t.Errorf("statement is missing the optional status filter predicate: %q", statement)
	}
	if !strings.Contains(statement, "$3::timestamptz IS NULL OR due_date >= $3") {
		t.Errorf("statement is missing the optional from predicate: %q", statement)
	}
	if !strings.Contains(statement, "$4::timestamptz IS NULL OR due_date < $4") {
		t.Errorf("statement is missing the optional to predicate: %q", statement)
	}
	if !strings.Contains(statement, "$5::uuid IS NULL OR daily_id = $5") {
		t.Errorf("statement is missing the optional daily_id predicate: %q", statement)
	}
	if !strings.Contains(statement, "(due_date, archived_at, id) <") {
		t.Errorf("statement is missing the keyset tuple predicate: %q", statement)
	}
	if !strings.Contains(statement, "ORDER BY due_date DESC, archived_at DESC, id DESC") {
		t.Errorf("statement is missing the deterministic descending order including the id tie-breaker: %q", statement)
	}
	if !strings.Contains(statement, "LIMIT $9::int") {
		t.Errorf("statement is missing the bounded page limit: %q", statement)
	}
}

// TestDailyStreaksQueryContract pins the ListDailyStreaks SQL query seam to
// ownership filtering, gap-and-islands computation over (due_date ASC,
// archived_at ASC, id ASC), deterministic ordering, keyset pagination, and
// bounded LIMIT without mutating daily_history.
func TestDailyStreaksQueryContract(t *testing.T) {
	userID := uuid.New()
	cursorID := uuid.New()

	db := &recordingDBTX{rows: emptyRows{}}
	queries := New(db)

	if _, err := queries.ListDailyStreaks(context.Background(), ListDailyStreaksParams{
		UserID:              pgtype.UUID{Bytes: userID, Valid: true},
		CursorDailyID:       pgtype.UUID{Bytes: cursorID, Valid: true},
		CursorIsDeleted:     pgtype.Bool{Bool: false, Valid: true},
		CursorCurrentStreak: pgtype.Int8{Int64: 5, Valid: true},
		CursorBestStreak:    pgtype.Int8{Int64: 7, Valid: true},
		PageSize:            21,
		IncludeDeleted:      true,
	}); err != nil {
		t.Fatalf("ListDailyStreaks() error = %v", err)
	}

	if len(db.calls) != 1 {
		t.Fatalf("database calls = %d, want 1", len(db.calls))
	}
	call := db.calls[0]
	for _, want := range []string{
		"WHERE h.user_id = $1",
		"AND h.status IN ('COMPLETED', 'MISSED', 'SKIPPED')",
		"ORDER BY h.due_date ASC, h.archived_at ASC, h.id ASC",
		"COUNT(*) FILTER (WHERE status = 'COMPLETED')",
		"ORDER BY is_deleted ASC, current_streak DESC, best_streak DESC, daily_id ASC",
		"LIMIT $6::int",
	} {
		if !strings.Contains(call.statement, want) {
			t.Errorf("ListDailyStreaks SQL missing %q:\n%s", want, call.statement)
		}
	}
	if len(call.arguments) != 7 {
		t.Fatalf("arguments = %d, want 7", len(call.arguments))
	}
}

func TestConsistencyQueriesContract(t *testing.T) {
	userID := uuid.New()
	from := time.Date(2026, 3, 4, 5, 0, 0, 0, time.UTC)
	to := time.Date(2026, 3, 11, 4, 0, 0, 0, time.UTC)
	db := &recordingDBTX{rows: emptyRows{}}
	queries := New(db)

	if _, err := queries.GetDailyConsistencySeries(context.Background(), GetDailyConsistencySeriesParams{
		Tz:     "America/New_York",
		UserID: pgtype.UUID{Bytes: userID, Valid: true},
		FromTs: pgtype.Timestamptz{Time: from, Valid: true},
		ToTs:   pgtype.Timestamptz{Time: to, Valid: true},
	}); err != nil {
		t.Fatalf("GetDailyConsistencySeries() error = %v", err)
	}
	if _, err := queries.GetPerDailyConsistency(context.Background(), GetPerDailyConsistencyParams{
		UserID:   pgtype.UUID{Bytes: userID, Valid: true},
		MaxItems: 51,
		FromTs:   pgtype.Timestamptz{Time: from, Valid: true},
		ToTs:     pgtype.Timestamptz{Time: to, Valid: true},
	}); err != nil {
		t.Fatalf("GetPerDailyConsistency() error = %v", err)
	}

	if len(db.calls) != 2 {
		t.Fatalf("database calls = %d, want 2", len(db.calls))
	}
	seriesStmt := db.calls[0].statement
	if !strings.Contains(seriesStmt, "AT TIME ZONE $1::text") || !strings.Contains(seriesStmt, "user_id = $2") {
		t.Errorf("series statement missing timezone bucketing or ownership predicate: %q", seriesStmt)
	}
	perDailyStmt := db.calls[1].statement
	if !strings.Contains(perDailyStmt, "LEFT JOIN dailies") || !strings.Contains(perDailyStmt, "NULLS LAST") || !strings.Contains(perDailyStmt, "LIMIT $2::int") {
		t.Errorf("per-daily statement missing join, NULLS LAST sort, or bounded limit: %q", perDailyStmt)
	}
}
