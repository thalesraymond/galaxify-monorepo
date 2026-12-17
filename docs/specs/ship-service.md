# Ship Service Specification

This document defines the implementation details for the Ship Service (Phase 1). It is governed by the [Cross-Cutting Backend Concerns](./cross-cutting.md) for HTTP error envelopes, auth, event outbox, and event consumption.

## Domain Model

- **Ship**: `{ user_id (PK, UUID), hull_health (integer [0..100], default 100), materials_balance (integer, default 0), level (integer, default 1), updated_at (timestamptz) }`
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
  - Staged whenever hull or materials change on an existing Ship, in the same transaction as the state write; delivered to the broker asynchronously.
  - Payload: `{ "version": 1, "user_id": "...", "hull_health": ..., "materials_balance": ... }`

## Out of Scope (Phase 1)

- Ship upgrades/leveling logic (field exists in DB but is static)
- Multiple ships per user
- Equipment slots, fuel, customization, ship naming

## Approved follow-up: Ship snapshot revisions (#324)

**Status: approved contract, not implemented.** The Phase 1 behavior above
remains the delivered baseline until #324 lands.

[ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md) defines the
approved revision and cutover contract. Every successful existing-Ship write
atomically advances its revision and stages a matching version 2 snapshot,
including writes that leave values unchanged. Rollbacks and duplicate-event
suppression do not advance it. New-Player provisioning remains revision 0
without a snapshot; its first subsequent write emits revision 1.

Existing Ships require a resumable authoritative revision 1 baseline backfill
and explicit shared-outbox publication during maintenance. Normal Ship
writers remain paused until Expedition baseline application is verified.
The one-off maintenance command is included in #324; the general scheduled
relay and funding serialization remain separate work.

## Approved follow-up: Ship progression, upgrades, and budgeted repair (#330)

**Status: approved contract, not implemented.** The Phase 1 behavior above
remains the delivered baseline until #342 and #343 land.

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
