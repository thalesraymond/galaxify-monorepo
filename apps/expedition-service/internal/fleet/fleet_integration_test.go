//go:build integration

package fleet_test

import (
	"context"
	"errors"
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
	// Exact expires_at == now boundary must reject uniformly (and RevokeInvitation must reject too).
	now = expInv.ExpiresAt
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), expInv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("exact expiry boundary redeem error = %v, want ErrInvitationInvalid", err)
	}
	if err := mgr.RevokeInvitation(t.Context(), owner, expInv.ID); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("revoke expired invitation error = %v, want ErrInvitationInvalid", err)
	}
	var expUnburned bool
	if err := pool.QueryRow(context.Background(), `SELECT revoked_at IS NULL AND used_at IS NULL FROM fleet_invitations WHERE id = $1`, expInv.ID).Scan(&expUnburned); err != nil {
		t.Fatalf("check expired invitation row: %v", err)
	}
	if !expUnburned {
		t.Fatal("failed redeem/revoke on expired invitation must leave revoked_at and used_at NULL")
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
	inv1, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation u1: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), u1, inv1.InviteCode); err != nil {
		t.Fatalf("join u1: %v", err)
	}
	inv2, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation u2: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), u2, inv2.InviteCode); err != nil {
		t.Fatalf("join u2: %v", err)
	}
	openInv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation open: %v", err)
	}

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
	inv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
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

	// Wait deterministically for the second transaction to block on the fleets row lock.
	waitDeadline := time.Now().Add(2 * time.Second)
	locked := false
	for time.Now().Before(waitDeadline) {
		var waiting int
		if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND state = 'active'`).Scan(&waiting); err != nil {
			t.Fatalf("check lock wait: %v", err)
		}
		if waiting > 0 {
			locked = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !locked {
		t.Fatal("timed out waiting for second LeaveFleet to block on fleets row lock")
	}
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
	inv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	member := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), member, inv.InviteCode); err != nil {
		t.Fatalf("join member: %v", err)
	}

	// Record contribution via Manager.RecordDailyContribution and verify FleetView ContributionCount.
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin contribution tx: %v", err)
	}
	contribRes, err := mgr.RecordDailyContribution(t.Context(), tx, owner, uuid.New(), base.Add(time.Hour))
	if err != nil {
		_ = tx.Rollback(t.Context())
		t.Fatalf("Manager.RecordDailyContribution: %v", err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatalf("commit contribution tx: %v", err)
	}
	if !contribRes.Recorded || contribRes.CurrentProgress != 1 {
		t.Fatalf("unexpected contribution result: %+v", contribRes)
	}
	currentView, err := mgr.GetCurrentFleet(t.Context(), owner)
	if err != nil {
		t.Fatalf("GetCurrentFleet: %v", err)
	}
	if len(currentView.Members) != 2 {
		t.Fatalf("expected 2 members in FleetView, got %d", len(currentView.Members))
	}
	for _, m := range currentView.Members {
		if m.UserID == owner && m.ContributionCount != 1 {
			t.Fatalf("owner ContributionCount = %d, want 1", m.ContributionCount)
		}
		if m.UserID == member && m.ContributionCount != 0 {
			t.Fatalf("member ContributionCount = %d, want 0", m.ContributionCount)
		}
	}

	// Exercise Manager.HandleUserDeleted directly for member departure.
	delTx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatalf("begin delete tx: %v", err)
	}
	if err := mgr.HandleUserDeleted(t.Context(), delTx, member); err != nil {
		_ = delTx.Rollback(t.Context())
		t.Fatalf("Manager.HandleUserDeleted: %v", err)
	}
	if err := delTx.Commit(t.Context()); err != nil {
		t.Fatalf("commit delete tx: %v", err)
	}
	if _, err := mgr.GetCurrentFleet(t.Context(), member); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("deleted member GetCurrentFleet = %v, want ErrFleetNotFound", err)
	}

	// Re-join a second member to verify non-owner StartGoal rejection.
	inv2, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation 2: %v", err)
	}
	member2 := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), member2, inv2.InviteCode); err != nil {
		t.Fatalf("join member2: %v", err)
	}

	// Non-owner cannot start goal; owner cannot start while one is ACTIVE.
	if _, err := mgr.StartGoal(t.Context(), member2); !errors.Is(err, fleet.ErrOwnerRequired) {
		t.Fatalf("member StartGoal error = %v, want ErrOwnerRequired", err)
	}
	if _, err := mgr.StartGoal(t.Context(), owner); !errors.Is(err, fleet.ErrGoalAlreadyActive) {
		t.Fatalf("active StartGoal error = %v, want ErrGoalAlreadyActive", err)
	}

	// Resolve current goal as FAILED and verify owner can start next 7-day goal.
	now = base.Add(7 * 24 * time.Hour)
	if _, err := pool.Exec(context.Background(), `UPDATE fleet_goals SET status = 'FAILED', resolved_at = $2 WHERE id = $1`, view.ActiveGoal.ID, now); err != nil {
		t.Fatalf("resolve goal FAILED: %v", err)
	}
	next, err := mgr.StartGoal(t.Context(), owner)
	if err != nil {
		t.Fatalf("StartGoal after FAILED: %v", err)
	}
	if next.Status != fleet.GoalStatusActive || !next.StartsAt.Equal(now) || !next.EndsAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("unexpected next goal: %+v", next)
	}

	// Resolve second goal as COMPLETED and verify owner can start next 7-day goal.
	now = now.Add(7 * 24 * time.Hour)
	if _, err := pool.Exec(context.Background(), `UPDATE fleet_goals SET status = 'COMPLETED', resolved_at = $2 WHERE id = $1`, next.ID, now); err != nil {
		t.Fatalf("resolve goal COMPLETED: %v", err)
	}
	third, err := mgr.StartGoal(t.Context(), owner)
	if err != nil {
		t.Fatalf("StartGoal after COMPLETED: %v", err)
	}
	if third.Status != fleet.GoalStatusActive || !third.StartsAt.Equal(now) || !third.EndsAt.Equal(now.Add(7*24*time.Hour)) {
		t.Fatalf("unexpected third goal: %+v", third)
	}

	// Verify DB-level unique constraints (fleet_goal_rewards, fleet_goal_contributions, one owner).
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

	evID := uuid.New()
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_contributions (fleet_goal_id, user_id, event_id) VALUES ($1, $2, $3)`, third.ID, owner, evID)
	if err != nil {
		t.Fatalf("first contribution insert: %v", err)
	}
	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_goal_contributions (fleet_goal_id, user_id, event_id) VALUES ($1, $2, $3)`, third.ID, owner, evID)
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 on duplicate fleet_goal_contributions, got: %v", err)
	}

	_, err = pool.Exec(context.Background(), `INSERT INTO fleet_members (fleet_id, user_id, role) VALUES ($1, $2, 'OWNER')`, view.Fleet.ID, uuid.New())
	if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
		t.Fatalf("expected 23505 on second OWNER in fleet, got: %v", err)
	}

	// Verify DB CHECK constraints.
	checkViolations := []struct {
		name string
		sql  string
		args []any
	}{
		{
			name: "blank fleet name",
			sql:  `INSERT INTO fleets (name, owner_user_id) VALUES ('   ', $1)`,
			args: []any{uuid.New()},
		},
		{
			name: "max_members out of range",
			sql:  `INSERT INTO fleets (name, owner_user_id, max_members) VALUES ('TooBig', $1, 6)`,
			args: []any{uuid.New()},
		},
		{
			name: "DISBANDED without disbanded_at",
			sql:  `INSERT INTO fleets (name, owner_user_id, status) VALUES ('BadStatus', $1, 'DISBANDED')`,
			args: []any{uuid.New()},
		},
		{
			name: "invitation used_at without used_by",
			sql:  `INSERT INTO fleet_invitations (fleet_id, invite_code, created_by, expires_at, used_at) VALUES ($1, 'bad-used', $2, $3, $4)`,
			args: []any{view.Fleet.ID, owner, now.Add(time.Hour), now},
		},
		{
			name: "goal ends_at <= starts_at",
			sql:  `INSERT INTO fleet_goals (fleet_id, starts_at, ends_at) VALUES ($1, $2, $2)`,
			args: []any{view.Fleet.ID, now},
		},
		{
			name: "goal ACTIVE with resolved_at",
			sql:  `INSERT INTO fleet_goals (fleet_id, status, starts_at, ends_at, resolved_at) VALUES ($1, 'ACTIVE', $2, $3, $2)`,
			args: []any{view.Fleet.ID, now, now.Add(time.Hour)},
		},
	}
	for _, tc := range checkViolations {
		t.Run(tc.name, func(t *testing.T) {
			_, err := pool.Exec(context.Background(), tc.sql, tc.args...)
			var checkErr *pgconn.PgError
			if !errors.As(err, &checkErr) || checkErr.Code != "23514" {
				t.Fatalf("%s: expected 23514 check violation, got: %v", tc.name, err)
			}
		})
	}
}
