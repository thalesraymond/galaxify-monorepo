package daily

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
)

func TestDailyStatusValidators(t *testing.T) {
	if !IsValidStatus(StatusSkipped) {
		t.Error("IsValidStatus(SKIPPED) = false, want true")
	}
	if IsValidActiveStatus(StatusSkipped) {
		t.Error("IsValidActiveStatus(SKIPPED) = true, want false")
	}
	for _, s := range []Status{StatusPending, StatusCompleted, StatusMissed} {
		if !IsValidActiveStatus(s) {
			t.Errorf("IsValidActiveStatus(%s) = false, want true", s)
		}
	}
	if IsValidHistoryStatus(StatusPending) {
		t.Error("IsValidHistoryStatus(PENDING) = true, want false")
	}
	for _, s := range []Status{StatusCompleted, StatusMissed, StatusSkipped} {
		if !IsValidHistoryStatus(s) {
			t.Errorf("IsValidHistoryStatus(%s) = false, want true", s)
		}
	}
}

func TestDailyManager_GetSafeOrbit(t *testing.T) {
	userID := uuid.New()
	intervalID := uuid.New()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	endsAt := now.Add(24 * time.Hour)

	t.Run("inactive returns false and nil without provisioning check", func(t *testing.T) {
		store := &mockStore{
			getActiveSafeOrbit: func(_ context.Context, arg database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				if arg.UserID.Bytes != userID {
					t.Errorf("user_id = %v, want %v", arg.UserID.Bytes, userID)
				}
				if !arg.At.Time.Equal(now) {
					t.Errorf("at = %v, want %v", arg.At.Time, now)
				}
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		got, err := mgr.GetSafeOrbit(context.Background(), userID)
		if err != nil {
			t.Fatalf("GetSafeOrbit() error = %v", err)
		}
		if got.Active || got.Interval != nil {
			t.Fatalf("got = %+v, want inactive with nil interval", got)
		}
	})

	t.Run("active returns interval", func(t *testing.T) {
		store := &mockStore{
			getActiveSafeOrbit: func(_ context.Context, _ database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{
					ID:        pgtype.UUID{Bytes: intervalID, Valid: true},
					UserID:    pgtype.UUID{Bytes: userID, Valid: true},
					StartsAt:  pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true},
					EndsAt:    pgtype.Timestamptz{Time: endsAt, Valid: true},
					CreatedAt: pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true},
					UpdatedAt: pgtype.Timestamptz{Time: now.Add(-time.Hour), Valid: true},
				}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		got, err := mgr.GetSafeOrbit(context.Background(), userID)
		if err != nil {
			t.Fatalf("GetSafeOrbit() error = %v", err)
		}
		if !got.Active || got.Interval == nil {
			t.Fatalf("got = %+v, want active interval", got)
		}
		if got.Interval.ID != intervalID || got.Interval.EndsAt == nil || !got.Interval.EndsAt.Equal(endsAt) {
			t.Fatalf("unexpected interval: %+v", got.Interval)
		}
	})
}

func TestDailyManager_ActivateSafeOrbit(t *testing.T) {
	userID := uuid.New()
	intervalID := uuid.New()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("unprovisioned player returns ErrPlayerNotReady", func(t *testing.T) {
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(context.Context, pgtype.UUID) (pgtype.UUID, error) {
				return pgtype.UUID{}, pgx.ErrNoRows
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID})
		if !errors.Is(err, ErrPlayerNotReady) {
			t.Fatalf("error = %v, want ErrPlayerNotReady", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("rejects ends_at sooner than 1 hour", func(t *testing.T) {
		endsAt := now.Add(59*time.Minute + 59*time.Second)
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID, EndsAt: &endsAt})
		if !errors.Is(err, ErrSafeOrbitMinDuration) {
			t.Fatalf("error = %v, want ErrSafeOrbitMinDuration", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("rejects when already active", func(t *testing.T) {
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{ID: pgtype.UUID{Bytes: intervalID, Valid: true}}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID})
		if !errors.Is(err, ErrSafeOrbitAlreadyActive) {
			t.Fatalf("error = %v, want ErrSafeOrbitAlreadyActive", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("maps active unique constraint violation to ErrSafeOrbitAlreadyActive", func(t *testing.T) {
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
			createSafeOrbit: func(context.Context, database.CreateSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, &pgconn.PgError{Code: "23505", ConstraintName: "safe_orbit_intervals_active_user_idx"}
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID})
		if !errors.Is(err, ErrSafeOrbitAlreadyActive) {
			t.Fatalf("error = %v, want ErrSafeOrbitAlreadyActive", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("does not mask unrelated 23505 constraint violations", func(t *testing.T) {
		tx := &fakeTx{}
		unrelated := &pgconn.PgError{Code: "23505", ConstraintName: "safe_orbit_intervals_pkey"}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
			createSafeOrbit: func(context.Context, database.CreateSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, unrelated
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID})
		if errors.Is(err, ErrSafeOrbitAlreadyActive) || !errors.Is(err, unrelated) {
			t.Fatalf("error = %v, want wrapped unrelated PgError", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("returns commit error on activate", func(t *testing.T) {
		commitErr := errors.New("commit failed")
		tx := &fakeTxWithCommitError{err: commitErr}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
			createSafeOrbit: func(_ context.Context, arg database.CreateSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{ID: pgtype.UUID{Bytes: intervalID, Valid: true}, UserID: arg.UserID, StartsAt: arg.StartsAt}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID})
		if !errors.Is(err, commitErr) {
			t.Fatalf("error = %v, want errors.Is commitErr", err)
		}
	})

	t.Run("returns non-ErrNoRows errors from lock and lookup", func(t *testing.T) {
		lockErr := errors.New("lock boom")
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(context.Context, pgtype.UUID) (pgtype.UUID, error) { return pgtype.UUID{}, lockErr },
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))
		if _, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID}); !errors.Is(err, lockErr) {
			t.Fatalf("lock error = %v, want lockErr", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}

		lookupErr := errors.New("lookup boom")
		store.lockUserCache = func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil }
		store.getActiveSafeOrbit = func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
			return database.SafeOrbitInterval{}, lookupErr
		}
		if _, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID}); !errors.Is(err, lookupErr) {
			t.Fatalf("lookup error = %v, want lookupErr", err)
		}
	})

	t.Run("allows exact 1 hour duration", func(t *testing.T) {
		endsAt := now.Add(time.Hour)
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
			createSafeOrbit: func(_ context.Context, arg database.CreateSafeOrbitParams) (database.SafeOrbitInterval, error) {
				if !arg.StartsAt.Time.Equal(now) {
					t.Errorf("starts_at = %v, want %v", arg.StartsAt.Time, now)
				}
				if !arg.EndsAt.Valid || !arg.EndsAt.Time.Equal(endsAt) {
					t.Errorf("ends_at = %+v, want %v", arg.EndsAt, endsAt)
				}
				return database.SafeOrbitInterval{
					ID:        pgtype.UUID{Bytes: intervalID, Valid: true},
					UserID:    arg.UserID,
					StartsAt:  arg.StartsAt,
					EndsAt:    arg.EndsAt,
					CreatedAt: arg.StartsAt,
					UpdatedAt: arg.StartsAt,
				}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		state, err := mgr.ActivateSafeOrbit(context.Background(), ActivateSafeOrbitInput{UserID: userID, EndsAt: &endsAt})
		if err != nil {
			t.Fatalf("ActivateSafeOrbit() error = %v", err)
		}
		if !tx.committed {
			t.Error("expected tx to commit")
		}
		if !state.Active || state.Interval == nil || !state.Interval.StartsAt.Equal(now) {
			t.Fatalf("unexpected state: %+v", state)
		}
	})
}

func TestDailyManager_ExitSafeOrbit(t *testing.T) {
	userID := uuid.New()
	intervalID := uuid.New()
	startsAt := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)

	t.Run("not active returns ErrSafeOrbitNotActive", func(t *testing.T) {
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{}, pgx.ErrNoRows
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return startsAt.Add(2 * time.Hour) }))

		_, err := mgr.ExitSafeOrbit(context.Background(), userID)
		if !errors.Is(err, ErrSafeOrbitNotActive) {
			t.Fatalf("error = %v, want ErrSafeOrbitNotActive", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("before 1 hour returns ErrSafeOrbitMinDuration", func(t *testing.T) {
		now := startsAt.Add(59 * time.Minute)
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{
					ID:       pgtype.UUID{Bytes: intervalID, Valid: true},
					UserID:   pgtype.UUID{Bytes: userID, Valid: true},
					StartsAt: pgtype.Timestamptz{Time: startsAt, Valid: true},
				}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		_, err := mgr.ExitSafeOrbit(context.Background(), userID)
		if !errors.Is(err, ErrSafeOrbitMinDuration) {
			t.Fatalf("error = %v, want ErrSafeOrbitMinDuration", err)
		}
		if tx.committed {
			t.Error("expected tx not to commit")
		}
	})

	t.Run("returns commit error on exit", func(t *testing.T) {
		now := startsAt.Add(time.Hour)
		commitErr := errors.New("exit commit failed")
		tx := &fakeTxWithCommitError{err: commitErr}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{
					ID:       pgtype.UUID{Bytes: intervalID, Valid: true},
					UserID:   pgtype.UUID{Bytes: userID, Valid: true},
					StartsAt: pgtype.Timestamptz{Time: startsAt, Valid: true},
				}, nil
			},
			exitSafeOrbit: func(_ context.Context, arg database.ExitSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{ID: arg.ID, UserID: arg.UserID, StartsAt: pgtype.Timestamptz{Time: startsAt, Valid: true}, EndsAt: arg.EndsAt}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		if _, err := mgr.ExitSafeOrbit(context.Background(), userID); !errors.Is(err, commitErr) {
			t.Fatalf("error = %v, want errors.Is commitErr", err)
		}
	})

	t.Run("at exact 1 hour exits cleanly", func(t *testing.T) {
		now := startsAt.Add(time.Hour)
		tx := &fakeTx{}
		store := &mockStore{
			lockUserCache: func(_ context.Context, id pgtype.UUID) (pgtype.UUID, error) { return id, nil },
			getActiveSafeOrbit: func(context.Context, database.GetActiveSafeOrbitParams) (database.SafeOrbitInterval, error) {
				return database.SafeOrbitInterval{
					ID:       pgtype.UUID{Bytes: intervalID, Valid: true},
					UserID:   pgtype.UUID{Bytes: userID, Valid: true},
					StartsAt: pgtype.Timestamptz{Time: startsAt, Valid: true},
				}, nil
			},
			exitSafeOrbit: func(_ context.Context, arg database.ExitSafeOrbitParams) (database.SafeOrbitInterval, error) {
				if !arg.EndsAt.Time.Equal(now) {
					t.Errorf("ends_at = %v, want %v", arg.EndsAt.Time, now)
				}
				return database.SafeOrbitInterval{
					ID:       arg.ID,
					UserID:   arg.UserID,
					StartsAt: pgtype.Timestamptz{Time: startsAt, Valid: true},
					EndsAt:   arg.EndsAt,
				}, nil
			},
		}
		mgr := NewDailyManager(&fakeTxStarter{tx: tx}, func(pgx.Tx) Store { return store }, store, WithDailyManagerClock(func() time.Time { return now }))

		state, err := mgr.ExitSafeOrbit(context.Background(), userID)
		if err != nil {
			t.Fatalf("ExitSafeOrbit() error = %v", err)
		}
		if !tx.committed {
			t.Error("expected tx to commit")
		}
		if state.Active {
			t.Error("expected active = false after exit")
		}
		if state.Interval == nil || state.Interval.EndsAt == nil || !state.Interval.EndsAt.Equal(now) {
			t.Fatalf("unexpected exited interval: %+v", state.Interval)
		}
	})
}

func TestDailyManager_ListHistoryStatusFilter(t *testing.T) {
	userID := uuid.New()
	status := StatusSkipped
	store := &mockStore{
		userCacheExists: func(context.Context, pgtype.UUID) (bool, error) { return true, nil },
		listDailyHistory: func(_ context.Context, arg database.ListDailyHistoryParams) ([]database.DailyHistory, error) {
			if !arg.Status.Valid || arg.Status.String != "SKIPPED" {
				t.Errorf("status param = %+v, want SKIPPED", arg.Status)
			}
			return []database.DailyHistory{{
				ID:         pgtype.UUID{Bytes: uuid.New(), Valid: true},
				DailyID:    pgtype.UUID{Bytes: uuid.New(), Valid: true},
				UserID:     pgtype.UUID{Bytes: userID, Valid: true},
				Title:      "Paused task",
				Difficulty: "EASY",
				Status:     "SKIPPED",
				TimeZone:   "UTC",
			}}, nil
		},
	}
	mgr := NewDailyManager(&fakeTxStarter{}, func(pgx.Tx) Store { return store }, store)

	page, err := mgr.ListHistory(context.Background(), userID, HistoryQuery{Status: &status})
	if err != nil {
		t.Fatalf("ListHistory() error = %v", err)
	}
	if len(page.Items) != 1 || page.Items[0].Status != StatusSkipped {
		t.Fatalf("items = %+v, want 1 SKIPPED item", page.Items)
	}
	if page.Items[0].CompletedAt != nil || page.Items[0].MissedAt != nil {
		t.Errorf("expected nil completed_at and missed_at for SKIPPED, got %+v", page.Items[0])
	}

	invalid := StatusPending
	if _, err := mgr.ListHistory(context.Background(), userID, HistoryQuery{Status: &invalid}); !errors.Is(err, ErrInvalidHistoryStatus) {
		t.Fatalf("invalid history status error = %v, want ErrInvalidHistoryStatus", err)
	}
}
