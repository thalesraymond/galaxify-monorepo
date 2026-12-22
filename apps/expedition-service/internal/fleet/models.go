// Package fleet owns the cooperative Fleet membership, invitation, goal-start,
// account-deletion cleanup, and Daily contribution accounting domain (ADR-0024).
package fleet

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
)

const (
	MaxMembers             int32 = 5
	DefaultTargetProgress  int32 = 15
	DefaultRewardMaterials int32 = 25
	MaxFleetNameRunes            = 64
	DefaultGoalDuration          = 7 * 24 * time.Hour
	DefaultInvitationTTL         = 7 * 24 * time.Hour
	inviteCodeRandomBytes        = 24

	StatusActive    = "ACTIVE"
	StatusDisbanded = "DISBANDED"

	RoleOwner  = "OWNER"
	RoleMember = "MEMBER"

	GoalStatusActive    = "ACTIVE"
	GoalStatusCompleted = "COMPLETED"
	GoalStatusFailed    = "FAILED"
)

// Fleet represents a cooperative Fleet aggregate.
type Fleet struct {
	ID          uuid.UUID
	Name        string
	OwnerUserID uuid.UUID
	Status      string
	MaxMembers  int32
	CreatedAt   time.Time
	DisbandedAt *time.Time
}

// Member represents a player's membership in a Fleet.
// ContributionCount is populated for the active goal when loaded via FleetView.
type Member struct {
	FleetID           uuid.UUID
	UserID            uuid.UUID
	Role              string
	JoinedAt          time.Time
	ContributionCount int32
}

// Invitation represents a single-use, time-bounded Fleet invitation.
type Invitation struct {
	ID         uuid.UUID
	FleetID    uuid.UUID
	InviteCode string
	CreatedBy  uuid.UUID
	ExpiresAt  time.Time
	UsedAt     *time.Time
	UsedBy     *uuid.UUID
	RevokedAt  *time.Time
	CreatedAt  time.Time
}

// Goal represents a shared 7-day Fleet Daily completion goal.
type Goal struct {
	ID              uuid.UUID
	FleetID         uuid.UUID
	TargetProgress  int32
	CurrentProgress int32
	RewardMaterials int32
	Status          string
	StartsAt        time.Time
	EndsAt          time.Time
	ResolvedAt      *time.Time
}

// FleetView is the authorized read view of a player's current Fleet.
// It deliberately excludes Safe Orbit status and any player PII.
type FleetView struct {
	Fleet      Fleet
	Members    []Member
	ActiveGoal *Goal
}

// ContributionResult reports whether a daily.completed event incremented an active goal.
type ContributionResult struct {
	Recorded        bool
	FleetID         uuid.UUID
	GoalID          uuid.UUID
	CurrentProgress int32
}

// TxStarter abstracts opening a PostgreSQL transaction.
type TxStarter interface {
	Begin(context.Context) (pgx.Tx, error)
}

// Store is the database surface required by the Fleet domain lifecycle.
type Store interface {
	InsertFleet(context.Context, database.InsertFleetParams) (database.Fleet, error)
	GetFleetByIDForUpdate(context.Context, pgtype.UUID) (database.Fleet, error)
	GetActiveFleetByID(context.Context, pgtype.UUID) (database.Fleet, error)
	UpdateFleetOwner(context.Context, database.UpdateFleetOwnerParams) (database.Fleet, error)
	DisbandFleet(context.Context, database.DisbandFleetParams) (database.Fleet, error)

	InsertFleetMember(context.Context, database.InsertFleetMemberParams) (database.FleetMember, error)
	GetFleetMemberByUser(context.Context, pgtype.UUID) (database.FleetMember, error)
	GetFleetMemberByFleetAndUser(context.Context, database.GetFleetMemberByFleetAndUserParams) (database.FleetMember, error)
	ListFleetMembers(context.Context, pgtype.UUID) ([]database.FleetMember, error)
	CountFleetMembers(context.Context, pgtype.UUID) (int64, error)
	DeleteFleetMember(context.Context, database.DeleteFleetMemberParams) error
	UpdateFleetMemberRole(context.Context, database.UpdateFleetMemberRoleParams) error
	GetNextOwnerCandidate(context.Context, database.GetNextOwnerCandidateParams) (database.FleetMember, error)

	InsertFleetInvitation(context.Context, database.InsertFleetInvitationParams) (database.FleetInvitation, error)
	GetFleetInvitationByCode(context.Context, string) (database.FleetInvitation, error)
	GetFleetInvitationByCodeForUpdate(context.Context, string) (database.FleetInvitation, error)
	ListOpenFleetInvitations(context.Context, database.ListOpenFleetInvitationsParams) ([]database.FleetInvitation, error)
	RevokeFleetInvitation(context.Context, database.RevokeFleetInvitationParams) (database.FleetInvitation, error)
	RevokeAllOpenFleetInvitations(context.Context, database.RevokeAllOpenFleetInvitationsParams) error
	MarkFleetInvitationUsed(context.Context, database.MarkFleetInvitationUsedParams) (database.FleetInvitation, error)

	InsertFleetGoal(context.Context, database.InsertFleetGoalParams) (database.FleetGoal, error)
	GetActiveFleetGoal(context.Context, pgtype.UUID) (database.FleetGoal, error)
	GetActiveFleetGoalForUpdate(context.Context, pgtype.UUID) (database.FleetGoal, error)
	FailActiveFleetGoal(context.Context, database.FailActiveFleetGoalParams) (database.FleetGoal, error)

	InsertFleetGoalContribution(context.Context, database.InsertFleetGoalContributionParams) (int64, error)
	IncrementFleetGoalProgress(context.Context, pgtype.UUID) (database.FleetGoal, error)
	ListContributionCountsByGoal(context.Context, pgtype.UUID) ([]database.ListContributionCountsByGoalRow, error)
}

// Manager provides authorized Fleet membership, invitation, goal-start,
// contribution accounting, and account-deletion cleanup operations.
type Manager interface {
	CreateFleet(ctx context.Context, userID uuid.UUID, name string) (FleetView, error)
	GetCurrentFleet(ctx context.Context, userID uuid.UUID) (FleetView, error)
	CreateInvitation(ctx context.Context, ownerID uuid.UUID) (Invitation, error)
	ListInvitations(ctx context.Context, ownerID uuid.UUID) ([]Invitation, error)
	RevokeInvitation(ctx context.Context, ownerID, invitationID uuid.UUID) error
	RedeemInvitation(ctx context.Context, userID uuid.UUID, code string) (FleetView, error)
	LeaveFleet(ctx context.Context, userID uuid.UUID) error
	KickMember(ctx context.Context, ownerID, targetUserID uuid.UUID) error
	StartGoal(ctx context.Context, ownerID uuid.UUID) (Goal, error)
	RecordDailyContribution(ctx context.Context, tx pgx.Tx, userID, eventID uuid.UUID, occurredAt time.Time) (ContributionResult, error)
	HandleUserDeleted(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error
}

// Option configures deterministic dependencies for a Manager.
type Option func(*manager)

// WithClock overrides the clock used for timestamps and TTL evaluation.
func WithClock(now func() time.Time) Option {
	return func(m *manager) {
		if now != nil {
			m.now = now
		}
	}
}

// WithInviteCodeGenerator overrides invite code generation for tests.
func WithInviteCodeGenerator(gen func() (string, error)) Option {
	return func(m *manager) {
		if gen != nil {
			m.genInviteCode = gen
		}
	}
}
