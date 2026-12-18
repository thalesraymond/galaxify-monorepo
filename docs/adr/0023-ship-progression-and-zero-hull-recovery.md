# ADR-0023: Ship Progression, Upgrade Costs, Budgeted Repair, and Zero-Hull Recovery

- **Status:** Accepted; approved contract, not implemented
- **Date:** 2026-12-17
- **Source:** Maintainer decisions during triage of [#330](https://github.com/thalesraymond/galaxify-monorepo/issues/330)
- **Extends:** ADR-0005 event contracts and ADR-0015 Ship snapshot aggregate revisions

## Context

In Phase 1, a Player's Ship has a `level` column statically fixed at `1`. Materials
earned from Dailies can only be spent on `POST /ships/repair` or invested in
Expeditions. Additionally, two gaps exist in the Phase 1 economy and failure
handling:

1. **Repair material waste:** `POST /ships/repair` requires an empty body and
   commits `materialsToUse = min(100 - hull_health, materials_balance)` upfront
   before rolling `[3..8]` hull points per material and clamping `hull_health` at
   `100` in SQL. Repairing a `20`-point deficit with `50` materials burns `20`
   materials even when `4` materials would reach `100`.
2. **Zero-hull eligibility:** Expedition funding (#323) deferred zero-hull
   launch eligibility to #330. Without an explicit guard, a Player at
   `hull_health == 0` can launch an Expedition with a guaranteed `0%` success
   chance, burning materials and locking their single 7-day active slot.

Before downstream implementation tickets (#342 budgeted repair, #343 first Ship
upgrade end-to-end, #344 deterministic Expedition simulation) proceed, the
progression loop, upgrade cost curve, repair spending semantics, and zero-hull
recovery path must be settled as a single non-trapping contract.

## Decision

### D1: Progression Motivation and Level Acquisition

Ship `level` increases strictly by `+1` via an explicit Player-initiated upgrade
action (`POST /ships/upgrade`) that atomically deducts the level's material
cost. There is no XP bar and no passive leveling from Dailies or Expeditions.

- **Rejected alternative:** *XP earned from Dailies/Expeditions.* Adds a second
  progression currency, extra database columns and cross-service events, and
  dilutes the repair-vs-upgrade-vs-expedition material allocation tradeoff.

### D2: First Upgrade Effect, Level Cap, and Cost Curve

- **Level range:** `level ∈ [1..5]`, enforced via `CHECK (level BETWEEN 1 AND 5)`
  (4 upgrade steps in the initial progression slice).
- **Mechanical effect:** Each level above `1` grants a **+5% multiplicative
  Expedition success-chance bonus** (`level_multiplier = 1.0 + 0.05 * (level - 1)`,
  from `1.00x` at level 1 to `1.20x` at level 5), with total `success_chance`
  clamped to `0.95` maximum:
  ```
  success_chance = min(0.95, (materials_invested / (materials_invested + 10)) * (hull_health / 100) * (1 + 0.05 * (level - 1)))
  ```
- **Cost curve:** `upgrade_cost(current_level) = 50 * 2^(current_level - 1)` for
  `current_level ∈ [1..4]`:
  - `1 → 2`: **50** materials (`1.05x` multiplier)
  - `2 → 3`: **100** materials (`1.10x` multiplier)
  - `3 → 4`: **200** materials (`1.15x` multiplier)
  - `4 → 5`: **400** materials (`1.20x` multiplier)
  - `5` (cap): Upgrades rejected with `422 SHIP_MAX_LEVEL`.

At `level = 1`, `level_multiplier` is `1.00x`, preserving exact Phase 1
Expedition math. `50` materials for the first upgrade is reachable within 1–2
days of Dailies, while `750` total materials to reach level `5` provides a
multi-week sink. Clamping `success_chance` at `0.95` prevents risk-free `100%`
Expeditions.

- **Rejected alternatives:**
  - *Increasing `max_hull` above 100:* Breaks `hull_health BETWEEN 0 AND 100`
    invariants, `hull_health / 100` normalization, and UI/OpenAPI assumptions.
  - *Generic multi-stat upgrade tree or framework:* Violates #343's scope of
    shipping one understandable progression choice.

### D3: Migration of Existing Level-1 Ships

Existing `ships` rows already have `level = 1` (`DEFAULT 1`). Migration adds
`CHECK (level BETWEEN 1 AND 5)` on `ships.level` and adds
`ship_level INTEGER NOT NULL DEFAULT 1 CHECK (ship_level BETWEEN 1 AND 5)` to
`expedition-service`'s `user_ship_state_cache` (and mirrored worker schema if
applicable). No retroactive materials, free levels, or balance adjustments are
granted. Existing Ships and in-flight Expeditions retain identical behavior.

- **Rejected alternative:** *Retroactive level grants based on historical
  Dailies/Expeditions.* Requires cross-service historical backfill and violates
  the material-sink model.

### D4: Zero-Hull Eligibility, Recovery Path, and Success-Probability Interaction

1. **Dailies and repairs remain available at `hull_health == 0`:** Completing any
   Daily awards materials (`+10` Easy, `+20` Medium, `+30` Hard) unconditionally
   regardless of `hull_health`. `ApplyDamage` floors at `0` (`GREATEST(0, ...)`).
   `POST /ships/repair` works normally from `hull_health = 0`.
2. **Upgrades remain allowed at `hull_health == 0`:** `POST /ships/upgrade`
   checks only `level < 5` and `materials_balance >= upgrade_cost(level)`. Even
   if a Player spends all materials on an upgrade at `0` hull, Dailies still
   restore materials on the next completion.
3. **Expedition launch blocked at `hull_health == 0` (pre-check):**
   `EvaluateLaunch` (`GET /expeditions/quote` and `POST /expeditions/launch`)
   rejects `hull_health == 0` with `eligible: false`, blocker
   `EXPEDITION_HULL_ZERO` (`422`), preventing Players from burning materials and
   locking their 7-day active slot on a guaranteed `0%` launch.
4. **Concurrent `daily.missed` race during `FUNDING_PENDING` (#323 alignment):**
   Consistent with #323, `ship-service` does not add a new funding rejection
   reason for zero hull. If a concurrent `daily.missed` drops `hull_health` to
   `0` between `POST /expeditions/launch` and atomic debit,
   `expedition.funding_confirmed` carries `hull_health: 0` and
   `expedition-service` computes `success_chance = 0` on
   `FUNDING_PENDING -> IN_FLIGHT` without error.

- **Rejected alternatives:**
  - *Allowing `POST /expeditions/launch` at `hull_health == 0`:* Creates a
    player-hostile trap (burns materials and locks the 1-per-week slot for 7
    days on a `0%` roll).
  - *Free emergency repair or bailout grant at `hull_health == 0`:* Unnecessary
    given unconditional Daily material rewards and undermines Daily
    accountability.

### D5: Budgeted Repairs (#342) — Randomized `3–8` Restoration, Stop-at-Full-Hull, and Clamping

1. **Retain `[3..8]` randomized restoration per material:** Each material rolled
   restores `5 + rng(-2, +3)` (`[3..8]` uniform integer, average `5.5`).
2. **Stop-at-full-hull rolling (no wasted materials):** `ship-service` rolls
   **one material at a time** up to `effective_budget`. After each roll, `hull`
   is clamped to `min(100, hull + roll)` and `materials_spent` increments by `1`.
   As soon as `hull == 100`, rolling **stops immediately**; unspent materials in
   the budget are **not** deducted from `materials_balance`. On the final
   material that reaches `100`, any excess hull points beyond `100` are clamped
   without partial material refunds.
3. **Backward-compatible empty body and optional `materials_budget`:**
   - **Empty body** (`POST /ships/repair` with no body):
     `effective_budget = min(100 - hull_health, materials_balance)` (preserves
     legacy empty-body clients while eliminating the Phase 1 over-burn bug via
     stop-at-full-hull).
   - **JSON body** (`{ "materials_budget": N }`): Validates `N >= 1` (`422
     VALIDATION_FAILED` with `field_errors.materials_budget` otherwise) and
     `N <= materials_balance` (`422 SHIP_INSUFFICIENT_MATERIALS` otherwise). Sets
     `effective_budget = N` and stops early if `hull` reaches `100`.
   - Existing guards remain: `hull_health == 100` → `422 SHIP_HULL_FULL`;
     `materials_balance == 0` → `422 SHIP_INSUFFICIENT_MATERIALS`.

- **Rejected alternatives:**
  - *Deterministic fixed `5` hull per material:* Removes existing `[3..8]`
    repair variance and invalidates existing `TestManagerRepair` design.
  - *Upfront deduction of full `materials_budget` before clamping:* Wastes
    materials whenever RNG rolls high and hits `100` early.

### D6: Cross-Service Snapshot and Event Contract Alignment (#323 and #324)

- Include `level` (`int32`) in `ship.status_updated` payloads (extending
  `version: 2` if #324 is not yet shipped, or `version: 3` if shipped after
  #324) and in `expedition.funding_confirmed` (#323) so `expedition-service`
  stores `ship_level` in `user_ship_state_cache` and uses authoritative
  `(hull_health, level)` at debit time.
- `POST /ships/upgrade` atomically increments `ships.revision` (per ADR-0015)
  and stages `ship.status_updated` in the transactional outbox.

## Economy Tables and Worked Examples

### Upgrade and Multiplier Table

| Current Level | Next Level | Upgrade Cost (Materials) | `level_multiplier` | 10-Mat Expedition @ 100% Hull | 30-Mat Expedition @ 100% Hull |
| :--- | :--- | :--- | :--- | :--- | :--- |
| `1` | `2` | `50` | `1.00x` | `50.0%` | `75.0%` |
| `2` | `3` | `100` | `1.05x` | `52.5%` | `78.8%` |
| `3` | `4` | `200` | `1.10x` | `55.0%` | `82.5%` |
| `4` | `5` | `400` | `1.15x` | `57.5%` | `86.3%` |
| `5` (Cap) | — | — (`SHIP_MAX_LEVEL`) | `1.20x` | `60.0%` | `90.0%` |

### Worked Examples (Proving Non-Trapping Loop)

1. **Recovery from `hull_health = 0, materials_balance = 0, level = 1`:**
   - State after missed Dailies: `hull_health = 0` (floored by
     `GREATEST(0, ...)`), `materials_balance = 0`.
   - `GET /expeditions/quote` and `POST /expeditions/launch`: blocked with
     `EXPEDITION_HULL_ZERO` (`422`), saving materials and the 7-day slot.
   - Player completes 1 `EASY` Daily → `+10` materials (`balance = 10`).
   - Player calls `POST /ships/repair` (`materials_budget: 5`) → rolls
     `[4, 6, 5, 3, 7]` = `+25` hull → `hull_health = 25, materials_balance = 5`.
   - Even in the worst case (`3` hull/material), 1 `EASY` Daily (`+10`
     materials) restores `30` hull, exceeding the worst single-Daily miss
     penalty (`HARD = -20` hull). Full `0 → 100` repair requires `13` (best),
     `19` (average), or `34` (worst) materials—always reachable via Dailies alone.

2. **Budgeted Repair vs. First Upgrade (`1 → 2`) Choice:**
   - Player at `hull_health = 70, materials_balance = 60, level = 1` chooses to
     repair before upgrading.
   - Calls `POST /ships/repair` with `{"materials_budget": 5}` → rolls
     `[6, 5, 7, 4, 6] = +28` hull → `hull_health = 98, materials_balance = 55`.
   - Calls `POST /ships/upgrade` → deducts `50` materials → `level = 2,
     materials_balance = 5`.
   - Player can now launch a `5`-material Expedition at `98%` hull and `L2`:
     `(5 / 15) * 0.98 * 1.05 = 34.3%` (or wait 1–2 Dailies to invest `15+`
     materials at `61.7%+`).

3. **Stop-at-Full-Hull and Clamping:**
   - Player at `hull_health = 92, materials_balance = 40` (`deficit = 8`) calls
     `POST /ships/repair` with `{"materials_budget": 10}` (or empty body).
   - Roll 1: `+5` → `hull = 97` (`1` spent). Roll 2: `+6` →
     `min(100, 97 + 6) = 100` (`2` spent; loop stops).
   - Result: `hull_health = 100, materials_balance = 38`. Only `2` materials are
     deducted; `8` materials of the budget remain unspent.

## Explicit Non-Goals and Deferrals

- No equipment slots, modules, or loadouts.
- No multiple Ships per Player (1 Ship per Player invariant preserved).
- No XP bars, Player levels, or skill trees.
- No new currencies or crafting resources (materials only).
- No changes to Daily reward/damage tables (`10/20/30` and `5/10/20`) or Safe
  Orbit rules.
- No Expedition reward-formula changes or deterministic seed/replay design
  (deferred to #344).
- No free zero-hull bailout grants or repair cost discounts.

## Consequences

- Downstream tickets **#342** (budgeted repair), **#343** (first Ship upgrade
  end-to-end), and **#344** (deterministic Expedition simulation) inherit this
  approved contract without reopening settled design choices.
- Phase 1 behavior in `ship-service` and `expedition-service` remains the
  delivered baseline until #342, #343, and #344 land.
