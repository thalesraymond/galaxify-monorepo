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
