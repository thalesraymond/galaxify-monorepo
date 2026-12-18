\# Expedition Service Specification

This document defines the implementation details for the Expedition Service (Phase 1). It is governed by the [Cross-Cutting Backend Concerns](./cross-cutting.md) for HTTP error envelopes, auth, event outbox, and event consumption.

## Domain Model

- **Expedition**: `{ id (UUID), user_id (UUID), materials_invested (integer), success_chance (float [0..1]), resolve_at (timestamptz), status (IN_FLIGHT | RESOLVED | FAILED), created_at (timestamptz), resolved_at (timestamptz) }`
- **ExpeditionResult**: `{ id (UUID), expedition_id (UUID), outcome (SUCCESS | FAILURE), reward_summary (JSONB), created_at (timestamptz) }`
- **UserShipStateCache**: `{ user_id (UUID, PK), hull_health (integer), materials_balance (integer), revision (bigint >= 0, default 0), updated_at (timestamptz) }`

## Database Schema

Location: `apps/expedition-service/sql/schema/`

Tables:
1. `expeditions`: Stores expedition state.
2. `expedition_results`: Stores the outcome and reward summary for resolved expeditions.
3. `user_ship_state_cache`: Read-only mirror of the user's ship state (hull health and materials balance), updated by `ship.status_updated` events.
4. `outbox` and `processed_events`: Managed per cross-cutting specs.

Required sqlc queries:
- `insert_expedition`: Insert a new expedition.
- `get_by_id`: Retrieve an expedition by ID.
- `get_current_by_user`: Retrieve the user's currently-active expedition (status = 'IN_FLIGHT').
- `list_by_user`: List the user's expeditions (paginated, ordered by created_at DESC).
- `get_last_resolve_at`: Retrieve the `resolve_at` of the user's most recent expedition (for one-per-week enforcement).
- `upsert_ship_cache`: Upsert into `user_ship_state_cache`.
- `get_ship_cache`: Retrieve the user's cached ship state.
- `insert_expedition_result`: Insert an expedition result.

## HTTP API Surface

Auth: Required (Bearer token via cross-cutting middleware).

- `POST /expeditions/launch`
  - Request: `{ "materials_invested": 10 }`
  - Validates: `materials_invested > 0`, `materials_invested <= materials_balance` (from cache).
  - Checks one-per-week rule: rejects if user has an `IN_FLIGHT` expedition OR if the user's last expedition has `resolve_at < now() - 7 days`.
  - Computes success chance: `(materials_invested / (materials_invested + 10)) * (hull_health / 100)`.
  - Computes resolve time: `resolve_at = now() + 7 days + random_jitter` (jitter: ±12 hours).
  - Inserts expedition with status `IN_FLIGHT`.
  - Publishes `expedition.launched` event to `galaxify.events` (via outbox).
  - Returns 201 with the expedition details.
  - Errors: `EXPEDITION_ALREADY_ACTIVE` (409), `EXPEDITION_COOLDOWN` (422), `EXPEDITION_INSUFFICIENT_MATERIALS` (422), `VALIDATION_FAILED` (422), `EXPEDITION_SHIP_STATE_NOT_READY` (503).

- `GET /expeditions/current`
  - Returns the user's currently-active expedition (if any).
  - Returns 404 `EXPEDITION_NOT_FOUND` if no active expedition.

- `GET /expeditions/{id}`
  - Returns a single expedition + result (when resolved).
  - Returns 404 `EXPEDITION_NOT_FOUND` if not found.

- `GET /expeditions`
  - Returns the user's expedition history (paginated, ordered by created_at DESC).
  - Query params: `limit` (default 20, max 100), `offset` (default 0).

## Event Consumption

All consumers use `processed_events` for idempotency on `event_id` (the UUID from the event envelope, per cross-cutting spec §1).

- **`ship.status_updated`**:
  - Subscribes to `ship.status_updated` events on `galaxify.events`.
  - Action: For version 2 payloads, validates identity, bounds, and positive `revision`, then inserts a missing `user_ship_state_cache` row or updates an existing row only when `user_ship_state_cache.revision < EXCLUDED.revision`. Lower or equal revisions are successful no-ops (leaving `updated_at` untouched). Legacy version 1 payloads are acknowledged without mutating the cache; unsupported versions and invalid v2 payloads fail and route to DLQ.
  - Idempotent on `event_id`.

- **`user.created`**:
  - Subscribes to `user.created` events on `galaxify.events`.
  - Action: Seeds `user_ship_state_cache` with `hull_health = 100, materials_balance = 0`.
  - Idempotent on `event_id`.

## Event Publication

Events published via the outbox pattern to the `galaxify.events` exchange.

- **`expedition.launched`**:
  - Published by `POST /expeditions/launch` after inserting the expedition row.
  - Payload: `{ "version": 1, "user_id": "...", "expedition_id": "...", "materials_invested": 10, "success_chance": 0.5, "resolve_at": "2026-09-09T12:00:00Z" }`
  - Consumers: Ship Service (deducts materials from `ships` table).

- **`expedition.completed`**:
  - Published by the expedition worker after resolving the expedition.
  - Payload: `{ "version": 1, "user_id": "...", "expedition_id": "...", "outcome": "SUCCESS", "materials_reward": 20 }`
  - Consumers: Ship Service (adds materials reward to `ships` table if success).

## Async Worker

Location: `workers/expedition-worker/`

Cron-style worker that polls the DB periodically (every 5 minutes) for `IN_FLIGHT` expeditions where `resolve_at < now()`.

Worker flow:
1. Query: `SELECT * FROM expeditions WHERE status = 'IN_FLIGHT' AND resolve_at < now() LIMIT 100`.
2. For each expedition:
   a. Roll the dice: `success = random() < success_chance`.
   b. Compute reward: if success, `materials_reward = materials_invested * (2.0 + random(-0.5, +0.5))` (uniform float in [1.5, 2.5], average 2.0x). If failure, `materials_reward = 0`.
   c. Update expedition status: `UPDATE expeditions SET status = 'RESOLVED' | 'FAILED', resolved_at = now() WHERE id = $1`.
   d. Insert expedition result: `INSERT INTO expedition_results (expedition_id, outcome, reward_summary)`.
   e. Publish `expedition.completed` event to `galaxify.events`.
3. On startup, scan for all `IN_FLIGHT` expeditions whose `resolve_at < now()` and process them (robust to restarts).

## Success Formula

`success_chance = (materials_invested / (materials_invested + 10)) * (hull_health / 100)`

- The rational function `x / (x + 10)` gives a "half-max" point at 10 materials invested (50% base chance at full hull).
- No hard cap on `materials_invested`, but the curve naturally discourages over-investment:
  - 1 material → 9% base chance
  - 10 materials → 50% base chance
  - 50 materials → 83% base chance
  - 100 materials → 91% base chance
- Hull health acts as a multiplier: a damaged ship at 50% hull halves your success chance regardless of investment.

## Reward Formula

`materials_reward = materials_invested * (2.0 + random(-0.5, +0.5))`

- Uniform float multiplier in [1.5, 2.5], average 2.0x.
- On failure: `materials_reward = 0`.
- The `reward_summary` JSON: `{ "materials_reward": 20 }`.

## One-Per-Week Enforcement

- Check if the user has an `IN_FLIGHT` expedition. If yes, reject with `EXPEDITION_ALREADY_ACTIVE`.
- Check if the user's last expedition (resolved or failed) has `resolve_at < now() - 7 days`. If yes, allow. Otherwise, reject with `EXPEDITION_COOLDOWN`.

This is future-proof: if we introduce variable duration or cancellation, the one-per-week rule still works.

## Error Codes

| Code                              | HTTP Status | When                                                |
|-----------------------------------|-------------|-----------------------------------------------------|
| `VALIDATION_FAILED`               | 422         | Invalid input (see `details.field_errors`)          |
| `EXPEDITION_NOT_FOUND`            | 404         | Expedition not found                                |
| `EXPEDITION_ALREADY_ACTIVE`       | 409         | User has an `IN_FLIGHT` expedition                  |
| `EXPEDITION_COOLDOWN`             | 422         | User's last expedition resolved within 7 days       |
| `EXPEDITION_INSUFFICIENT_MATERIALS` | 422       | `materials_invested > materials_balance` (cache)    |
| `EXPEDITION_SHIP_STATE_NOT_READY` | 503         | Ship state cache is still provisioning              |
| `INTERNAL_ERROR`                  | 500         | Unexpected server error                             |

## Out of Scope (Phase 1)

- Cooperative multiplayer expeditions.
- Raid-style boss expeditions (Phase 4).
- Expedition chains.
- Dynamic difficulty scaling.
- Variable expedition duration.
- Expedition cancellation.
- Procedural reward tables (beyond materials).

## Revision-ordered Ship projection (#324)

**Status: implemented (#324).**

[ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md) defines the
projection and maintenance contract. Valid version 2 Ship snapshots
insert missing cache rows or update only when the incoming revision is
strictly greater. Lower and equal revisions are successful no-ops that leave
all cached fields, including `updated_at`, unchanged. Legacy version 1
snapshots are acknowledged without application; invalid version 2 revisions
and unsupported payload versions follow the existing error/dead-letter path.

New-Player cache seeds remain hull 100, materials 0, revision 0, and
insert-if-absent. Existing cache values start at revision 0 without being
trusted as baselines. Keep launches unavailable until authoritative Ship
baselines match the projection during the coordinated cutover. The Expedition
worker's mirrored schema (`workers/expedition-worker/sql/schema/schema.sql`)
is kept aligned with `006_ship_cache_revision.sql`. This does not make cached
funding authoritative.

## Approved follow-up: Ship level multiplier and zero-hull launch guard (#330)

**Status: approved contract, not implemented.** The delivered baseline above
remains in effect until #343/#344 and #323 land.

[ADR-0023](../adr/0023-ship-progression-and-zero-hull-recovery.md) defines the
approved progression and zero-hull contract for `expedition-service`:

- **Ship level projection:** Add `ship_level INTEGER NOT NULL DEFAULT 1 CHECK
  (ship_level BETWEEN 1 AND 5)` to `user_ship_state_cache` (and mirrored
  worker schema if applicable). `user.created` seeds `ship_level = 1`, and
  `ship.status_updated` updates `ship_level` from `level`.
- **Success formula with `level_multiplier`:**
  ```
  success_chance = min(0.95, (materials_invested / (materials_invested + 10)) * (hull_health / 100) * (1 + 0.05 * (level - 1)))
  ```
  Each Ship level above `1` grants `+5%` multiplicative bonus (`1.00x` at L1 up
  to `1.20x` at L5), with total `success_chance` capped at `0.95`.
- **Zero-hull launch pre-check:** `EvaluateLaunch` (`GET /expeditions/quote`
  and `POST /expeditions/launch`) rejects `hull_health == 0` with
  `eligible: false`, blocker `EXPEDITION_HULL_ZERO` (`422`), preventing
  guaranteed `0%` launches that burn materials and lock the 7-day active slot.
- **Concurrent `daily.missed` race (#323 alignment):** If a concurrent
  `daily.missed` drops `hull_health` to `0` between `POST /expeditions/launch`
  and atomic debit in `ship-service`, `expedition.funding_confirmed` carries
  authoritative `(hull_health, level)` (`hull_health: 0`) and
  `expedition-service` recomputes `success_chance = 0` on
  `FUNDING_PENDING -> IN_FLIGHT` without error.
- **Non-goals:** No Expedition reward-formula changes or deterministic
  seed/replay design (deferred to #344).

## Approved follow-up: Authoritative expedition funding state machine (#323)

**Status: approved contract, not implemented.** The Phase 1 behavior above
remains the delivered baseline until #348 (and #335) land.

[ADR-0017](../adr/0017-expedition-funding-state-machine.md) defines the
approved funding state machine, slot occupancy, and event contracts:

- **Statuses and schema invariants:**
  - `ExpeditionStatus` extends to `FUNDING_PENDING | FUNDING_REJECTED | IN_FLIGHT | RESOLVED | FAILED`.
  - `resolve_at` becomes nullable (`TIMESTAMPTZ NULL`, OpenAPI `string | null`) with a database `CHECK` constraint enforcing `resolve_at IS NOT NULL` iff `status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED')`.
  - `success_chance` remains non-null: populated provisionally from `user_ship_state_cache` on `FUNDING_PENDING` (and retained on `FUNDING_REJECTED`), then recomputed and overwritten from `expedition.funding_confirmed`'s authoritative `hull_health` when transitioning `FUNDING_PENDING → IN_FLIGHT`. Zero-hull eligibility (`hull_health == 0` yielding `success_chance == 0`) remains governed by #330.
- **Active-slot occupancy and 7-day cooldown:**
  - Both `FUNDING_PENDING` and `IN_FLIGHT` occupy the Player's single active-Expedition slot: `expeditions_current_idx` is a unique index on `(user_id) WHERE status IN ('FUNDING_PENDING', 'IN_FLIGHT')`, and `get_current_by_user` queries `status IN ('FUNDING_PENDING', 'IN_FLIGHT')`.
  - `get_last_resolve_at` filters `status IN ('RESOLVED', 'FAILED')`. Terminal `FUNDING_REJECTED` records never trigger `EXPEDITION_COOLDOWN`, allowing immediate retry.
- **Travel clock and worker scope:**
  - `resolve_at` is anchored at funding confirmation time (`confirmed_at + 7 days ± 12h jitter`), so outbox or broker latency never shortens travel time.
  - `expedition-worker` continues polling only `status = 'IN_FLIGHT' AND resolve_at < now()`, and its mirrored schema must be kept in sync with `apps/expedition-service/sql/schema/`.
- **HTTP API behavior:**
  - `POST /expeditions/launch` validates against `user_ship_state_cache` for fast feedback, inserts the Expedition in `status: "FUNDING_PENDING"` (`resolve_at: null`, provisional `success_chance`), stages `expedition.funding_requested` (v1) in `outbox`, and returns `201 Created`. Concurrency/retry safety relies on `expeditions_current_idx` returning `409 EXPEDITION_ALREADY_ACTIVE` (no separate `Idempotency-Key` header).
  - `GET /expeditions/current` returns the active record in `FUNDING_PENDING | IN_FLIGHT`, and `404 EXPEDITION_NOT_FOUND` once `FUNDING_REJECTED`, `RESOLVED`, or `FAILED`.
  - `GET /expeditions` and `GET /expeditions/{id}` return records across all statuses, including `FUNDING_REJECTED`, so clients (#355) can observe terminal rejection.
- **No cancellation or unilateral timeout; restart recovery:**
  - `FUNDING_PENDING` has no Player-initiated cancellation and no unilateral Expedition-side timeout; it resolves strictly on `expedition.funding_confirmed` or `expedition.funding_rejected` via the outbox relay (ADR-0016) and consumer retries (#325).
  - Outbox staging, durable queues, and `processed_events` preserve in-flight funding requests across restarts.
- **Event publication and consumption:**
  - Replaces `expedition.launched` at launch time with `expedition.funding_requested` (v1: `{ version, expedition_id, user_id, materials_invested }`).
  - Consumes `expedition.funding_confirmed` (v1) and `expedition.funding_rejected` (v1) using `processed_events` (`event_id`) idempotency.
- **Existing-row migration:**
  - Existing `IN_FLIGHT`, `RESOLVED`, and `FAILED` rows already have non-null `resolve_at` and were funded under Phase 1; migration preserves them in place without re-requesting funding. Any queued legacy `expedition.launched` v1 messages are drained before cutover (or accepted by `ship-service` as a legacy alias during rollout).

### Approved transition and failure matrix

| Current `status` | Incoming event / action | Resulting `status` & behavior |
|---|---|---|
| *(none)* | `POST /expeditions/launch` (cache pre-check passes, no active slot, cooldown clear) | Insert `FUNDING_PENDING` (`resolve_at = NULL`, provisional `success_chance`), stage `expedition.funding_requested`, return `201 Created`. |
| `FUNDING_PENDING` or `IN_FLIGHT` | `POST /expeditions/launch` | Reject `409 EXPEDITION_ALREADY_ACTIVE` (`expeditions_current_idx`). |
| `FUNDING_PENDING` | `expedition.funding_confirmed` (matching `user_id`) | Transition to `IN_FLIGHT`, set `resolve_at = confirmed_at + 7d ± 12h`, recompute `success_chance` from event `hull_health`. |
| `FUNDING_PENDING` | `expedition.funding_rejected` (matching `user_id`) | Transition to `FUNDING_REJECTED`, keep `resolve_at = NULL` and provisional `success_chance`; active slot freed, no cooldown. |
| `IN_FLIGHT` | `expedition-worker` tick (`resolve_at < now()`) | Roll outcome and transition to `RESOLVED` or `FAILED`, set `resolved_at`, insert `expedition_results`, stage `expedition.completed`. |
| `IN_FLIGHT` \| `RESOLVED` \| `FAILED` | `expedition.funding_confirmed` (matching `user_id`) | Idempotent no-op ack; commit `processed_events` without mutating `expeditions`. |
| `FUNDING_REJECTED` | `expedition.funding_rejected` (matching `user_id`) | Idempotent no-op ack; commit `processed_events` without mutating `expeditions`. |
| `FUNDING_REJECTED` | `expedition.funding_confirmed` | Non-retryable contract/state conflict → fail without mutating state, route to DLX (`galaxify.dlx`). |
| `IN_FLIGHT` \| `RESOLVED` \| `FAILED` | `expedition.funding_rejected` | Non-retryable contract/state conflict → fail without mutating state, route to DLX (`galaxify.dlx`). |
| *(unknown `expedition_id`)* or *(mismatched `user_id`)* | `expedition.funding_confirmed` or `expedition.funding_rejected` | Non-retryable contract/validation error → fail without mutating state, route to DLX (`galaxify.dlx`). |
| `FUNDING_PENDING` \| `FUNDING_REJECTED` | `expedition-worker` tick | Ignored; worker queries only `status = 'IN_FLIGHT' AND resolve_at < now()`. |
