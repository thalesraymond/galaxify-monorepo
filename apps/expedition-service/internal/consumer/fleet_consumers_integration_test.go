//go:build integration

package consumer_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/consumer"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/database"
	"github.com/thalesraymond/galaxify-monorepo/apps/expedition-service/internal/fleet"
	"github.com/thalesraymond/galaxify-monorepo/pkg/events"
	"github.com/thalesraymond/galaxify-monorepo/pkg/pgtest"
)

func marshalEnvelopeAt(t *testing.T, eventID uuid.UUID, eventType string, occurredAt time.Time, payload any) []byte {
	t.Helper()
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	envBytes, err := json.Marshal(events.Envelope{
		EventId:    eventID.String(),
		EventType:  eventType,
		OccurredAt: occurredAt,
		Version:    1,
		Payload:    rawPayload,
	})
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	return envBytes
}

func readGoalProgress(t *testing.T, pool *pgxpool.Pool, goalID uuid.UUID) (int32, string) {
	t.Helper()
	var progress int32
	var status string
	if err := pool.QueryRow(context.Background(), `SELECT current_progress, status FROM fleet_goals WHERE id = $1`, goalID).Scan(&progress, &status); err != nil {
		t.Fatalf("read goal %s: %v", goalID, err)
	}
	return progress, status
}

func countContributions(t *testing.T, pool *pgxpool.Pool, goalID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM fleet_goal_contributions WHERE fleet_goal_id = $1`, goalID).Scan(&n); err != nil {
		t.Fatalf("count contributions: %v", err)
	}
	return n
}

func TestDailyCompletedIntegration_BoundariesDedupAndDeparturePreservation(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	dcHandler := consumer.NewDailyCompletedHandler(pool, storeFactory)

	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := fleet.NewManager(
		database.New(pool),
		pool,
		func(tx pgx.Tx) fleet.Store { return database.New(tx) },
		fleet.WithClock(func() time.Time { return now }),
	)

	// Non-Fleet player completion is acked as a no-op.
	solo := uuid.New()
	soloEvent := uuid.New()
	if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, soloEvent, "daily.completed", base.Add(time.Hour), events.DailyCompleted{
		Version: 1, UserID: solo.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
	})); err != nil {
		t.Fatalf("solo completion: %v", err)
	}
	if countProcessedEvent(t, pool, soloEvent) != 1 {
		t.Fatal("solo completion must record processed_events")
	}

	// Create Fleet at base; goal window is [base, base+7d).
	owner := uuid.New()
	view, err := mgr.CreateFleet(t.Context(), owner, "Starlight")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	goalID := view.ActiveGoal.ID

	// Add member at base + 2h.
	joinAt := base.Add(2 * time.Hour)
	now = joinAt
	inv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation: %v", err)
	}
	member := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), member, inv.InviteCode); err != nil {
		t.Fatalf("RedeemInvitation: %v", err)
	}

	send := func(evID uuid.UUID, userID uuid.UUID, occurredAt time.Time) {
		t.Helper()
		if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, evID, "daily.completed", occurredAt, events.DailyCompleted{
			Version: 1, UserID: userID.String(), DailyID: uuid.New().String(), Difficulty: "MEDIUM", RewardMaterials: 10,
		})); err != nil {
			t.Fatalf("daily.completed %s at %v: %v", evID, occurredAt, err)
		}
	}

	// Pre-join event (member joined at base+2h, event at base+1h) -> ignored.
	send(uuid.New(), member, joinAt.Add(-time.Hour))
	// Exact ends_at boundary (exclusive) -> ignored.
	send(uuid.New(), owner, view.ActiveGoal.EndsAt)
	// Post-ends_at -> ignored.
	send(uuid.New(), owner, view.ActiveGoal.EndsAt.Add(time.Minute))
	// Pre-starts_at -> ignored.
	send(uuid.New(), owner, view.ActiveGoal.StartsAt.Add(-time.Second))

	if prog, _ := readGoalProgress(t, pool, goalID); prog != 0 {
		t.Fatalf("expected 0 progress from out-of-window/pre-join events, got %d", prog)
	}

	// Exact starts_at boundary (owner) -> counted (1).
	ownerEv := uuid.New()
	send(ownerEv, owner, view.ActiveGoal.StartsAt)
	// Exact joined_at boundary (member) -> counted (2).
	memberEv := uuid.New()
	send(memberEv, member, joinAt)

	if prog, _ := readGoalProgress(t, pool, goalID); prog != 2 {
		t.Fatalf("expected progress 2, got %d", prog)
	}

	// Duplicate event_id via processed_events -> ignored.
	send(memberEv, member, joinAt)
	if prog, _ := readGoalProgress(t, pool, goalID); prog != 2 {
		t.Fatalf("expected progress 2 after processed_events dup, got %d", prog)
	}

	// Prune processed_events (simulating >30d retention) and replay memberEv -> ON CONFLICT DO NOTHING prevents inflation.
	if _, err := pool.Exec(context.Background(), `DELETE FROM processed_events WHERE event_id = $1`, memberEv); err != nil {
		t.Fatalf("prune processed_events: %v", err)
	}
	send(memberEv, member, joinAt)
	if prog, _ := readGoalProgress(t, pool, goalID); prog != 2 {
		t.Fatalf("expected progress 2 after pruned replay, got %d", prog)
	}
	if n := countContributions(t, pool, goalID); n != 2 {
		t.Fatalf("expected 2 contribution rows, got %d", n)
	}

	// Member leaves mid-goal -> progress MUST be preserved at 2.
	if err := mgr.LeaveFleet(t.Context(), member); err != nil {
		t.Fatalf("member LeaveFleet: %v", err)
	}
	if prog, _ := readGoalProgress(t, pool, goalID); prog != 2 {
		t.Fatalf("expected progress preserved at 2 after departure, got %d", prog)
	}

	// Second member contributes, then is kicked by owner -> progress MUST be preserved at 3.
	invKick, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation kick: %v", err)
	}
	kickedMember := uuid.New()
	if _, err := mgr.RedeemInvitation(t.Context(), kickedMember, invKick.InviteCode); err != nil {
		t.Fatalf("RedeemInvitation kick: %v", err)
	}
	send(uuid.New(), kickedMember, joinAt.Add(30*time.Minute))
	if prog, _ := readGoalProgress(t, pool, goalID); prog != 3 {
		t.Fatalf("expected progress 3 before kick, got %d", prog)
	}
	if err := mgr.KickMember(t.Context(), owner, kickedMember); err != nil {
		t.Fatalf("KickMember: %v", err)
	}
	if prog, _ := readGoalProgress(t, pool, goalID); prog != 3 {
		t.Fatalf("expected progress preserved at 3 after kick, got %d", prog)
	}

	// Verify #346 non-goal: reaching target_progress (15) does NOT auto-complete or create reward rows (#354).
	for i := 0; i < 13; i++ {
		send(uuid.New(), owner, base.Add(time.Duration(3+i)*time.Hour))
	}
	prog, status := readGoalProgress(t, pool, goalID)
	if prog != 16 || status != fleet.GoalStatusActive {
		t.Fatalf("expected progress=16 status=ACTIVE (no auto-complete in #346), got %d/%s", prog, status)
	}
	var rewardRows int
	if err := pool.QueryRow(context.Background(), `SELECT COUNT(*) FROM fleet_goal_rewards WHERE fleet_goal_id = $1`, goalID).Scan(&rewardRows); err != nil {
		t.Fatalf("count rewards: %v", err)
	}
	if rewardRows != 0 {
		t.Fatalf("expected 0 fleet_goal_rewards rows in #346, got %d", rewardRows)
	}

	// Owner leaves as last member -> disbands Fleet and transitions goal to FAILED.
	// Late daily.completed arriving after FAILED must be acked cleanly without changing progress.
	if err := mgr.LeaveFleet(t.Context(), owner); err != nil {
		t.Fatalf("owner LeaveFleet disband: %v", err)
	}
	send(uuid.New(), owner, base.Add(20*time.Hour))
	progAfterFail, statusAfterFail := readGoalProgress(t, pool, goalID)
	if progAfterFail != 16 || statusAfterFail != fleet.GoalStatusFailed {
		t.Fatalf("expected progress=16 status=FAILED after late event post-disband, got %d/%s", progAfterFail, statusAfterFail)
	}
}

func TestDailyCompletedIntegration_CrossFleetSwitchNoDoubleCounting(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	dcHandler := consumer.NewDailyCompletedHandler(pool, storeFactory)

	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := fleet.NewManager(
		database.New(pool),
		pool,
		func(tx pgx.Tx) fleet.Store { return database.New(tx) },
		fleet.WithClock(func() time.Time { return now }),
	)

	owner1, owner2, traveler := uuid.New(), uuid.New(), uuid.New()
	f1, err := mgr.CreateFleet(t.Context(), owner1, "Fleet One")
	if err != nil {
		t.Fatalf("CreateFleet One: %v", err)
	}
	f2, err := mgr.CreateFleet(t.Context(), owner2, "Fleet Two")
	if err != nil {
		t.Fatalf("CreateFleet Two: %v", err)
	}

	// Traveler joins Fleet One at base.
	inv1, err := mgr.CreateInvitation(t.Context(), owner1)
	if err != nil {
		t.Fatalf("CreateInvitation Fleet One: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), traveler, inv1.InviteCode); err != nil {
		t.Fatalf("join Fleet One: %v", err)
	}

	// Completion E1 occurs at base+1h while in Fleet One (credited to Fleet One).
	e1 := uuid.New()
	e1At := base.Add(time.Hour)
	if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, e1, "daily.completed", e1At, events.DailyCompleted{
		Version: 1, UserID: traveler.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
	})); err != nil {
		t.Fatalf("E1 in Fleet One: %v", err)
	}

	// Delayed event E2 occurred at base+2h while in Fleet One, has NOT arrived yet.
	e2 := uuid.New()
	e2At := base.Add(2 * time.Hour)

	// Traveler leaves Fleet One at base+3h and joins Fleet Two at base+4h.
	now = base.Add(3 * time.Hour)
	if err := mgr.LeaveFleet(t.Context(), traveler); err != nil {
		t.Fatalf("leave Fleet One: %v", err)
	}
	now = base.Add(4 * time.Hour)
	inv2, err := mgr.CreateInvitation(t.Context(), owner2)
	if err != nil {
		t.Fatalf("CreateInvitation Fleet Two: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), traveler, inv2.InviteCode); err != nil {
		t.Fatalf("join Fleet Two: %v", err)
	}

	// Now delayed E2 (occurred at base+2h < joined_at base+4h) arrives -> must NOT count for Fleet Two!
	if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, e2, "daily.completed", e2At, events.DailyCompleted{
		Version: 1, UserID: traveler.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
	})); err != nil {
		t.Fatalf("delayed E2: %v", err)
	}

	// Simulate processed_events pruning and replay E1 -> must NOT double-count into Fleet Two!
	if _, err := pool.Exec(context.Background(), `DELETE FROM processed_events WHERE event_id = $1`, e1); err != nil {
		t.Fatalf("prune E1: %v", err)
	}
	if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, e1, "daily.completed", e1At, events.DailyCompleted{
		Version: 1, UserID: traveler.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
	})); err != nil {
		t.Fatalf("replay E1 after switch: %v", err)
	}

	// New completion E3 at base+5h while in Fleet Two -> counts once for Fleet Two.
	e3 := uuid.New()
	if err := dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, e3, "daily.completed", base.Add(5*time.Hour), events.DailyCompleted{
		Version: 1, UserID: traveler.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
	})); err != nil {
		t.Fatalf("E3 in Fleet Two: %v", err)
	}

	f1Prog, _ := readGoalProgress(t, pool, f1.ActiveGoal.ID)
	f2Prog, _ := readGoalProgress(t, pool, f2.ActiveGoal.ID)
	if f1Prog != 1 {
		t.Fatalf("Fleet One progress = %d, want 1", f1Prog)
	}
	if f2Prog != 1 {
		t.Fatalf("Fleet Two progress = %d, want 1 (no cross-Fleet double counting)", f2Prog)
	}
}

func TestUserDeletedIntegration_CacheTransferDisbandAndRace(t *testing.T) {
	pool := pgtest.New(t, expeditionSchemaDir)
	storeFactory := func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) }
	delHandler := consumer.NewUserDeletedHandler(pool, storeFactory)
	seedHandler := consumer.NewUserCreatedHandler(pool, storeFactory)
	dcHandler := consumer.NewDailyCompletedHandler(pool, storeFactory)

	seedUser := func(id uuid.UUID) {
		t.Helper()
		if err := seedHandler(t.Context(), "user.created", marshalEnvelopeAt(t, uuid.New(), "user.created", time.Now().UTC(), events.UserCreated{
			Version: 1, UserID: id.String(),
		})); err != nil {
			t.Fatalf("seed user %s: %v", id, err)
		}
	}

	// 1. Non-Fleet user deletion removes ship cache and is idempotent.
	solo := uuid.New()
	seedUser(solo)
	delSoloEv := uuid.New()
	if err := delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, delSoloEv, "user.deleted", time.Now().UTC(), events.UserDeleted{
		Version: 1, UserID: solo.String(),
	})); err != nil {
		t.Fatalf("delete solo user: %v", err)
	}
	if _, ok := readCacheRow(t, pool, solo); ok {
		t.Fatal("expected solo ship cache deleted")
	}
	// Duplicate delivery is a clean no-op.
	if err := delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, delSoloEv, "user.deleted", time.Now().UTC(), events.UserDeleted{
		Version: 1, UserID: solo.String(),
	})); err != nil {
		t.Fatalf("duplicate delete solo user: %v", err)
	}

	// 2. Owner deletion transfers ownership to longest-tenured remaining member;
	//    last member deletion disbands Fleet, fails active goal, revokes invites, deletes cache.
	base := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	now := base
	mgr := fleet.NewManager(
		database.New(pool),
		pool,
		func(tx pgx.Tx) fleet.Store { return database.New(tx) },
		fleet.WithClock(func() time.Time { return now }),
	)

	owner, oldest, newest, noCacheMember := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	seedUser(owner)
	seedUser(oldest)
	seedUser(newest)
	// Intentionally do NOT seed user_ship_state_cache for noCacheMember.

	view, err := mgr.CreateFleet(t.Context(), owner, "Doomed Fleet")
	if err != nil {
		t.Fatalf("CreateFleet: %v", err)
	}
	inv1, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation 1: %v", err)
	}
	now = base.Add(time.Minute)
	if _, err := mgr.RedeemInvitation(t.Context(), oldest, inv1.InviteCode); err != nil {
		t.Fatalf("join oldest: %v", err)
	}
	inv2, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation 2: %v", err)
	}
	now = base.Add(2 * time.Minute)
	if _, err := mgr.RedeemInvitation(t.Context(), newest, inv2.InviteCode); err != nil {
		t.Fatalf("join newest: %v", err)
	}
	inv3, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation 3: %v", err)
	}
	if _, err := mgr.RedeemInvitation(t.Context(), noCacheMember, inv3.InviteCode); err != nil {
		t.Fatalf("join noCacheMember: %v", err)
	}
	openInv, err := mgr.CreateInvitation(t.Context(), owner)
	if err != nil {
		t.Fatalf("CreateInvitation open: %v", err)
	}

	// Delete Fleet member who has no user_ship_state_cache row -> removes cleanly without error.
	if err := delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, uuid.New(), "user.deleted", base.Add(2*time.Minute+30*time.Second), events.UserDeleted{
		Version: 1, UserID: noCacheMember.String(),
	})); err != nil {
		t.Fatalf("delete member without ship cache: %v", err)
	}
	if _, err := mgr.GetCurrentFleet(t.Context(), noCacheMember); !errors.Is(err, fleet.ErrFleetNotFound) {
		t.Fatalf("expected noCacheMember removed from fleet, got %v", err)
	}

	// Delete owner -> oldest becomes OWNER, owner's ship cache removed.
	if err := delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, uuid.New(), "user.deleted", base.Add(3*time.Minute), events.UserDeleted{
		Version: 1, UserID: owner.String(),
	})); err != nil {
		t.Fatalf("delete owner: %v", err)
	}
	if _, ok := readCacheRow(t, pool, owner); ok {
		t.Fatal("expected owner ship cache deleted")
	}
	after, err := mgr.GetCurrentFleet(t.Context(), oldest)
	if err != nil || after.Fleet.OwnerUserID != oldest {
		t.Fatalf("expected oldest to become owner, got %+v err=%v", after.Fleet, err)
	}

	// Race daily.completed and user.deleted for newest member.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	start := make(chan struct{})
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		errs <- dcHandler(t.Context(), "daily.completed", marshalEnvelopeAt(t, uuid.New(), "daily.completed", base.Add(4*time.Minute), events.DailyCompleted{
			Version: 1, UserID: newest.String(), DailyID: uuid.New().String(), Difficulty: "EASY", RewardMaterials: 5,
		}))
	}()
	go func() {
		defer wg.Done()
		<-start
		errs <- delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, uuid.New(), "user.deleted", base.Add(4*time.Minute), events.UserDeleted{
			Version: 1, UserID: newest.String(),
		}))
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent daily.completed / user.deleted error: %v", err)
		}
	}
	if _, ok := readCacheRow(t, pool, newest); ok {
		t.Fatal("expected newest ship cache deleted")
	}
	// Contribution is either 0 (deleted first) or 1 (completed first, preserved).
	raceProg, _ := readGoalProgress(t, pool, view.ActiveGoal.ID)
	if raceProg != 0 && raceProg != 1 {
		t.Fatalf("unexpected progress after race: %d (want 0 or 1)", raceProg)
	}

	// Delete final remaining member (oldest) -> DISBANDED, goal FAILED, open invite revoked.
	if err := delHandler(t.Context(), "user.deleted", marshalEnvelopeAt(t, uuid.New(), "user.deleted", base.Add(5*time.Minute), events.UserDeleted{
		Version: 1, UserID: oldest.String(),
	})); err != nil {
		t.Fatalf("delete final member: %v", err)
	}
	var fleetStatus, goalStatus string
	if err := pool.QueryRow(context.Background(), `SELECT status FROM fleets WHERE id = $1`, view.Fleet.ID).Scan(&fleetStatus); err != nil {
		t.Fatalf("read fleet status: %v", err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT status FROM fleet_goals WHERE id = $1`, view.ActiveGoal.ID).Scan(&goalStatus); err != nil {
		t.Fatalf("read goal status: %v", err)
	}
	if fleetStatus != fleet.StatusDisbanded || goalStatus != fleet.GoalStatusFailed {
		t.Fatalf("final delete: fleet=%s goal=%s, want DISBANDED/FAILED", fleetStatus, goalStatus)
	}
	if _, ok := readCacheRow(t, pool, oldest); ok {
		t.Fatal("expected oldest ship cache deleted")
	}
	if _, err := mgr.RedeemInvitation(t.Context(), uuid.New(), openInv.InviteCode); !errors.Is(err, fleet.ErrInvitationInvalid) {
		t.Fatalf("expected open invite revoked on disband, got %v", err)
	}
	// Progress preserved even when goal transitioned to FAILED on disband.
	finalProg, _ := readGoalProgress(t, pool, view.ActiveGoal.ID)
	if finalProg != raceProg {
		t.Fatalf("progress changed on disband: got %d want %d", finalProg, raceProg)
	}
}
