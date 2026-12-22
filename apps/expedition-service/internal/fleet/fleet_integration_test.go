//go:build integration

package fleet_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/fleet"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

const expeditionSchemaDir = "../../sql/schema"

func newManager(pool *pgxpool.Pool, opts ...fleet.Option) fleet.Manager {
	return fleet.NewManager(
		database.New(pool),
		pool,
		func(tx pgx.Tx) fleet.Store { return database.New(tx) },
		opts...,
	)
}

func fixedClock(t time.Time) func() time.Time {
	var mu sync.Mutex
	cur := t
	return func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
}

func TestFleetLifecycleIntegration_CreateAndInvitations(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := newManager(pool, fleet.WithClock(func() time.Time { return now }))

	owner := uuid.New()
	view, err := mgr.CreateFleet(t.Context(), owner, "  Vanguard  ")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	if view.Fleet.Name != "Vanguard" || view.Fleet.Status != fleet.StatusActive || view.Fleet.MaxMembers != 5 {
		t.Fatalf("unexpected fleet: %+v", view.Fleet)
	}
	if len(view.Members) != 1 || view.Members[0].UserID != owner || view.Members[0].Role != fleet.RoleOwner {
		t.Fatalf("unexpected members: %+v", view.Members)
	}
	if view.ActiveGoal == nil || view.ActiveGoal.TargetProgress != 15 || view.ActiveGoal.RewardMaterials != 25 || view.ActiveGoal.Status != fleet.GoalStatusActive {
		t.Fatalf("unexpected initial goal: %+v", view.ActiveGoal)
	}
	if !view.ActiveGoal.EndsAt.Equal(base.Add(7 * 24 * time.Hour)) {
		t.Fatalf("goal ends_at = %v, want %v", view.ActiveGoal.EndsAt, base.Add(7*24*time.Hour))
	}

	// Second fleet create fails with ErrAlreadyInFleet.
	if _, err := mgr.CreateFleet(t.Context(), owner, "Second"); !errors.Is(err, fleet.ErrAlreadyInFleet) {
		t.Fatalf("second CreateFleet error = %v, want ErrAlreadyInFleet", err)
	}

	// Create invitation and verify 7-day TTL.
	inv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	if len(inv.InviteCode) < 22 {
		t.Fatalf("invite code too short: %q", inv.InviteCode)
	}
	if !inv.ExpiresAt.Equal(base.Add(7 * 24 * time.Hour)) {
		t.Fatalf("invite expires_at = %v, want %v", inv.ExpiresAt, base.Add(7*24*time.Hour))
	}

	// Already-in-fleet player cannot redeem AND code must NOT be burned.
	otherOwner := uuid.New()
	if _, err := mgr.CreateFleet(t.Context(), otherOwner, "Other Fleet"); err != nil {
		t.Fatalf("CreateFleet other: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), otherOwner, inv.InviteCode); !errors.Is(err, fleet.ErrAlreadyInFleet) {
		t.Fatalf("RedeemInvitation already in fleet = %v, want ErrAlreadyInFleet", err)
	}

	// Verify code is still open and unburned.
	open, err := mgr.ListInvitations(t.Context(), owner)
	if err != nil || len(open) != 1 || open[0].ID != inv.ID {
		t.Fatalf("expected unburned invite in open list, got len=%d err=%v", len(open), err)
	}

	// Eligible player redeems the SAME code successfully.
	joiner := uuid.New()
	joined, err := mgr.RedeemInvitation(t.Context(), joiner, inv.InviteCode)
	if err != nil {
		t.Fatalf("RedeemInvitation joiner: %v", err)
	}
	if len(joined.Members) != 2 {
		t.Fatalf("expected 2 members, got %d", len(joined.Members))
	}

	// Uniform ErrInvitationInvalid for used, unknown, revoked, and expired codes.
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), inv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("used code error = %v, want ErrInvitationInvalid", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), "does-not-exist"); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("unknown code error = %v, want ErrInvitationInvalid", err)
	}

	revInv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation revoke: %v", err)
	}
	if err := mgr.RevokeInvitation(t.Context(), owner, revInv.ID); err != nil {
		t.Fatalf("RevokeInvitation: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), revInv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("revoked code error = %v, want ErrInvitationInvalid", err)
	}
	if err := mgr.RevokeInvitation(t.Context(), owner, revInv.ID); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("double RevokeInvitation error = %v, want ErrInvitationInvalid", err)
	}

	expInv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation expire: %v", err)
	}
	now = base.Add(7*24*time.Hour + time.Second)
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), expInv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("expired code error = %v, want ErrInvitationInvalid", err)
	}
	if open, err := mgr.ListInvitations(t.Context(), owner); err != nil || len(open) != 0 {
		t.Fatalf("expected 0 open invites after expiry, got %d err=%v", len(open), err)
	}

	// Non-owner cannot manage invitations.
	if _, err := mgr.CreateInvitation(t.Context(), joiner); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("member CreateInvitation error = %v, want ErrOwnerRequired", err)
	}
	if _, err := mgr.ListInvitations(t.Context(), joiner); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("member ListInvitations error = %v, want ErrOwnerRequired", err)
	}
	if err := mgr.RevokeInvitation(t.Context(), joiner, inv.ID); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("member RevokeInvitation error = %v, want ErrOwnerRequired", err)
	}
}

func TestFleetLifecycleIntegration_ConcurrentRedeemAtCapacity(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	mgr := newManager(pool, fleet.WithClock(fixedClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))))

	owner := uuid.New()
	if _, err := mgr.CreateFleet(t.Context(), owner, "Full Fleet"); err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}

	// Fill Fleet to 4/5 members.
	for i := 0; i < 3; i++ {
		inv, err := mgr.CreateInvitation(t.Context(), owner)
		if err != nil {
			t.Fatalf("CreateInvitation fill %d: %v", i, err)
		}
		if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), inv.InviteCode); err != nil {
			t.Fatalf("RedeemInvitation fill %d: %v", i, err)
		}
	}

	// Issue 5 fresh invite codes and race 5 players for the final slot.
	codes := make([]string, 5)
	for i := range codes {
		inv, err := mgr.CreateInvitation(t.Context(), owner)
		if err != nil {
			t.Fatalf("CreateInvitation race %d: %v", i, err)
		}
		codes[i] = inv.InviteCode
	}

	var wg sync.WaitGroup
	errs := make([]error, len(codes))
	start := make(chan struct{})
	for i, code := range codes {
		wg.Add(1)
		go func(idx int, inviteCode string) {
			defer wg.Done()
			<-start
			_, errs[idx] = mgr.RedeemInvitation(t.Context(), uuid.New(), inviteCode)
		}(i, code)
	}
	close(start)
	wg.Wait()

	var okCount, fullCount int
	for _, err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, fleet.ErrFleetFull):
			fullCount++
		default:
			t.Fatalf("unexpected concurrent redeem error: %v", err)
		}
	}
	if okCount != 1 || fullCount != 4 {
		t.Fatalf("concurrent redeem outcomes: ok=%d full=%d, want ok=1 full=4", okCount, fullCount)
	}

	// Verify the 4 failed redemptions did NOT burn their invite codes.
	var unburned int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM fleet_invitations WHERE used_at IS NULL AND revoked_at IS NULL`).Scan(&unburned); err != nil {
		t.Fatalf("count unburned invites: %v", err)
	}
	if unburned != 4 {
		t.Fatalf("unburned invite count = %d, want 4", unburned)
	}

	// Verify one of the unburned codes succeeds once a slot opens.
	view, err := mgr.GetCurrentFleet(t.Context(), owner)
	if err != nil || len(view.Members) != 5 {
		t.Fatalf("expected 5 members, got %d err=%v", len(view.Members), err)
	}
	if err := mgr.LeaveFleet(t.Context(), view.Members[4].UserID); err != nil {
		t.Fatalf("LeaveFleet: %v", err)
	}
	open, err := mgr.ListInvitations(t.Context(), owner)
	if err != nil || len(open) != 4 {
		t.Fatalf("expected 4 open invites, got %d err=%v", len(open), err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), open[0].InviteCode); err != nil {
		t.Fatalf("expected unburned code to work after member leaves: %v", err)
	}
}

func TestFleetLifecycleIntegration_ConcurrentSameCodeAndSameUser(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	mgr := newManager(pool, fleet.WithClock(fixedClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))))

	owner1 := uuid.New()
	if _, err := mgr.CreateFleet(t.Context(), owner1, "Alpha"); err != nil {
		t.Fatalf("CreateFleet Alpha: %v", err)
	}
	owner2 := uuid.New()
	if _, err := mgr.CreateFleet(t.Context(), owner2, "Beta"); err != nil {
		t.Fatalf("CreateFleet Beta: %v", err)
	}

	// Case 1: Two players race on the exact same single-use code.
	sharedInv, err := mgr.CreateInvitation(t.Context(), owner1)
	if err != nil {
		t.Fatalf("CreateInvitation shared: %v", err)
	}
	var wg sync.WaitGroup
	res := make([]error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			_, res[idx] = mgr.RedeemInvitation(t.Context(), uuid.New(), sharedInv.InviteCode)
		}(i)
	}
	close(start)
	wg.Wait()
	var wins, invalids int
	for _, err := range res {
		if err == nil {
			wins++
		} else if errors.Is(err, fleet.ErrInvitationInvalid) {
			invalids++
		} else {
			t.Fatalf("unexpected same-code redeem error: %v", err)
		}
	}
	if wins != 1 || invalids != 1 {
		t.Fatalf("same-code race: wins=%d invalids=%d, want 1/1", wins, invalids)
	}

	// Case 2: One player races to redeem invites for two different Fleets.
	inv1, err := mgr.CreateInvitation(t.Context(), owner1)
	if err != nil {
		t.Fatalf("CreateInvitation inv1: %v", err)
	}
	inv2, err := mgr.CreateInvitation(t.Context(), owner2)
	if err != nil {
		t.Fatalf("CreateInvitation inv2: %v", err)
	}
	racer := uuid.New()
	raceCodes := []string{inv1.InviteCode, inv2.InviteCode}
	raceErrs := make([]error, 2)
	start2 := make(chan struct{})
	for i, code := range raceCodes {
		wg.Add(1)
		go func(idx int, c string) {
			defer wg.Done()
			<-start2
			_, raceErrs[idx] = mgr.RedeemInvitation(t.Context(), racer, c)
		}(i, code)
	}
	close(start2)
	wg.Wait()
	var joined, already int
	var losingCode string
	for i, err := range raceErrs {
		switch {
		case err == nil:
			joined++
		case errors.Is(err, fleet.ErrAlreadyInFleet):
			already++
			losingCode = raceCodes[i]
		default:
			t.Fatalf("unexpected same-user race error: %v", err)
		}
	}
	if joined != 1 || already != 1 {
		t.Fatalf("same-user race: joined=%d already=%d, want 1/1", joined, already)
	}
	var usedAtIsNull bool
	if err := pool.QueryRow(context.Background(), `SELECT used_at IS NULL FROM fleet_invitations WHERE invite_code = $1`, losingCode).Scan(&usedAtIsNull); err != nil {
		t.Fatalf("check losing code: %v", err)
	}
	if !usedAtIsNull {
		t.Fatalf("losing invite code %q must remain unburned", losingCode)
	}
}

func TestFleetLifecycleIntegration_OwnerTransferTieBreakAndDisband(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := newManager(pool, fleet.WithClock(func() time.Time { return now }))

	owner := uuid.New()
	view, err := mgr.CreateFleet(t.Context(), owner, "Transfer Fleet")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	fleetID := view.Fleet.ID

	// Add two members at the exact same joined_at; lower UUID must win owner transfer tie-breaker.
	u1, u2 := uuid.New(), uuid.New()
	if u2.String() < u1.String() {
		u1, u2 = u2, u1
	}
	now = base.Add(time.Minute)
	inv1, _ := mgr.CreateInvitation(t.Context(), owner)
	if _, err := mgr.RedeemInvitation(t.Context(), u1, inv1.InviteCode); err != nil {
		t.Fatalf("join u1: %v", err)
	}
	inv2, _ := mgr.CreateInvitation(t.Context(), owner)
	if _, err := mgr.RedeemInvitation(t.Context(), u2, inv2.InviteCode); err != nil {
		t.Fatalf("join u2: %v", err)
	}
	openInv, _ := mgr.CreateInvitation(t.Context(), owner)

	// Owner leaves -> u1 (lowest UUID at tied joined_at) becomes OWNER.
	now = base.Add(2 * time.Minute)
	if err := mgr.LeaveFleet(t.Context(), owner); err != nil {
		t.Fatalf("owner LeaveFleet: %v", err)
	}
	afterTransfer, err := mgr.GetCurrentFleet(t.Context(), u1)
	if err != nil {
		t.Fatalf("GetCurrentFleet u1: %v", err)
	}
	if afterTransfer.Fleet.OwnerUserID != u1 {
		t.Fatalf("owner_user_id = %v, want %v", afterTransfer.Fleet.OwnerUserID, u1)
	}
	for _, m := range afterTransfer.Members {
		if m.UserID == u1 && m.Role != fleet.RoleOwner {
			t.Fatalf("u1 role = %s, want OWNER", m.Role)
		}
		if m.UserID == u2 && m.Role != fleet.RoleMember {
			t.Fatalf("u2 role = %s, want MEMBER", m.Role)
		}
	}

	// Non-owner kick and owner self-kick checks.
	if err := mgr.KickMember(t.Context(), u2, u1); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("non-owner KickMember error = %v, want ErrOwnerRequired", err)
	}
	if err := mgr.KickMember(t.Context(), u1, u1); !errors.Is(err, fleet.ErrCannotKickSelf) {
		t.Fatalf("self KickMember error = %v, want ErrCannotKickSelf", err)
	}
	if err := mgr.KickMember(t.Context(), uuid.New(), u2); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("non-member KickMember error = %v, want ErrFleetNotFound", err)
	}
	if err := mgr.KickMember(t.Context(), u1, uuid.New()); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("missing target KickMember error = %v, want ErrFleetNotFound", err)
	}

	// Owner kicks u2.
	if err := mgr.KickMember(t.Context(), u1, u2); err != nil {
		t.Fatalf("KickMember u2: %v", err)
	}
	if _, err := mgr.GetCurrentFleet(t.Context(), u2); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("kicked member GetCurrentFleet error = %v, want ErrFleetNotFound", err)
	}

	// Last member (u1) leaves -> DISBANDED, ACTIVE goal -> FAILED, open invites revoked.
	disbandAt := base.Add(3 * time.Minute)
	now = disbandAt
	if err := mgr.LeaveFleet(t.Context(), u1); err != nil {
		t.Fatalf("last member LeaveFleet: %v", err)
	}

	var status string
	var disbandedAt time.Time
	if err := pool.QueryRow(context.Background(), `SELECT status, disbanded_at FROM fleets WHERE id = $1`, fleetID).Scan(&status, &disbandedAt); err != nil {
		t.Fatalf("read disbanded fleet: %v", err)
	}
	if status != fleet.StatusDisbanded || !disbandedAt.Equal(disbandAt) {
		t.Fatalf("fleet status=%s disbanded_at=%v, want DISBANDED/%v", status, disbandedAt, disbandAt)
	}

	var goalStatus string
	var resolvedAt time.Time
	if err := pool.QueryRow(context.Background(), `SELECT status, resolved_at FROM fleet_goals WHERE fleet_id = $1`, fleetID).Scan(&goalStatus, &resolvedAt); err != nil {
		t.Fatalf("read failed goal: %v", err)
	}
	if goalStatus != fleet.GoalStatusFailed || !resolvedAt.Equal(disbandAt) {
		t.Fatalf("goal status=%s resolved_at=%v, want FAILED/%v", goalStatus, resolvedAt, disbandAt)
	}

	// Open invitation must be revoked and fail uniformly.
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), openInv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("disbanded fleet invite redeem error = %v, want ErrInvitationInvalid", err)
	}

	// All post-disband member operations return ErrFleetNotFound.
	if _, err := mgr.GetCurrentFleet(t.Context(), u1); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("GetCurrentFleet after disband = %v, want ErrFleetNotFound", err)
	}
	if _, err := mgr.StartGoal(t.Context(), u1); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("StartGoal after disband = %v, want ErrFleetNotFound", err)
	}
	if _, err := mgr.CreateInvitation(t.Context(), u1); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("CreateInvitation after disband = %v, want ErrFleetNotFound", err)
	}
	if _, err := mgr.ListInvitations(t.Context(), u1); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("ListInvitations after disband = %v, want ErrFleetNotFound", err)
	}
	if err := mgr.RevokeInvitation(t.Context(), u1, openInv.ID); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("RevokeInvitation after disband = %v, want ErrFleetNotFound", err)
	}
	if err := mgr.LeaveFleet(t.Context(), u1); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("LeaveFleet after disband = %v, want ErrFleetNotFound", err)
	}
	if err := mgr.KickMember(t.Context(), u1, u2); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("KickMember after disband = %v, want ErrFleetNotFound", err)
	}
}

func TestFleetLifecycleIntegration_ConcurrentOwnerAndLastMemberLeave(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	mgr := newManager(pool, fleet.WithClock(fixedClock(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC))))

	owner := uuid.New()
	view, err := mgr.CreateFleet(t.Context(), owner, "Race Leave")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	inv, _ := mgr.CreateInvitation(t.Context(), owner)
	member := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), member, inv.InviteCode); err != nil {
		t.Fatalf("join member: %v", err)
	}

	// Gate owner's LeaveFleet commit while member calls LeaveFleet concurrently.
	gate := pgtest.NewCommitGate(pool, 1)
	gatedMgr := fleet.NewManager(
		database.New(pool),
		gate,
		func(tx pgx.Tx) fleet.Store { return database.New(tx) },
	)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- gatedMgr.LeaveFleet(t.Context(), owner)
	}()

	<-gate.Reached()

	wg.Add(1)
	go func() {
		defer wg.Done()
		errs <- mgr.LeaveFleet(t.Context(), member)
	}()

	time.Sleep(50 * time.Millisecond)
	gate.Release()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent leave error: %v", err)
		}
	}

	// Fleet must be cleanly DISBANDED with 0 members and FAILED goal (never ownerless).
	var status string
	var memberCount int
	if err := pool.QueryRow(context.Background(), `SELECT status FROM fleets WHERE id = $1`, view.Fleet.ID).Scan(&status); err != nil {
		t.Fatalf("read fleet: %v", err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM fleet_members WHERE fleet_id = $1`, view.Fleet.ID).Scan(&memberCount); err != nil {
		t.Fatalf("count members: %v", err)
	}
	if status != fleet.StatusDisbanded || memberCount != 0 {
		t.Fatalf("after concurrent leave: status=%s members=%d, want DISBANDED/0", status, memberCount)
	}
	var goalStatus string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM fleet_goals WHERE fleet_id = $1`, view.Fleet.ID).Scan(&goalStatus); err != nil {
		t.Fatalf("read goal: %v", err)
	}
	if goalStatus != fleet.GoalStatusFailed {
		t.Fatalf("goal status = %s, want FAILED", goalStatus)
	}
}

func TestFleetLifecycleIntegration_StartGoalAndSchemaConstraints(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := newManager(pool, fleet.WithClock(func() time.Time { return now }))

	owner := uuid.New()
	view, err := mgr.CreateFleet(t.Context(), owner, "Goal Fleet")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	inv, _ := mgr.CreateInvitation(t.Context(), owner)
	member := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), member, inv.InviteCode); err != nil {
		t.Fatalf("join member: %v", err)
	}

	// Non-owner cannot start goal; owner cannot start while one is ACTIVE.
	if _, err := mgr.StartGoal(t.Context(), member); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("member StartGoal error = %v, want ErrOwnerRequired", err)
	}
	if _, err := mgr.StartGoal(t.Context(), owner); !errors.Is(err, fleet.ErrGoalAlreadyActive) {
		t.Fatalf("active StartGoal error = %v, want ErrGoalAlreadyActive", err)
	}

	// Resolve current goal directly and verify owner can start next 7-day goal.
	now = base.Add(7 * 24 * time.Hour)
	if _, err := pool.Exec(context.Background(), `UPDATE fleet_goals SET status = 'FAILED', resolved_at = $2 WHERE id = $1`, view.ActiveGoal.ID, now); err != nil {
		t.Fatalf("resolve goal: %v", err)
	}
	next, err := mgr.StartGoal(t.Context(), owner)
	if err != nil {
		t.Fatalf("StartGoal after resolution: %v", err)
	}
	if next.Status != fleet.GoalStatusActive || !next.StartsAt.Equal(now) || !next.EndsAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("unexpected next goal: %+v", next)
	}

	// Verify DB-level unique constraints (fleet_goal_rewards and fleet_goal_contributions).
	rewardUser := uuid.New()
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_rewards (fleet_goal_id, user_id, materials_reward) VALUES ($1, $2, 25)`, view.ActiveGoal.ID, rewardUser)
	if err != nil {
		t.Fatalf("first reward insert: %v", err)
	}
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_rewards (fleet_goal_id, user_id, materials_reward) VALUES ($1, $2, 25)`, view.ActiveGoal.ID, rewardUser)
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 on duplicate fleet_goal_rewards, got: %v", err)
	}

	// Verify contribution uniqueness directly.
	evID := uuid.New()
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_contributions (fleet_goal_id, user_id, event_id) VALUES ($1, $2, $3)`, next.ID, owner, evID)
	if err != nil {
		t.Fatalf("first contribution insert: %v", err)
	}
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_contributions (fleet_goal_id, user_id, event_id) VALUES ($1, $2, $3)`, next.ID, owner, evID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 on duplicate fleet_goal_contributions, got: %v", err)
	}

	// Verify Fleet name constraint in DB rejects blank name.
	_, err = pool.Exec(context.Background(), `INSERT INTO fleets (name, owner_user_id) VALUES ('   ', $1)`, uuid.New())
	if !errors.As(err, &pgErr) || pgErr.Code != "23514" {
		t.Fatalf("expected 23514 check violation on blank fleet name, got: %v", err)
	}
	_ = fmt.Sprint(next.ID)
}
