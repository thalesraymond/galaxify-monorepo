package fleet

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
)

type manager struct {
	store         Store
	txStarter     TxStarter
	storeFactory  func(pgx.Tx) Store
	now           func() time.Time
	genInviteCode func() (string, error)
}

// NewManager creates the cooperative Fleet lifecycle manager.
func NewManager(store Store, txStarter TxStarter, storeFactory func(pgx.Tx) Store, opts ...Option) Manager {
	m := &manager{
		store:         store,
		txStarter:     txStarter,
		storeFactory:  storeFactory,
		now:           time.Now,
		genInviteCode: generateInviteCode,
	}
	for _, opt := range opts {
		opt(m)
	}
	return m
}

// NormalizeName trims surrounding whitespace and enforces the 1..64 rune limit.
func NormalizeName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	n := utf8.RuneCountInString(trimmed)
	if n < 1 || n > MaxFleetNameRunes {
		return "", ErrInvalidInput
	}
	return trimmed, nil
}

func generateInviteCode() (string, error) {
	buf := make([]byte, inviteCodeRandomBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate invite code: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func (m *manager) CreateFleet(ctx context.Context, userID uuid.UUID, name string) (FleetView, error) {
	normalizedName, err := NormalizeName(name)
	if err != nil {
		return FleetView{}, err
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return FleetView{}, fmt.Errorf("begin create fleet transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	now := m.now().UTC()
	pgUserID := pgUUID(userID)
	pgNow := pgTime(now)

	if _, err := store.GetFleetMemberByUser(ctx, pgUserID); err == nil {
		return FleetView{}, ErrAlreadyInFleet
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, fmt.Errorf("check existing fleet membership: %w", err)
	}

	fleetRow, err := store.InsertFleet(ctx, database.InsertFleetParams{
		Name:        normalizedName,
		OwnerUserID: pgUserID,
		MaxMembers:  MaxMembers,
		CreatedAt:   pgNow,
	})
	if err != nil {
		return FleetView{}, fmt.Errorf("insert fleet: %w", err)
	}

	memberRow, err := store.InsertFleetMember(ctx, database.InsertFleetMemberParams{
		FleetID:  fleetRow.ID,
		UserID:   pgUserID,
		Role:     RoleOwner,
		JoinedAt: pgNow,
	})
	if err != nil {
		if isUniqueViolation(err) {
			return FleetView{}, ErrAlreadyInFleet
		}
		return FleetView{}, fmt.Errorf("insert founding fleet member: %w", err)
	}

	goalRow, err := store.InsertFleetGoal(ctx, database.InsertFleetGoalParams{
		FleetID:         fleetRow.ID,
		TargetProgress:  DefaultTargetProgress,
		RewardMaterials: DefaultRewardMaterials,
		StartsAt:        pgNow,
		EndsAt:          pgTime(now.Add(DefaultGoalDuration)),
	})
	if err != nil {
		return FleetView{}, fmt.Errorf("insert initial fleet goal: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return FleetView{}, fmt.Errorf("commit create fleet transaction: %w", err)
	}

	goal := goalFromDB(goalRow)
	return FleetView{
		Fleet:      fleetFromDB(fleetRow),
		Members:    []Member{memberFromDB(memberRow)},
		ActiveGoal: &goal,
	}, nil
}

func (m *manager) GetCurrentFleet(ctx context.Context, userID uuid.UUID) (FleetView, error) {
	return loadFleetViewForUser(ctx, m.store, userID)
}

func (m *manager) CreateInvitation(ctx context.Context, ownerID uuid.UUID) (Invitation, error) {
	code, err := m.genInviteCode()
	if err != nil {
		return Invitation{}, err
	}
	if strings.TrimSpace(code) == "" {
		return Invitation{}, ErrInvalidInput
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return Invitation{}, fmt.Errorf("begin create invitation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	fleetRow, _, err := lockActiveFleetForMember(ctx, store, ownerID, true)
	if err != nil {
		return Invitation{}, err
	}

	now := m.now().UTC()
	invRow, err := store.InsertFleetInvitation(ctx, database.InsertFleetInvitationParams{
		FleetID:    fleetRow.ID,
		InviteCode: code,
		CreatedBy:  pgUUID(ownerID),
		ExpiresAt:  pgTime(now.Add(DefaultInvitationTTL)),
		CreatedAt:  pgTime(now),
	})
	if err != nil {
		return Invitation{}, fmt.Errorf("insert fleet invitation: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Invitation{}, fmt.Errorf("commit create invitation transaction: %w", err)
	}
	return invitationFromDB(invRow), nil
}

func (m *manager) ListInvitations(ctx context.Context, ownerID uuid.UUID) ([]Invitation, error) {
	pgOwnerID := pgUUID(ownerID)
	memberRow, err := m.store.GetFleetMemberByUser(ctx, pgOwnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get fleet membership: %w", err)
	}

	fleetRow, err := m.store.GetActiveFleetByID(ctx, memberRow.FleetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrFleetNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get active fleet: %w", err)
	}
	if memberRow.Role != RoleOwner {
		return nil, ErrOwnerRequired
	}

	rows, err := m.store.ListOpenFleetInvitations(ctx, database.ListOpenFleetInvitationsParams{
		FleetID:   fleetRow.ID,
		ExpiresAt: pgTime(m.now().UTC()),
	})
	if err != nil {
		return nil, fmt.Errorf("list open fleet invitations: %w", err)
	}

	out := make([]Invitation, 0, len(rows))
	for _, r := range rows {
		out = append(out, invitationFromDB(r))
	}
	return out, nil
}

func (m *manager) RevokeInvitation(ctx context.Context, ownerID, invitationID uuid.UUID) error {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin revoke invitation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	fleetRow, _, err := lockActiveFleetForMember(ctx, store, ownerID, true)
	if err != nil {
		return err
	}

	_, err = store.RevokeFleetInvitation(ctx, database.RevokeFleetInvitationParams{
		ID:        pgUUID(invitationID),
		FleetID:   fleetRow.ID,
		RevokedAt: pgTime(m.now().UTC()),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInvitationInvalid
	}
	if err != nil {
		return fmt.Errorf("revoke fleet invitation: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit revoke invitation transaction: %w", err)
	}
	return nil
}

func (m *manager) RedeemInvitation(ctx context.Context, userID uuid.UUID, code string) (FleetView, error) {
	trimmedCode := strings.TrimSpace(code)
	if trimmedCode == "" {
		return FleetView{}, ErrInvitationInvalid
	}

	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return FleetView{}, fmt.Errorf("begin redeem invitation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	// Lock order: fleets -> fleet_invitations (matches Leave/Disband/Revoke to prevent deadlocks).
	invLookup, err := store.GetFleetInvitationByCode(ctx, trimmedCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, ErrInvitationInvalid
	}
	if err != nil {
		return FleetView{}, fmt.Errorf("lookup fleet invitation: %w", err)
	}

	fleetRow, err := store.GetFleetByIDForUpdate(ctx, invLookup.FleetID)
	if errors.Is(err, pgx.ErrNoRows) || fleetRow.Status != StatusActive {
		return FleetView{}, ErrInvitationInvalid
	}
	if err != nil {
		return FleetView{}, fmt.Errorf("lock fleet for invitation redemption: %w", err)
	}

	invRow, err := store.GetFleetInvitationByCodeForUpdate(ctx, trimmedCode)
	if errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, ErrInvitationInvalid
	}
	if err != nil {
		return FleetView{}, fmt.Errorf("lock fleet invitation: %w", err)
	}

	now := m.now().UTC()
	if invRow.FleetID != fleetRow.ID || invRow.UsedAt.Valid || invRow.RevokedAt.Valid || !invRow.ExpiresAt.Time.After(now) {
		return FleetView{}, ErrInvitationInvalid
	}

	pgUserID := pgUUID(userID)
	// Check caller membership and Fleet capacity BEFORE burning the single-use code.
	if _, err := store.GetFleetMemberByUser(ctx, pgUserID); err == nil {
		return FleetView{}, ErrAlreadyInFleet
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, fmt.Errorf("check caller fleet membership: %w", err)
	}

	memberCount, err := store.CountFleetMembers(ctx, fleetRow.ID)
	if err != nil {
		return FleetView{}, fmt.Errorf("count fleet members: %w", err)
	}
	if memberCount >= int64(fleetRow.MaxMembers) {
		return FleetView{}, ErrFleetFull
	}

	pgNow := pgTime(now)
	if _, err := store.MarkFleetInvitationUsed(ctx, database.MarkFleetInvitationUsedParams{
		ID:     invRow.ID,
		UsedAt: pgNow,
		UsedBy: pgUserID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, ErrInvitationInvalid
	} else if err != nil {
		return FleetView{}, fmt.Errorf("mark fleet invitation used: %w", err)
	}

	if _, err := store.InsertFleetMember(ctx, database.InsertFleetMemberParams{
		FleetID:  fleetRow.ID,
		UserID:   pgUserID,
		Role:     RoleMember,
		JoinedAt: pgNow,
	}); err != nil {
		if isUniqueViolation(err) {
			// Transaction rolls back, leaving the invite code unburned.
			return FleetView{}, ErrAlreadyInFleet
		}
		return FleetView{}, fmt.Errorf("insert fleet member: %w", err)
	}

	view, err := loadFleetView(ctx, store, fleetRow)
	if err != nil {
		return FleetView{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return FleetView{}, fmt.Errorf("commit redeem invitation transaction: %w", err)
	}
	return view, nil
}

func (m *manager) LeaveFleet(ctx context.Context, userID uuid.UUID) error {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin leave fleet transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	removed, err := removeMemberTx(ctx, store, userID, m.now().UTC())
	if err != nil {
		return err
	}
	if !removed {
		return ErrFleetNotFound
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit leave fleet transaction: %w", err)
	}
	return nil
}

func (m *manager) KickMember(ctx context.Context, ownerID, targetUserID uuid.UUID) error {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin kick member transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	fleetRow, _, err := lockActiveFleetForMember(ctx, store, ownerID, true)
	if err != nil {
		return err
	}
	if ownerID == targetUserID {
		return ErrCannotKickSelf
	}

	pgTargetID := pgUUID(targetUserID)
	if _, err := store.GetFleetMemberByFleetAndUser(ctx, database.GetFleetMemberByFleetAndUserParams{
		FleetID: fleetRow.ID,
		UserID:  pgTargetID,
	}); errors.Is(err, pgx.ErrNoRows) {
		return ErrFleetNotFound
	} else if err != nil {
		return fmt.Errorf("get target fleet member: %w", err)
	}

	if err := store.DeleteFleetMember(ctx, database.DeleteFleetMemberParams{
		FleetID: fleetRow.ID,
		UserID:  pgTargetID,
	}); err != nil {
		return fmt.Errorf("delete kicked fleet member: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit kick member transaction: %w", err)
	}
	return nil
}

func (m *manager) StartGoal(ctx context.Context, ownerID uuid.UUID) (Goal, error) {
	tx, err := m.txStarter.Begin(ctx)
	if err != nil {
		return Goal{}, fmt.Errorf("begin start goal transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	store := m.storeFactory(tx)
	fleetRow, _, err := lockActiveFleetForMember(ctx, store, ownerID, true)
	if err != nil {
		return Goal{}, err
	}

	if _, err := store.GetActiveFleetGoal(ctx, fleetRow.ID); err == nil {
		return Goal{}, ErrGoalAlreadyActive
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return Goal{}, fmt.Errorf("check active fleet goal: %w", err)
	}

	now := m.now().UTC()
	goalRow, err := store.InsertFleetGoal(ctx, database.InsertFleetGoalParams{
		FleetID:         fleetRow.ID,
		TargetProgress:  DefaultTargetProgress,
		RewardMaterials: DefaultRewardMaterials,
		StartsAt:        pgTime(now),
		EndsAt:          pgTime(now.Add(DefaultGoalDuration)),
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.ConstraintName == "fleet_goals_active_idx" {
			return Goal{}, ErrGoalAlreadyActive
		}
		return Goal{}, fmt.Errorf("insert fleet goal: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return Goal{}, fmt.Errorf("commit start goal transaction: %w", err)
	}
	return goalFromDB(goalRow), nil
}

func (m *manager) RecordDailyContribution(
	ctx context.Context,
	tx pgx.Tx,
	userID, eventID uuid.UUID,
	occurredAt time.Time,
) (ContributionResult, error) {
	return recordDailyContributionTx(ctx, m.storeFactory(tx), userID, eventID, occurredAt)
}

func (m *manager) HandleUserDeleted(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	_, err := removeMemberTx(ctx, m.storeFactory(tx), userID, m.now().UTC())
	return err
}

// RecordDailyContribution applies a daily.completed event inside an existing
// consumer transaction using the membership-at-completion and goal-window rules.
// It never transitions goals to COMPLETED or stages reward events (handled in #354).
func RecordDailyContribution(
	ctx context.Context,
	tx pgx.Tx,
	userID, eventID uuid.UUID,
	occurredAt time.Time,
) (ContributionResult, error) {
	return recordDailyContributionTx(ctx, database.New(tx), userID, eventID, occurredAt)
}

// HandleUserDeleted applies Fleet departure, longest-tenure ownership transfer,
// or last-member disband inside an existing consumer transaction.
func HandleUserDeleted(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	_, err := removeMemberTx(ctx, database.New(tx), userID, time.Now().UTC())
	return err
}

func recordDailyContributionTx(
	ctx context.Context,
	store Store,
	userID, eventID uuid.UUID,
	occurredAt time.Time,
) (ContributionResult, error) {
	pgUserID := pgUUID(userID)
	memberRow, err := store.GetFleetMemberByUser(ctx, pgUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ContributionResult{}, nil
	}
	if err != nil {
		return ContributionResult{}, fmt.Errorf("get fleet member for contribution: %w", err)
	}

	// Require joined_at <= occurredAt (pre-join events never count).
	if memberRow.JoinedAt.Time.After(occurredAt) {
		return ContributionResult{}, nil
	}

	goalRow, err := store.GetActiveFleetGoalForUpdate(ctx, memberRow.FleetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return ContributionResult{}, nil
	}
	if err != nil {
		return ContributionResult{}, fmt.Errorf("lock active fleet goal: %w", err)
	}

	// Require starts_at <= occurredAt < ends_at (judged at event occurrence time).
	if occurredAt.Before(goalRow.StartsAt.Time) || !occurredAt.Before(goalRow.EndsAt.Time) {
		return ContributionResult{}, nil
	}

	rows, err := store.InsertFleetGoalContribution(ctx, database.InsertFleetGoalContributionParams{
		FleetGoalID:   goalRow.ID,
		UserID:        pgUserID,
		EventID:       pgUUID(eventID),
		ContributedAt: pgTime(occurredAt.UTC()),
	})
	if err != nil {
		return ContributionResult{}, fmt.Errorf("insert fleet goal contribution: %w", err)
	}
	if rows == 0 {
		return ContributionResult{}, nil
	}

	updatedGoal, err := store.IncrementFleetGoalProgress(ctx, goalRow.ID)
	if err != nil {
		return ContributionResult{}, fmt.Errorf("increment fleet goal progress: %w", err)
	}

	return ContributionResult{
		Recorded:        true,
		FleetID:         uuid.UUID(goalRow.FleetID.Bytes),
		GoalID:          uuid.UUID(goalRow.ID.Bytes),
		CurrentProgress: updatedGoal.CurrentProgress,
	}, nil
}

// removeMemberTx removes userID from their active Fleet under a FOR UPDATE lock
// on the fleets row. If the departing user is OWNER and other members remain,
// ownership transfers to the longest-tenured remaining member; if they are the
// last member, the Fleet is disbanded, any ACTIVE goal becomes FAILED, and all
// open invitations are revoked.
func removeMemberTx(ctx context.Context, store Store, userID uuid.UUID, now time.Time) (bool, error) {
	pgUserID := pgUUID(userID)
	initialMember, err := store.GetFleetMemberByUser(ctx, pgUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get fleet member for removal: %w", err)
	}

	fleetRow, err := store.GetFleetByIDForUpdate(ctx, initialMember.FleetID)
	if errors.Is(err, pgx.ErrNoRows) || fleetRow.Status != StatusActive {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock fleet for member removal: %w", err)
	}

	// Re-read membership after acquiring the Fleet lock so a concurrent owner
	// transfer cannot cause a newly promoted OWNER to be deleted as MEMBER.
	memberRow, err := store.GetFleetMemberByFleetAndUser(ctx, database.GetFleetMemberByFleetAndUserParams{
		FleetID: fleetRow.ID,
		UserID:  pgUserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("re-read fleet member under lock: %w", err)
	}

	if memberRow.Role != RoleOwner {
		if err := store.DeleteFleetMember(ctx, database.DeleteFleetMemberParams{
			FleetID: fleetRow.ID,
			UserID:  pgUserID,
		}); err != nil {
			return false, fmt.Errorf("delete fleet member: %w", err)
		}
		return true, nil
	}

	candidate, err := store.GetNextOwnerCandidate(ctx, database.GetNextOwnerCandidateParams{
		FleetID: fleetRow.ID,
		UserID:  pgUserID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("find next fleet owner candidate: %w", err)
	}
	hasCandidate := err == nil

	// Delete departing OWNER before promoting successor to satisfy fleet_members_one_owner_idx.
	if err := store.DeleteFleetMember(ctx, database.DeleteFleetMemberParams{
		FleetID: fleetRow.ID,
		UserID:  pgUserID,
	}); err != nil {
		return false, fmt.Errorf("delete departing fleet owner: %w", err)
	}

	if hasCandidate {
		if err := store.UpdateFleetMemberRole(ctx, database.UpdateFleetMemberRoleParams{
			FleetID: fleetRow.ID,
			UserID:  candidate.UserID,
			Role:    RoleOwner,
		}); err != nil {
			return false, fmt.Errorf("promote successor fleet owner: %w", err)
		}
		if _, err := store.UpdateFleetOwner(ctx, database.UpdateFleetOwnerParams{
			ID:          fleetRow.ID,
			OwnerUserID: candidate.UserID,
		}); err != nil {
			return false, fmt.Errorf("update fleet owner_user_id: %w", err)
		}
		return true, nil
	}

	// Last member leaving: disband Fleet, fail active goal (0 penalties), revoke open invites.
	pgNow := pgTime(now.UTC())
	if _, err := store.DisbandFleet(ctx, database.DisbandFleetParams{
		ID:          fleetRow.ID,
		DisbandedAt: pgNow,
	}); err != nil {
		return false, fmt.Errorf("disband fleet: %w", err)
	}
	if _, err := store.FailActiveFleetGoal(ctx, database.FailActiveFleetGoalParams{
		FleetID:    fleetRow.ID,
		ResolvedAt: pgNow,
	}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("fail active fleet goal on disband: %w", err)
	}
	if err := store.RevokeAllOpenFleetInvitations(ctx, database.RevokeAllOpenFleetInvitationsParams{
		FleetID:   fleetRow.ID,
		RevokedAt: pgNow,
	}); err != nil {
		return false, fmt.Errorf("revoke fleet invitations on disband: %w", err)
	}
	return true, nil
}

func lockActiveFleetForMember(
	ctx context.Context,
	store Store,
	userID uuid.UUID,
	requireOwner bool,
) (database.Fleet, database.FleetMember, error) {
	pgUserID := pgUUID(userID)
	initialMember, err := store.GetFleetMemberByUser(ctx, pgUserID)
	if errors.Is(err, pgx.ErrNoRows) {
		return database.Fleet{}, database.FleetMember{}, ErrFleetNotFound
	}
	if err != nil {
		return database.Fleet{}, database.FleetMember{}, fmt.Errorf("get fleet membership: %w", err)
	}

	fleetRow, err := store.GetFleetByIDForUpdate(ctx, initialMember.FleetID)
	if errors.Is(err, pgx.ErrNoRows) || fleetRow.Status != StatusActive {
		return database.Fleet{}, database.FleetMember{}, ErrFleetNotFound
	}
	if err != nil {
		return database.Fleet{}, database.FleetMember{}, fmt.Errorf("lock fleet: %w", err)
	}

	// Re-read membership under the Fleet lock to observe concurrent kicks or promotions.
	memberRow, err := store.GetFleetMemberByFleetAndUser(ctx, database.GetFleetMemberByFleetAndUserParams{
		FleetID: fleetRow.ID,
		UserID:  pgUserID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return database.Fleet{}, database.FleetMember{}, ErrFleetNotFound
	}
	if err != nil {
		return database.Fleet{}, database.FleetMember{}, fmt.Errorf("re-read fleet membership under lock: %w", err)
	}

	if requireOwner && memberRow.Role != RoleOwner {
		return database.Fleet{}, database.FleetMember{}, ErrOwnerRequired
	}
	return fleetRow, memberRow, nil
}

func loadFleetViewForUser(ctx context.Context, store Store, userID uuid.UUID) (FleetView, error) {
	memberRow, err := store.GetFleetMemberByUser(ctx, pgUUID(userID))
	if errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, ErrFleetNotFound
	}
	if err != nil {
		return FleetView{}, fmt.Errorf("get fleet membership: %w", err)
	}

	fleetRow, err := store.GetActiveFleetByID(ctx, memberRow.FleetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, ErrFleetNotFound
	}
	if err != nil {
		return FleetView{}, fmt.Errorf("get active fleet: %w", err)
	}

	return loadFleetView(ctx, store, fleetRow)
}

func loadFleetView(ctx context.Context, store Store, fleetRow database.Fleet) (FleetView, error) {
	memberRows, err := store.ListFleetMembers(ctx, fleetRow.ID)
	if err != nil {
		return FleetView{}, fmt.Errorf("list fleet members: %w", err)
	}

	var activeGoal *Goal
	countsByUser := map[uuid.UUID]int32{}
	goalRow, err := store.GetActiveFleetGoal(ctx, fleetRow.ID)
	if err == nil {
		g := goalFromDB(goalRow)
		activeGoal = &g
		countRows, err := store.ListContributionCountsByGoal(ctx, goalRow.ID)
		if err != nil {
			return FleetView{}, fmt.Errorf("list fleet goal contribution counts: %w", err)
		}
		for _, r := range countRows {
			countsByUser[uuid.UUID(r.UserID.Bytes)] = r.ContributionCount
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return FleetView{}, fmt.Errorf("get active fleet goal: %w", err)
	}

	members := make([]Member, 0, len(memberRows))
	for _, r := range memberRows {
		m := memberFromDB(r)
		m.ContributionCount = countsByUser[m.UserID]
		members = append(members, m)
	}

	return FleetView{
		Fleet:      fleetFromDB(fleetRow),
		Members:    members,
		ActiveGoal: activeGoal,
	}, nil
}

func fleetFromDB(row database.Fleet) Fleet {
	f := Fleet{
		ID:          uuid.UUID(row.ID.Bytes),
		Name:        row.Name,
		OwnerUserID: uuid.UUID(row.OwnerUserID.Bytes),
		Status:      row.Status,
		MaxMembers:  row.MaxMembers,
		CreatedAt:   row.CreatedAt.Time,
	}
	if row.DisbandedAt.Valid {
		t := row.DisbandedAt.Time
		f.DisbandedAt = &t
	}
	return f
}

func memberFromDB(row database.FleetMember) Member {
	return Member{
		FleetID:  uuid.UUID(row.FleetID.Bytes),
		UserID:   uuid.UUID(row.UserID.Bytes),
		Role:     row.Role,
		JoinedAt: row.JoinedAt.Time,
	}
}

func invitationFromDB(row database.FleetInvitation) Invitation {
	inv := Invitation{
		ID:         uuid.UUID(row.ID.Bytes),
		FleetID:    uuid.UUID(row.FleetID.Bytes),
		InviteCode: row.InviteCode,
		CreatedBy:  uuid.UUID(row.CreatedBy.Bytes),
		ExpiresAt:  row.ExpiresAt.Time,
		CreatedAt:  row.CreatedAt.Time,
	}
	if row.UsedAt.Valid {
		t := row.UsedAt.Time
		inv.UsedAt = &t
	}
	if row.UsedBy.Valid {
		u := uuid.UUID(row.UsedBy.Bytes)
		inv.UsedBy = &u
	}
	if row.RevokedAt.Valid {
		t := row.RevokedAt.Time
		inv.RevokedAt = &t
	}
	return inv
}

func goalFromDB(row database.FleetGoal) Goal {
	g := Goal{
		ID:              uuid.UUID(row.ID.Bytes),
		FleetID:         uuid.UUID(row.FleetID.Bytes),
		TargetProgress:  row.TargetProgress,
		CurrentProgress: row.CurrentProgress,
		RewardMaterials: row.RewardMaterials,
		Status:          row.Status,
		StartsAt:        row.StartsAt.Time,
		EndsAt:          row.EndsAt.Time,
	}
	if row.ResolvedAt.Valid {
		t := row.ResolvedAt.Time
		g.ResolvedAt = &t
	}
	return g
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func pgTime(t time.Time) pgtype.Timestamptz {
	return pgtype.Timestamptz{Time: t, Valid: true}
}

var _ Manager = (*manager)(nil)
