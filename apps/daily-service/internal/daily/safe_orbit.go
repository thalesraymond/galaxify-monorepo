package daily

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/daily-service/internal/database"
)

// SafeOrbitMinDuration is the minimum duration of a Safe Orbit pause interval.
const SafeOrbitMinDuration = time.Hour

// SafeOrbitInterval represents one persisted account-wide pause interval [StartsAt, EndsAt).
// When EndsAt is nil, the interval stays open until manual exit.
type SafeOrbitInterval struct {
	ID        uuid.UUID
	UserID    uuid.UUID
	StartsAt  time.Time
	EndsAt    *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// SafeOrbitState is the current or transitioned Safe Orbit state for a Player.
type SafeOrbitState struct {
	Active   bool
	Interval *SafeOrbitInterval
}

// ActivateSafeOrbitInput configures activation of a new Safe Orbit interval.
// StartsAt is always assigned by the server to current UTC time.
type ActivateSafeOrbitInput struct {
	UserID uuid.UUID
	EndsAt *time.Time
}

// GetSafeOrbit returns the Player's active Safe Orbit state as of now.
// When the Player has no active interval (or no users_cache row yet), Active is
// false and Interval is nil without returning an error.
func (m *DailyManager) GetSafeOrbit(ctx context.Context, userID uuid.UUID) (SafeOrbitState, error) {
	now := m.utcNow()
	row, err := m.baseStore.GetActiveSafeOrbit(ctx, database.GetActiveSafeOrbitParams{
		UserID: pgtype.UUID{Bytes: userID, Valid: true},
		At:     pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SafeOrbitState{Active: false, Interval: nil}, nil
		}
		return SafeOrbitState{}, fmt.Errorf("get active safe orbit: %w", err)
	}
	interval := toDomainSafeOrbitInterval(row)
	return SafeOrbitState{Active: true, Interval: &interval}, nil
}

// ActivateSafeOrbit starts a new account-wide Safe Orbit interval at current UTC time.
// It locks the Player's users_cache row to serialize concurrent activations and exits.
func (m *DailyManager) ActivateSafeOrbit(ctx context.Context, input ActivateSafeOrbitInput) (SafeOrbitState, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return SafeOrbitState{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	s := m.storeFactory(tx)
	pgUserID := pgtype.UUID{Bytes: input.UserID, Valid: true}

	if _, err := s.LockUserCache(ctx, pgUserID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SafeOrbitState{}, ErrPlayerNotReady
		}
		return SafeOrbitState{}, fmt.Errorf("lock player provisioning row: %w", err)
	}

	now := m.utcNow()
	var pgEndsAt pgtype.Timestamptz
	if input.EndsAt != nil {
		endsAt := input.EndsAt.UTC().Truncate(time.Microsecond)
		if endsAt.Before(now.Add(SafeOrbitMinDuration)) {
			return SafeOrbitState{}, ErrSafeOrbitMinDuration
		}
		pgEndsAt = pgtype.Timestamptz{Time: endsAt, Valid: true}
	}

	_, err = s.GetActiveSafeOrbit(ctx, database.GetActiveSafeOrbitParams{
		UserID: pgUserID,
		At:     pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err == nil {
		return SafeOrbitState{}, ErrSafeOrbitAlreadyActive
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SafeOrbitState{}, fmt.Errorf("check active safe orbit: %w", err)
	}

	row, err := s.CreateSafeOrbit(ctx, database.CreateSafeOrbitParams{
		UserID:   pgUserID,
		StartsAt: pgtype.Timestamptz{Time: now, Valid: true},
		EndsAt:   pgEndsAt,
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" && pgErr.ConstraintName == "safe_orbit_intervals_active_user_idx" {
			return SafeOrbitState{}, ErrSafeOrbitAlreadyActive
		}
		return SafeOrbitState{}, fmt.Errorf("create safe orbit: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return SafeOrbitState{}, fmt.Errorf("commit tx: %w", err)
	}

	interval := toDomainSafeOrbitInterval(row)
	return SafeOrbitState{Active: true, Interval: &interval}, nil
}

// ExitSafeOrbit ends the Player's currently active Safe Orbit interval at current UTC time.
// Exiting before starts_at + 1 hour returns ErrSafeOrbitMinDuration.
func (m *DailyManager) ExitSafeOrbit(ctx context.Context, userID uuid.UUID) (SafeOrbitState, error) {
	tx, err := m.pool.Begin(ctx)
	if err != nil {
		return SafeOrbitState{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	s := m.storeFactory(tx)
	pgUserID := pgtype.UUID{Bytes: userID, Valid: true}

	if _, err := s.LockUserCache(ctx, pgUserID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SafeOrbitState{}, ErrPlayerNotReady
		}
		return SafeOrbitState{}, fmt.Errorf("lock player provisioning row: %w", err)
	}

	now := m.utcNow()
	active, err := s.GetActiveSafeOrbit(ctx, database.GetActiveSafeOrbitParams{
		UserID: pgUserID,
		At:     pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SafeOrbitState{}, ErrSafeOrbitNotActive
		}
		return SafeOrbitState{}, fmt.Errorf("get active safe orbit: %w", err)
	}

	if now.Before(active.StartsAt.Time.Add(SafeOrbitMinDuration)) {
		return SafeOrbitState{}, ErrSafeOrbitMinDuration
	}

	row, err := s.ExitSafeOrbit(ctx, database.ExitSafeOrbitParams{
		ID:     active.ID,
		UserID: pgUserID,
		EndsAt: pgtype.Timestamptz{Time: now, Valid: true},
	})
	if err != nil {
		return SafeOrbitState{}, fmt.Errorf("exit safe orbit: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return SafeOrbitState{}, fmt.Errorf("commit tx: %w", err)
	}

	interval := toDomainSafeOrbitInterval(row)
	return SafeOrbitState{Active: false, Interval: &interval}, nil
}

func toDomainSafeOrbitInterval(row database.SafeOrbitInterval) SafeOrbitInterval {
	var id, userID uuid.UUID
	if row.ID.Valid {
		id = row.ID.Bytes
	}
	if row.UserID.Valid {
		userID = row.UserID.Bytes
	}
	var startsAt, createdAt, updatedAt time.Time
	if row.StartsAt.Valid {
		startsAt = row.StartsAt.Time
	}
	if row.CreatedAt.Valid {
		createdAt = row.CreatedAt.Time
	}
	if row.UpdatedAt.Valid {
		updatedAt = row.UpdatedAt.Time
	}
	var endsAt *time.Time
	if row.EndsAt.Valid {
		t := row.EndsAt.Time
		endsAt = &t
	}
	return SafeOrbitInterval{
		ID:        id,
		UserID:    userID,
		StartsAt:  startsAt,
		EndsAt:    endsAt,
		CreatedAt: createdAt,
		UpdatedAt: updatedAt,
	}
}
