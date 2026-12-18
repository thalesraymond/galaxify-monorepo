# Ship Service Specification

This document defines the implementation details for the Ship Service (Phase 1). It is governed by the [Cross-Cutting Backend Concerns](./cross-cutting.md) for HTTP error envelopes, auth, event outbox, and event consumption.

## Domain Model

- **Ship**: `{ user_id (PK, UUID), hull_health (integer [0..100], default 100), materials_balance (integer, default 0), level (integer, default 1), revision (bigint >= 0, default 0), updated_at (timestamptz) }`
  - 1 row per user.
  - For Phase 1, `level` remains statically at 1 (upgrades are out of scope).

## Database Schema

Location: `apps/ship-service/sql/schema/`

Tables:
1. `ships`: Stores ship state for users.
2. `outbox` and `processed_events`: Managed per cross-cutting specs (the `outbox` table, sqlc queries, and drainer wiring live in this service; `processed_events` is per-service).

Required sqlc queries:
- `get_by_user`: Retrieve a ship by user ID.
- `add_materials`: Atomic update to add materials (`materials_balance = materials_balance + ?`).
- `apply_damage`: Atomic update to reduce hull health (`GREATEST(0, hull_health - ?)`).
- `repair`: Atomic update to deduct materials and restore hull. Takes `user_id`, `materials_to_deduct`, and `hull_to_restore` as parameters (calculated by Go, not SQL).

## HTTP API Surface

Auth: Required (Bearer token via cross-cutting middleware).

- `GET /ships/me`
  - Returns the authenticated user's ship state.
  - Returns 404 `SHIP_NOT_FOUND` if the ship row doesn't exist yet (race with `user.created` event consumption).
- `POST /ships/repair`
  - Parameter-less endpoint (empty body; the handler rejects a non-empty body).
  - Go calculates the repair: `deficit = 100 - hull_health`, `materials_to_use = min(deficit, materials_balance)` — see `repairAmounts` in [`internal/ship/manager.go`](../../apps/ship-service/internal/ship/manager.go).
  - Repair formula: 1 material restores `5 + rng(-2, +3)` hull points (uniform integer in [3, 8]), rolled **per material**. Total hull restored = sum of all rolls.
  - The SQL `repair` query receives `user_id`, `materials_to_deduct` (= materials_to_use), and `hull_to_restore` (= sum of rolls, clamped so hull doesn't exceed 100). Covered by `TestManagerRepair` in [`internal/ship/manager_test.go`](../../apps/ship-service/internal/ship/manager_test.go) and the empty-body check in [`internal/handler/ship.go`](../../apps/ship-service/internal/handler/ship.go).
  - Rejects with `SHIP_INSUFFICIENT_MATERIALS` (422) if balance is 0 and hull is not full.
  - Rejects with `SHIP_HULL_FULL` (422) if hull is already at 100.
  - Restores hull and deducts materials atomically.
  - Stages `ship.status_updated` in the outbox in the same transaction; actual broker publication happens later via the outbox drainer.

## Event Consumption

All consumers use `processed_events` for idempotency on `event_id` (the UUID from the event envelope, per cross-cutting spec §1).

Consumers that change existing Ship state stage `ship.status_updated` in the outbox in the same database transaction as the state change; the `user.created` initial provisioning below is the exception and stages no event.

- **`user.created`**:
  - Subscribes to `user.created` events on `galaxify.events`.
  - Action: Inserts a `ships` row (`level: 1`, `hull_health: 100`, `materials_balance: 0`).
  - Idempotent on `event_id` (using `processed_events`).
  - Does NOT stage `ship.status_updated` (initial state, no downstream consumers need it).
- **`daily.completed`**:
  - Subscribes to `daily.completed` events on `galaxify.events`.
  - Action: Atomic `add_materials(reward_materials)`.
  - Idempotent on `event_id` (using `processed_events`).
  - Stages `ship.status_updated` with the new materials balance.
- **`daily.missed`**:
  - Subscribes to `daily.missed` events on `galaxify.events`.
  - Action: Atomic `apply_damage(damage_amount)`.
  - Idempotent on `event_id` (using `processed_events`).
  - Stages `ship.status_updated` with the new hull health.

## Event Publication

Events are staged in the `outbox` table inside the domain transaction and later published to the `galaxify.events` exchange by the outbox drainer, using `pkg/events.Publisher`.

- **`ship.status_updated`**:
  - Staged whenever an existing Ship is updated, in the same transaction as the state write and atomic `revision = revision + 1`; delivered to the broker asynchronously.
  - Payload (version 2): `{ "version": 2, "user_id": "...", "hull_health": ..., "materials_balance": ..., "revision": ... }`

## Out of Scope (Phase 1)

- Ship upgrades/leveling logic (field exists in DB but is static)
- Multiple ships per user
- Equipment slots, fuel, customization, ship naming

## Ship snapshot revisions and cutover procedure (#324)

**Status: implemented (#324).**

[ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md) defines the
revision and cutover contract. Every successful existing-Ship write atomically
increments `revision` (`BIGINT >= 0`, failing on overflow) and stages a matching
version 2 `ship.status_updated` snapshot, including writes that leave values
unchanged. Rollbacks, rejections, and duplicate-event suppression do not advance
`revision`. New-Player provisioning remains `revision = 0` without a snapshot;
its first subsequent write emits `revision = 1`.

### Coordinated maintenance cutover (`ship-revision-cutover`)

The one-off operator command lives at
`apps/ship-service/cmd/ship-revision-cutover`:

1. **Pause all Ship writers**: Block state-changing HTTP traffic and pause all
   Ship domain-event consumers (`daily.completed`, `daily.missed`,
   `expedition.launched`, `expedition.completed`, `user.created`). Keep
   Expedition launches unavailable. Let in-flight transactions finish and stop
   old instances.
2. **Apply schema migrations**: Apply `apps/ship-service/sql/schema/005_ships_revision.sql`
   and `apps/expedition-service/sql/schema/006_ship_cache_revision.sql`.
   Existing Ships and cache rows start at `revision = 0`; existing cache values
   are retained until baseline application. Preserve queued RabbitMQ events and
   existing outbox rows (do not purge queues).
3. **Preflight (read-only)**: Run `ship-revision-cutover --dry-run` with both
   `--ship-db-url` and `--expedition-db-url` to inspect counts without mutating
   data.
4. **Start upgraded Expedition consumer and run cutover**: Start the upgraded
   `expedition-service` snapshot consumer (which applies v2 snapshots strictly by
   revision and acknowledges legacy v1 snapshots), then run:
   - `ship-revision-cutover --step=backfill` (atomically sets `revision = 1` on
     `revision = 0` Ships and stages matching v2 baselines in `outbox`; resumable
     on failure).
   - `ship-revision-cutover --step=drain` (drains `outbox` via the shared
     `events.OutboxDrainer` preserving `event_id`s; fails if any pending rows
     remain).
   - `ship-revision-cutover --step=verify` (verifies every authoritative Ship
     has `revision >= 1` and matching `revision`, `hull_health`, and
     `materials_balance` in `user_ship_state_cache`, and fails if any cache row
     is missing, mismatched, or orphaned).
   (Or `--step=all --verify-timeout=30s`.)
5. **Fix-forward rule**: Publication or verification failure leaves maintenance
   in place. Once version 2 publication is enabled, recover by fixing forward; do
   not restart old writers or revision-blind consumers.
6. **Reopen**: Only after `verify` passes, resume upgraded Ship writers and
   normal traffic so queued domain events (such as `daily.*`) process normally
   and emit `revision >= 2` snapshots.

## Approved follow-up: Ship progression, upgrades, and budgeted repair (#330)

**Status: approved contract, not implemented.** The delivered baseline above
remains in effect until #342 and #343 land.

[ADR-0023](../adr/0023-ship-progression-and-zero-hull-recovery.md) defines the
approved progression, budgeted repair, and zero-hull recovery contract:

- **Ship level & migration:** `ships.level` is constrained to `level ∈ [1..5]`
  (`CHECK (level BETWEEN 1 AND 5)`). Existing level-1 Ships require no
  retroactive materials or level adjustments.
- **`POST /ships/upgrade` (#343):**
  - Increases `level` strictly by `+1` via direct material spending (no XP).
  - Cost curve: `upgrade_cost(current_level) = 50 * 2^(current_level - 1)` for
    `level ∈ [1..4]` (`50`, `100`, `200`, `400` materials; `750` total to L5).
  - Rejects `level == 5` with `422 SHIP_MAX_LEVEL` and insufficient balance
    with `422 SHIP_INSUFFICIENT_MATERIALS`.
  - Allowed at `hull_health == 0`.
  - Atomically deducts materials, increments `level`, increments
    `ships.revision` (per ADR-0015), and stages `ship.status_updated` in the
    transactional outbox.
- **Budgeted `POST /ships/repair` (#342):**
  - Retains `[3..8]` (`5 + rng(-2, +3)`) randomized hull restoration per
    material.
  - Accepts either an empty body (`effective_budget = min(100 - hull_health,
    materials_balance)`) or JSON `{ "materials_budget": N }` (`N >= 1` → else
    `422 VALIDATION_FAILED` with `field_errors.materials_budget`;
    `N <= materials_balance` → else `422 SHIP_INSUFFICIENT_MATERIALS`).
  - Existing guards remain: `hull_health == 100` → `422 SHIP_HULL_FULL`;
    `materials_balance == 0` → `422 SHIP_INSUFFICIENT_MATERIALS`.
  - Rolls one material at a time up to `effective_budget`, clamping `hull` to
    `min(100, hull + roll)` and incrementing `materials_spent`. Stops
    immediately when `hull == 100`; unspent materials in the budget are not
    deducted, and no partial material refund is given on the final roll.
- **Zero-hull recovery:** `daily.completed` awards materials unconditionally at
  `hull_health == 0`, `ApplyDamage` floors at `0`, and `POST /ships/repair` and
  `POST /ships/upgrade` work normally from `0`. Consistent with #323,
  `ship-service` adds no new funding rejection reason for zero hull.
- **Event payload alignment (#323 & #324):** Include `level` (`int32`) in
  `ship.status_updated` (extending `version: 2` if #324 is not yet shipped, or
  `version: 3` if shipped after #324) and in `expedition.funding_confirmed`.
- **Non-goals:** No equipment slots/modules, no multiple Ships per Player, no
  XP/Player levels, no new currencies, and no free zero-hull bailout grants.

## Approved follow-up: Authoritative expedition funding & spending serialization (#323)

**Status: approved contract, not implemented.** The Phase 1 behavior above
remains the delivered baseline until #335 lands.

[ADR-0017](../adr/0017-expedition-funding-state-machine.md) defines the
approved Ship-side funding settlement and spending serialization contract:

- **Spending serialization:** `POST /ships/repair` and the `expedition.funding_requested` consumer must serialize per-Ship mutations (row-level lock / atomic conditional update on `ships`) so concurrent repairs and expedition funding cannot race or overdraw `materials_balance`.
- **Operation-level idempotency ledger (`expedition_funding_ledger`):**
  - Table keyed by `expedition_id PRIMARY KEY`: `(expedition_id, user_id, materials_invested, status IN ('CONFIRMED', 'REJECTED'), hull_health, materials_balance, created_at)`.
  - Written atomically in the same database transaction as the conditional debit/rejection, `processed_events` insert, and `outbox` staging.
  - Repeat deliveries for an already-settled `expedition_id` (including replays past `processed_events` 30-day retention or re-published requests) are safe idempotent no-ops and can never debit twice.
- **Single-step settlement (`expedition.funding_requested` v1):**
  - **Confirmed (`materials_balance >= materials_invested`):** Deducts `materials_invested` atomically, increments Ship `revision` once (per ADR-0015), inserts `expedition_funding_ledger` (`CONFIRMED`), and stages both `expedition.funding_confirmed` (v1, carrying authoritative `hull_health` and post-debit `materials_balance`) and `ship.status_updated` (v2) in `outbox` within the same transaction.
  - **Rejected (`materials_balance < materials_invested`):** Inserts `expedition_funding_ledger` (`REJECTED`) and stages `expedition.funding_rejected` (v1, `reason: "INSUFFICIENT_MATERIALS"`) in `outbox` within the same transaction, with **no** `ships` mutation, **no** Ship `revision` increment, and **no** `ship.status_updated` event (per ADR-0015).
- **Legacy cutover:** Any queued legacy `expedition.launched` v1 messages are drained before cutover (or accepted by `ship-service` as a legacy alias during rollout).

## Approved follow-up: Cooperative Fleet rewards & deleted-user tombstones (#333)

**Status: approved contract, not implemented.** The Phase 1 behavior above
remains the delivered baseline until `#354` lands.

[ADR-0024](../adr/0024-cooperative-fleet-goals-and-membership.md) defines the
approved `ship-service` schema additions and idempotent consumer contracts for
cooperative Fleet rewards:

- **Tables (`apps/ship-service/sql/schema/`):**
  - `fleet_reward_ledger`: `{ reward_id (UUID, PK), user_id (UUID), fleet_goal_id (UUID), materials_reward (integer), created_at (timestamptz) }`
  - `deleted_users`: `{ user_id (UUID, PK), deleted_at (timestamptz) }`
- **`fleet.reward_granted` (v1) consumer:**
  - Uses `events.NewIdempotentHandler` (`processed_events`) and inserts `reward_id` into `fleet_reward_ledger` in the same transaction as `AddMaterials` and `ship.status_updated` v2 ([ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md)).
  - Domain-keyed `fleet_reward_ledger` prevents duplicate material grants across retries, DLQ replays, and `processed_events` pruning beyond 30 days.
  - If `user_id` exists in `deleted_users`, `pgx.ErrNoRows` on `ships` is ack-skipped cleanly rather than treated as a `#325` retryable missing-Ship provisioning error.
- **`user.deleted` consumer:**
  - Idempotent (`processed_events`) consumer inserts `user_id` into `deleted_users` so late or in-flight `fleet.reward_granted` events for deleted accounts (see `expedition-service.md` Scenario C) ack-skip cleanly.
