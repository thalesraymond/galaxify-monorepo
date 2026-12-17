# ADR-0017: Authoritative Expedition Funding State Machine and Event Contracts

- **Status:** Accepted; approved contract, not implemented
- **Date:** 2026-12-17
- **Source:** Maintainer decisions on [#323](https://github.com/thalesraymond/galaxify-monorepo/issues/323)
- **Extends:** ADR-0005 (event bus), ADR-0009 (DLX/AE), ADR-0010 (idempotent consumers), ADR-0015 (Ship snapshot aggregate revisions), ADR-0016 (scheduled outbox relay)

## Context

In the delivered Phase 1 implementation, `POST /expeditions/launch` validates `materials_invested` against `expedition-service`'s local `user_ship_state_cache` projection, immediately inserts the Expedition with `status = 'IN_FLIGHT'`, non-null `resolve_at`, and cached `success_chance`, and stages `expedition.launched` (v1). `ship-service` consumes `expedition.launched` asynchronously via an unguarded `UPDATE ships SET materials_balance = materials_balance - $1` with no reply event, while `POST /ships/repair` reads the Ship row before updating without serializing against concurrent spending.

This design has three correctness gaps:

1. **Unfunded in-flight Expeditions:** If a Player repairs their Ship and launches an Expedition before `user_ship_state_cache` catches up (or if concurrent spending races with launch), `expedition-service` creates an `IN_FLIGHT` Expedition while `ship-service` fails on `CHECK (materials_balance >= 0)` and dead-letters the debit.
2. **Stale hull condition in `success_chance`:** `success_chance` is computed from cached `hull_health` at launch rather than the Ship's authoritative `hull_health` at the moment materials are debited.
3. **Cooldown query scope:** `GetLastResolveAt` reads the most recent Expedition row regardless of status, which would misclassify non-flight terminal outcomes if new statuses are added.

## Decision

### 1. Single-step authoritative debit (`FUNDING_PENDING` → `IN_FLIGHT | FUNDING_REJECTED`)

`POST /expeditions/launch` continues to validate against `user_ship_state_cache` for fast feedback (`EXPEDITION_INSUFFICIENT_MATERIALS`, `EXPEDITION_SHIP_STATE_NOT_READY`) and populates a provisional `success_chance` from the cache. Instead of entering `IN_FLIGHT` immediately, it inserts the Expedition with:

- `status = 'FUNDING_PENDING'`
- `resolve_at = NULL`
- `success_chance` = provisional estimate from `user_ship_state_cache`

In the same transaction, `expedition-service` stages `expedition.funding_requested` (v1) keyed by `expedition_id` in its `outbox` and returns `201 Created` with the `FUNDING_PENDING` resource.

`ship-service` settles funding in a **single atomic conditional debit** (`materials_balance >= materials_invested`), serialized per Ship row against `POST /ships/repair` and all other Ship mutations:

- **Confirmed (`materials_balance >= materials_invested`):** `ship-service` deducts `materials_invested`, advances Ship `revision` once (per ADR-0015), inserts an `expedition_funding_ledger` row (`status = 'CONFIRMED'`), and stages both `expedition.funding_confirmed` (v1) and `ship.status_updated` (v2) in its `outbox` — all in the same database transaction.
- **Rejected (`materials_balance < materials_invested`):** `ship-service` inserts an `expedition_funding_ledger` row (`status = 'REJECTED'`) and stages `expedition.funding_rejected` (v1, `reason: "INSUFFICIENT_MATERIALS"`) in its `outbox` in the same transaction, **without** mutating `ships`, **without** advancing Ship `revision`, and **without** emitting `ship.status_updated` (per ADR-0015).

Upon consuming `expedition.funding_confirmed`, `expedition-service` transitions `FUNDING_PENDING → IN_FLIGHT`, recomputes and overwrites `success_chance` using the event's authoritative `hull_health`, and anchors `resolve_at`. Upon consuming `expedition.funding_rejected`, `expedition-service` transitions `FUNDING_PENDING → FUNDING_REJECTED` with `resolve_at` remaining `NULL`.

### 2. No Player cancellation and no unilateral Expedition-side timeout

`FUNDING_PENDING` has **no** Player-initiated cancellation and **no** unilateral timeout in `expedition-service`. A `FUNDING_PENDING` Expedition resolves strictly when `ship-service`'s authoritative `expedition.funding_confirmed` or `expedition.funding_rejected` arrives via the outbox relay (ADR-0016) and consumer retries (#325). This eliminates split-brain expiry races and compensating refund sagas.

### 3. Active-slot occupancy, travel clock (`resolve_at`), and 7-day cooldown

- **Active-slot occupancy:** Both `FUNDING_PENDING` and `IN_FLIGHT` occupy the Player's single active-Expedition slot. The partial unique index `expeditions_current_idx` is defined on `(user_id) WHERE status IN ('FUNDING_PENDING', 'IN_FLIGHT')`, and `get_current_by_user` queries `status IN ('FUNDING_PENDING', 'IN_FLIGHT')`.
- **HTTP visibility:** `GET /expeditions/current` returns the active record in `FUNDING_PENDING` or `IN_FLIGHT`, and returns `404 EXPEDITION_NOT_FOUND` once the record is `FUNDING_REJECTED`, `RESOLVED`, or `FAILED`. `GET /expeditions` and `GET /expeditions/{id}` return records across all statuses, including `FUNDING_REJECTED`, so clients (#355) can observe terminal rejection.
- **Travel clock (`resolve_at`):** `resolve_at` is nullable (`TIMESTAMPTZ NULL`) with a database `CHECK` constraint enforcing `resolve_at IS NOT NULL` iff `status IN ('IN_FLIGHT', 'RESOLVED', 'FAILED')`. `resolve_at` is anchored when `FUNDING_PENDING` transitions to `IN_FLIGHT` (`resolve_at = confirmed_at + 7 days ± 12h jitter`), so outbox or broker latency never shortens travel time. `expedition-worker` continues resolving only `status = 'IN_FLIGHT' AND resolve_at < now()`.
- **7-day cooldown (`EXPEDITION_COOLDOWN`):** `get_last_resolve_at` filters `status IN ('RESOLVED', 'FAILED')`. Terminal `FUNDING_REJECTED` records never trigger cooldown, allowing immediate retry with a valid investment.

### 4. Authoritative `hull_health` snapshot and zero-hull boundary

`user_ship_state_cache` remains the fast pre-check for `GET /expeditions/quote` and initial `POST /expeditions/launch` validation, and supplies the provisional `success_chance` on `FUNDING_PENDING` (retained on `FUNDING_REJECTED`). `expedition.funding_confirmed` carries `ship-service`'s authoritative `hull_health` at the moment of the atomic debit; `expedition-service` recomputes and overwrites `success_chance` on `FUNDING_PENDING → IN_FLIGHT`. Zero-hull eligibility (`hull_health == 0` yielding `success_chance == 0`) remains governed by #330; this protocol does not add a zero-hull launch blocker.

### 5. Three-event funding contract (v1)

All events use the standard `pkg/events` envelope (`event_id`, `event_type`, `occurred_at`, `version: 1`, `payload`) on `galaxify.events`:

| Event type / routing key | Publisher | Consumer | Payload fields (v1) |
|---|---|---|---|
| `expedition.funding_requested` | `expedition-service` | `ship-service` | `version` (1), `expedition_id`, `user_id`, `materials_invested` |
| `expedition.funding_confirmed` | `ship-service` | `expedition-service` | `version` (1), `expedition_id`, `user_id`, `materials_invested`, `hull_health`, `materials_balance` |
| `expedition.funding_rejected` | `ship-service` | `expedition-service` | `version` (1), `expedition_id`, `user_id`, `materials_invested`, `reason` (`"INSUFFICIENT_MATERIALS"`) |

`expedition.funding_requested` replaces `expedition.launched` at launch time.

### 6. Operation identity (`expedition_id`), Ship funding ledger, and client idempotency

Because `processed_events` deduplicates by envelope `event_id` with 30-day retention, `ship-service` also persists an `expedition_funding_ledger` row keyed by `expedition_id PRIMARY KEY` (`expedition_id`, `user_id`, `materials_invested`, `status` in `CONFIRMED | REJECTED`, `hull_health`, `materials_balance`, `created_at`) in the same transaction as the conditional debit/rejection and outbox insert. Repeat deliveries for an already-settled `expedition_id` (including replays after 30 days or re-published requests) are safe idempotent no-ops and can never debit twice.

Client launch concurrency and retry safety rely on `expeditions_current_idx` (`WHERE status IN ('FUNDING_PENDING', 'IN_FLIGHT')`) returning `409 EXPEDITION_ALREADY_ACTIVE`; no separate `Idempotency-Key` HTTP header is required.

### 7. Migration of existing records, restart recovery, and transition/failure matrix

- **Existing rows:** Existing `IN_FLIGHT`, `RESOLVED`, and `FAILED` rows already have non-null `resolve_at` and were funded under Phase 1; migration preserves them in place without re-requesting funding. Any queued legacy `expedition.launched` v1 messages are drained before cutover (or accepted by `ship-service` as a legacy alias during rollout).
- **Restart recovery:** `outbox` transactional staging, durable AMQP queues, `processed_events`, and `expedition_funding_ledger` ensure that any service or worker restart between `POST /expeditions/launch` and funding settlement resumes cleanly without double-debiting or stranding `FUNDING_PENDING` records.

#### Transition and failure matrix (`expedition-service`)

| Current `status` | Incoming event / action | Resulting `status` & behavior |
|---|---|---|
| *(none)* | `POST /expeditions/launch` (cache pre-check passes, no active slot, cooldown clear) | Insert `FUNDING_PENDING` (`resolve_at = NULL`, provisional `success_chance`), stage `expedition.funding_requested`, return `201 Created`. |
| `FUNDING_PENDING` or `IN_FLIGHT` | `POST /expeditions/launch` | Reject `409 EXPEDITION_ALREADY_ACTIVE` (enforced by `expeditions_current_idx`). |
| `FUNDING_PENDING` | `expedition.funding_confirmed` (matching `user_id`) | Transition to `IN_FLIGHT`, set `resolve_at = confirmed_at + 7d ± 12h`, recompute `success_chance` from event `hull_health`. |
| `FUNDING_PENDING` | `expedition.funding_rejected` (matching `user_id`) | Transition to `FUNDING_REJECTED`, keep `resolve_at = NULL` and provisional `success_chance`; active slot freed, no cooldown. |
| `IN_FLIGHT` | `expedition-worker` tick (`resolve_at < now()`) | Roll outcome and transition to `RESOLVED` or `FAILED`, set `resolved_at`, insert `expedition_results`, stage `expedition.completed`. |
| `IN_FLIGHT` \| `RESOLVED` \| `FAILED` | `expedition.funding_confirmed` (matching `user_id`) | Idempotent no-op ack (already confirmed); commit `processed_events` without mutating `expeditions`. |
| `FUNDING_REJECTED` | `expedition.funding_rejected` (matching `user_id`) | Idempotent no-op ack (already rejected); commit `processed_events` without mutating `expeditions`. |
| `FUNDING_REJECTED` | `expedition.funding_confirmed` | Non-retryable contract/state conflict → fail without mutating state, route to DLX (`galaxify.dlx`). |
| `IN_FLIGHT` \| `RESOLVED` \| `FAILED` | `expedition.funding_rejected` | Non-retryable contract/state conflict → fail without mutating state, route to DLX (`galaxify.dlx`). |
| *(unknown `expedition_id`)* or *(mismatched `user_id`)* | `expedition.funding_confirmed` or `expedition.funding_rejected` | Non-retryable contract/validation error → fail without mutating state, route to DLX (`galaxify.dlx`). |
| `FUNDING_PENDING` \| `FUNDING_REJECTED` | `expedition-worker` tick | Ignored; worker queries only `status = 'IN_FLIGHT' AND resolve_at < now()`. |

## Alternatives Considered

1. **Two-phase hold/capture reservation (`RESERVE` then `CAPTURE` / `RELEASE`):** Rejected because `ship-service` can settle the debit atomically in a single step once `expedition.funding_requested` arrives, avoiding extra state on `ships`, extra round-trip events, and hold-expiry cleanup.
2. **Unilateral Expedition-side timeout + compensating refund saga:** Rejected because if `ship-service` confirms a debit concurrently with an Expedition timeout, `expedition-service` would have to issue a compensating refund event and handle out-of-order races. Relying on the outbox relay (ADR-0016) and consumer retries (#325) keeps `ship-service` as the single source of truth.
3. **Anchoring `resolve_at` at `POST /expeditions/launch` request time:** Rejected because outbox relay or broker delays would eat into the Player's 7-day flight window and allow `resolve_at` to exist on unfunded or rejected records.
4. **Envelope-only `processed_events` deduplication without an `expedition_id` ledger:** Rejected because `processed_events` has a 30-day retention window and keys on `event_id` rather than domain operation identity; a replay or re-published request after retention expiry or with a new `event_id` could double-debit without `expedition_funding_ledger`.

## Consequences

- **`ship-service` (#335):** Must serialize `POST /ships/repair` and `expedition.funding_requested` against the `ships` row, add `expedition_funding_ledger` (`expedition_id PRIMARY KEY`), emit `expedition.funding_confirmed` + `ship.status_updated` (v2, ADR-0015) on confirmed debit or `expedition.funding_rejected` with no Ship write/revision bump on insufficient materials, and handle legacy `expedition.launched` v1 cutover.
- **`expedition-service` and `expedition-worker` (#348):** Must add `FUNDING_PENDING` and `FUNDING_REJECTED`, make `resolve_at` nullable with the status `CHECK` constraint, update `expeditions_current_idx`, `get_current_by_user`, and `get_last_resolve_at`, publish `expedition.funding_requested` instead of `expedition.launched`, consume `expedition.funding_confirmed` / `expedition.funding_rejected` per the transition matrix, and keep `expedition-worker`'s mirrored schema in sync.
- **`web-frontend` (#355):** Must render `FUNDING_PENDING` from `GET /expeditions/current` and observe terminal `FUNDING_REJECTED` via `GET /expeditions` or `GET /expeditions/{id}` (since `GET /expeditions/current` returns `404` once rejected).
