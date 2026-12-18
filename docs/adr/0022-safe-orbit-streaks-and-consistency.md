# ADR-0022: Safe Orbit, Streak, and Consistency Calculation Rules

- **Status:** Accepted; approved contract, not implemented
- **Date:** 2026-12-17
- **Source:** Maintainer decisions on [#329](https://github.com/thalesraymond/galaxify-monorepo/issues/329) (backlog `B2.1`, part of [#316](https://github.com/thalesraymond/galaxify-monorepo/issues/316))
- **Extends:** [ADR-0012](0012-recurring-daily-lifecycle-and-archival-rollover.md) (extends `daily_history` outcome vocabulary with `SKIPPED` and adds occurrence-time pause evaluation to `workers/daily-cron`; takes effect when `#341`, `#350`, and `#351` ship)

## Context

Under the Phase 1 recurring Daily lifecycle (ADR-0012), every Daily occurrence resolves in `daily_history` as either `COMPLETED` or `MISSED`. When a `PENDING` Daily passes its `due_date`, `workers/daily-cron` logs `MISSED` and stages a `daily.missed` outbox event that deals hull damage in `ship-service`. Players have no way to pause accountability during travel, illness, or planned breaks, and there is no streak or consistency reporting.

Before implementing pause controls, worker changes, or progress reporting in downstream tickets (`#341`, `#350`, `#351`), the domain semantics for pauses, streaks, consistency, timezones, DST, worker downtime, and deleted Dailies must be settled in one place.

## Decision

### 1. Account-wide Safe Orbit (`[starts_at, ends_at)`)

- **Account-wide scope:** Safe Orbit is per-Player (`user_id`), never per-Daily.
- **Arbitrary instant interval:** A Safe Orbit interval is `{ user_id, starts_at, ends_at | null }`, representing the half-open UTC instant interval `[starts_at, ends_at)` (or `[starts_at, +∞)` when `ends_at` is `null`). Partial-day pauses are permitted.
- **Eligibility:** An overdue `PENDING` occurrence is eligible for pause forgiveness if and only if `due_date ∈ [starts_at, ends_at)` (i.e., `starts_at <= due_date < ends_at`, or `starts_at <= due_date` when `ends_at` is `null`).
- **No retroactivity:** `starts_at` is set to activation time (`now()`). Historical `daily_history` rows are immutable; a `MISSED` row is never rewritten to `SKIPPED`.
- **Optional end and abuse boundaries:** `ends_at` is optional at activation; omitting it leaves Safe Orbit open until manual exit. A scheduled `ends_at` expires naturally without requiring a catch-up sweep. Minimum duration is 1 hour; there is no maximum duration, no cooldown, and no yearly cap.
- **`SKIPPED` outcome and completion during pause:** Overdue occurrences whose `due_date` falls inside Safe Orbit resolve to `DailyHistory.status = 'SKIPPED'` with no `daily.missed` outbox event and no hull damage. Completing a Daily during Safe Orbit remains allowed: it records `COMPLETED`, emits `daily.completed`, rewards materials, and counts for streaks and consistency. Pausing only forgives misses; it never grants rewards.
- **Cross-service ownership:** `daily-service` owns Safe Orbit intervals and endpoints. `ship-service` requires no contract change because `workers/daily-cron` suppresses `daily.missed` at the source.

### 2. Occurrence-time evaluation under worker downtime and mid-pause edits

- **Occurrence-time judgment:** `workers/daily-cron` judges each overdue occurrence against stored Safe Orbit intervals **as of its `due_date`**, not sweep time (`now()`). A single late sweep after worker downtime may therefore write a mix of `MISSED` and `SKIPPED` rows for the same Daily depending on each occurrence's `due_date`.
- **Mid-pause edits:** Editing a Daily's `time_zone` or deadline affects only occurrences due after the edit; no retroactive adjustment is applied.
- **DST handling:** Existing `daily-service` DST rules apply unchanged: an ambiguous fall-back wall time selects its first occurrence, and a nonexistent spring-forward wall time advances to the first valid local instant after it. Because `due_date`, `starts_at`, and `ends_at` are all compared as UTC instants, pause boundary checks have no DST ambiguity.

### 3. Informational streaks and consistency (computed on read)

- **Informational only:** In the first release, streaks and consistency are strictly informational and have no material reward or hull effects.
- **Computed on read:** Both are derived on read from `daily_history` via bounded indexed queries—there are no cached or persisted counters. `PENDING` occurrences never enter streak or consistency calculations.
- **Per-Daily streaks:** Streaks are per-Daily, judged in each Daily's persisted IANA `time_zone`. Walking `daily_history` backward from the latest resolved occurrence (`due_date DESC`):
  - `COMPLETED` increments the streak and continues;
  - `SKIPPED` is transparent (freezes the streak: neither increments nor breaks) and continues;
  - `MISSED` terminates the streak (resets current streak to `0`).
- **Consistency formula and windows:** `completed / (completed + missed)` over resolved occurrences (`COMPLETED` and `MISSED`), reported per-Daily and aggregated per-Player over rolling 7-day and 30-day windows. `SKIPPED` and `PENDING` occurrences are excluded from both numerator and denominator.
- **Reporting timezone:** Individual occurrences are judged in each Daily's persisted `time_zone`. Player-facing rolling summaries use the browser-detected IANA timezone at read time; no new persisted user timezone setting is added.
- **Deleted Dailies:** Deleted Dailies have no current streak and produce no new occurrences, while their `best_streak` remains viewable and their historical `daily_history` rows still count in per-Player rolling consistency aggregates.

## Alternatives Considered

1. **Day-aligned pause boundaries vs. arbitrary instant intervals `[starts_at, ends_at)`:**
   Day-aligned pauses (e.g., midnight-to-midnight in a single user timezone) would require introducing a new account-level timezone setting and create ambiguous edge cases when Dailies carry different `time_zone` values. Comparing each occurrence's resolved UTC `due_date` against `[starts_at, ends_at)` works cleanly across per-Daily timezones and supports partial-day pauses.
2. **Freezing streaks on `SKIPPED` vs. breaking streaks on pause:**
   Breaking streaks during an approved pause would punish players for using Safe Orbit. Treating `SKIPPED` as transparent preserves earned streaks without inflating them with uncompleted days.
3. **Rewriting historical `MISSED` rows vs. preserving immutable history:**
   Allowing retroactive pauses or rewriting `MISSED` to `SKIPPED` would conflict with already-emitted `daily.missed` events and hull damage already applied in `ship-service`. Keeping `daily_history` immutable avoids cross-service compensation complexity.
4. **Per-Daily pauses vs. account-wide Safe Orbit:**
   Per-Daily pauses add UI/API complexity and invite selective gaming of individual tasks. Account-wide Safe Orbit matches the "away from keyboard / break" use case cleanly.
5. **Cached counters vs. read-time computation:**
   Maintained counters would require transactional updates across completions, worker sweeps, and potential out-of-order corrections. Read-time derivation from `daily_history` keeps `daily_history` as the single source of truth.

## Consequences

- **Downstream `#341` (Safe Orbit backend & worker):** Adds Safe Orbit interval persistence and endpoints to `daily-service`, extends `DailyHistory.status` with `SKIPPED`, and updates `workers/daily-cron` to evaluate each overdue occurrence by `due_date` against stored Safe Orbit intervals, suppressing `daily.missed` for `SKIPPED` rows.
- **Downstream `#350` (Streaks & consistency backend):** Implements read-time queries over `daily_history` for per-Daily streaks (`current_streak`, `best_streak`), per-Daily consistency, and per-Player rolling 7-day and 30-day consistency in the caller-supplied reporting timezone, including deleted Dailies in per-Player aggregates.
- **Downstream `#351` (Frontend):** Adds Safe Orbit controls, `SKIPPED` history presentation, and informational streak/consistency displays using the browser-detected IANA timezone at read time.
- **`ship-service`:** No schema, API, or event contract changes required.
