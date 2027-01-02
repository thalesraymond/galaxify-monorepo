# Daily Service Specification

This document defines the implementation details for the Daily Service (Phase 1). It is governed by the [Cross-Cutting Backend Concerns](./cross-cutting.md) for HTTP error envelopes, auth, event outbox, and event consumption.

## Domain Model

- **Daily**: `{ id, user_id, title, description, difficulty [EASY|MEDIUM|HARD], due_date, time_zone, status [PENDING|COMPLETED], created_at, updated_at }`. `due_date` is an RFC3339 instant and `time_zone` is an IANA zone retained until explicitly edited. Without a deadline, the backend assigns 23:59:59 today in the supplied zone (UTC when omitted); the frontend silently detects the browser's zone. Legacy clients may provide a **local deadline** (local due date + local due time) plus `time_zone`; an ambiguous fall-back wall time selects its first occurrence and a nonexistent spring-forward wall time moves to the first valid local instant after it. Responses also expose the derived `due_local_date`/`due_local_time` projection. All dailies are recurrent by design; active tasks in `dailies` represent the current cycle.
- **DailyHistory**: `{ id, daily_id, user_id, title, description, difficulty, due_date, time_zone, status [COMPLETED|MISSED|SKIPPED], completed_at, missed_at, archived_at }`. Archival log capturing the outcome and configured zone of each completed, missed, or Safe Orbit-skipped daily cycle; the `due_local_date`/`due_local_time` projection is derived from `due_date` + `time_zone`.
- **Time Zone Validation**: `time_zone` must be an explicit IANA name (UTC is allowed). Go's process-dependent `Local` location and bare aliases are rejected so a deployment host's time zone can never change scheduling.
- **Difficulty Mapping**: Difficulty maps to `reward_materials` and `damage_amount` via a static table/configuration (`difficulty_rewards`). This table is the single source of truth for both `GET /dailies/difficulties` and the awarded-material effect returned by completion.
- **Content Limits**: A Daily `title` is at most 120 characters and its `description` at most 1000 characters, enforced in the domain and surfaced as `422 VALIDATION_FAILED` field errors on create and update.
- **Player Provisioning**: A Player's Daily state is provisioned asynchronously by the `user.created` consumer populating `users_cache`. Until that row exists, Daily operations return the retryable `503 DAILY_PLAYER_NOT_READY` so missing provisioning stays distinguishable from absence (`404`), validation (`422`), and internal failure (`500`).

## Database Schema

Location: `apps/daily-service/sql/schema/`

Tables:
1. `users_cache`: Mirror of `user.created` payloads, primary key `user_id`.
2. `dailies`: Holds active tasks for the current daily cycle. The `status` is either `PENDING` (due today) or `COMPLETED` (finished for today).
3. `daily_history`: Archival log table for historical completions, misses, and Safe Orbit skips.
4. `difficulty_rewards`: Mapping table for difficulties to rewards/damage.
5. `safe_orbit_intervals`: Account-wide half-open `[starts_at, ends_at)` Safe Orbit pause intervals owned by `users_cache(id)` (`ON DELETE CASCADE`), enforcing a 1-hour minimum duration `CHECK` and at most one open-ended interval per user via partial unique index.
6. `outbox` and `processed_events`: Managed per cross-cutting specs.

Required sqlc queries:
- Create, List, Get, Update, Delete for `dailies`.
- List history from `daily_history` for user.
- Complete daily: atomic transition `PENDING` -> `COMPLETED`, insert into `daily_history` (`status = 'COMPLETED'`).
- Worker queries:
  - Select expired pending dailies (`status = 'PENDING' AND due_date < now()`) with `FOR UPDATE SKIP LOCKED`.
  - Check whether an overdue occurrence's `due_date` falls in a Safe Orbit interval (`[starts_at, ends_at)`) via `IsUserInSafeOrbitAt`.
  - Atomically log to `daily_history` (`status = 'SKIPPED'`, `missed_at = NULL`) and reset active `dailies` (`status = 'PENDING'`, snap `due_date` forward) with no outbox event when paused; otherwise log `status = 'MISSED'` (`missed_at = now()`), snap `due_date` forward, and stage `daily.missed`.
  - Select expired completed dailies (`status = 'COMPLETED' AND due_date < now()`) with `FOR UPDATE SKIP LOCKED`.
  - Atomically reset active `dailies` (`status = 'PENDING'`, advance `due_date = due_date + INTERVAL '1 day'`).

## HTTP API Surface

Auth: Required (Bearer token via cross-cutting middleware).

- `POST /dailies` — create a new recurring daily task with title, optional description, and difficulty. The frontend may send its detected IANA `time_zone` without prompting the Player; the backend assigns today's local deadline (23:59:59 in that zone, or UTC when omitted) and recurrence. Legacy clients may supply a local deadline (`due_local_date` + `due_local_time`) with an explicit IANA `time_zone`, or an RFC3339 `due_date`; supplying both is rejected. `title` is limited to 120 characters and `description` to 1000.
- `GET /dailies` — list active dailies for the current cycle (filter by status and explicit RFC3339 `from`/`to` instants). The legacy `date`/`due_date` query parameters remain supported and are deprecated: they accept a `YYYY-MM-DD` day or an RFC3339 instant and select that UTC calendar day.
- `GET /dailies/history` — list past execution history from `daily_history` (ordered by `due_date DESC, archived_at DESC, id DESC` with HMAC-signed keyset pagination), with optional `status` (`COMPLETED`, `MISSED`, `SKIPPED`), RFC3339 `[from, to)` instant bounds (`from < to`), and `daily_id` UUID filters. Unowned or missing `daily_id` values return an empty `200 OK` page.
- `GET /dailies/streaks` — compute per-Daily `current_streak`, `best_streak`, `frozen_by_pause`, and `last_resolved_at` on read from `daily_history` (`include_deleted` defaulting to `true`, bounded `limit` `1..100` defaulting to `20`, opaque HMAC-signed `cursor`) without modifying `GET /dailies` or `GET /dailies/{id}`
- `GET /dailies/consistency` — return read-time rolling consistency summaries (`window=7d|30d`, default `30d`; explicit IANA `tz`, default `UTC`) over `[start_of_day(today - (N-1)d in tz), start_of_day(tomorrow in tz))`. Computes `completed / (completed + missed)` (excluding `SKIPPED` and `PENDING`, returning `null` when denominator is 0, including deleted Dailies), emits exact `N` contiguous local calendar dates in `daily_series` across DST transitions, and returns a bounded `per_daily` breakdown capped at 50 (`per_daily_truncated`).
- `GET /safe-orbit` — return `{ active, interval }` for the authenticated Player (`{ active: false, interval: null }` when no interval is active or unprovisioned)
- `POST /safe-orbit` — activate an account-wide Safe Orbit interval starting at server `now()` with optional `ends_at` (`>= now() + 1h`); returns `201 Created`, `409 SAFE_ORBIT_ALREADY_ACTIVE`, `422 VALIDATION_FAILED`, or `503 DAILY_PLAYER_NOT_READY`
- `POST /safe-orbit/exit` — exit the active Safe Orbit interval at server `now()`; returns `200 OK`, `404 SAFE_ORBIT_NOT_ACTIVE`, `409 SAFE_ORBIT_MIN_DURATION`, or `503 DAILY_PLAYER_NOT_READY`
- `GET /dailies/difficulties` — list the backend-owned reward and missed-damage metadata for each difficulty tier in canonical EASY, MEDIUM, HARD order, so the frontend never duplicates reward/damage rules.
- `GET /dailies/{id}` — get one active daily
- `PATCH /dailies/{id}` — edit active daily (title, description, difficulty; permitted even if COMPLETED today). The same 120/1000 character limits apply.
- `DELETE /dailies/{id}` — delete active recurring daily (permitted even if COMPLETED today; preserves past `daily_history`)
- `POST /dailies/{id}/complete` — marks COMPLETED for today, inserts into `daily_history`, publishes `daily.completed` exactly once (via outbox), and returns the completed Daily plus its `awarded_materials` typed effect. Repeating the completion returns `409 DAILY_ALREADY_COMPLETED` without awarding materials again.

While the Player's Daily state is unprovisioned, `POST /dailies`, `GET /dailies`, `GET /dailies/history`, `GET /dailies/streaks`, `GET /dailies/consistency`, `GET /dailies/{id}`, `POST /dailies/{id}/complete`, `POST /safe-orbit`, and `POST /safe-orbit/exit` return `503 DAILY_PLAYER_NOT_READY`. (`GET /safe-orbit` always returns `200 OK` with `{ "active": false, "interval": null }` when no interval is active or provisioned.)

Errors return standard cross-cutting envelope format (e.g., codes like `DAILY_NOT_FOUND`, `DAILY_ALREADY_COMPLETED`, `DAILY_PLAYER_NOT_READY`).

## Event Publication

Events published via the outbox pattern to the `galaxify.events` exchange.

- `daily.completed`:
  - Payload: `{ "version": 1, "user_id": "...", "daily_id": "...", "difficulty": "...", "reward_materials": ... }`
- `daily.missed`:
  - Payload: `{ "version": 1, "user_id": "...", "daily_id": "...", "damage_amount": ... }`

## Event Consumption

- **`user.created` consumer**: Subscribes to `user.created` events on `galaxify.events`. Upserts into `users_cache` for local user validation. Uses `processed_events` table for idempotency as defined in cross-cutting spec.

## Cron Worker (Daily Rollover & Missed Dailies)

Runs in `workers/daily-cron` as a standalone worker. Responsible for rolling active dailies over into the next cycle and penalizing missed dailies.

- **Interval**: Continuous sweep every 5 minutes.
- **Timezone Model**: Evaluates the UTC `due_date` instant against UTC `now()`, then advances recurrence by local calendar day in the persisted IANA `time_zone`. An ambiguous fall-back wall time selects its first occurrence; a nonexistent spring-forward wall time advances to the first valid local instant after it.
- **Batch Size**: Processes in batches of 500 using `LIMIT` and `FOR UPDATE SKIP LOCKED`.
- **Two-Phase Sweep**:
  1. **Expired Pending Sweep**:
     - Finds `status = 'PENDING' AND due_date < now()`.
     - Evaluates each occurrence's `due_date` against `safe_orbit_intervals` using the half-open interval `[starts_at, ends_at)`.
     - If paused: skips `GetDamageAmount`, inserts a `SKIPPED` record into `daily_history` (`completed_at = NULL`, `missed_at = NULL`), snaps `due_date` forward past `now()`, leaves `status = 'PENDING'`, and stages **no** `daily.missed` event.
     - If not paused: inserts a `MISSED` record into `daily_history` (`missed_at = now()`), snaps `due_date` forward past `now()`, leaves `status = 'PENDING'`, and stages a `daily.missed` event in the `outbox` table within the same transaction.
     - Drains the outbox after a batch only when at least one `daily.missed` event was staged.
  2. **Completed Reset Sweep**:
     - Finds `status = 'COMPLETED' AND due_date < now()`.
      - Advances the due date by one local calendar day and resets `status = 'PENDING'` for the new cycle.
     - Does not emit events or write to history (history was already written on completion).

### Daily.missed publication

The worker writes a `daily.missed` row to the `outbox` table **inside the same
transaction** as the miss processing, guaranteeing atomicity between the state
change and the event. After each non-empty batch it drains the outbox with the
shared `pkg/events.OutboxDrainer` (see cross-cutting §6 and ADR-0004).

## Out of Scope (Phase 1)
- Custom recurring schedules (e.g., specific days of week like Monday/Wednesday/Friday). All dailies repeat daily.
- Snooze functionality.
- Partial-completion rules.
- Streaks/achievements.
- Push notifications.

## Safe Orbit, Streaks, and Consistency

**Status:** Safe Orbit interval persistence, HTTP API (`GET /safe-orbit`, `POST /safe-orbit`, `POST /safe-orbit/exit`), `DailyHistory.status = 'SKIPPED'`, optional `GET /dailies/history?status=`, and `workers/daily-cron` occurrence-time suspension are **implemented** by [#341](https://github.com/thalesraymond/galaxify-monorepo/issues/341). Read-time consistency summaries (`GET /dailies/consistency`), bounded `GET /dailies/history` (`status`, `from`/`to`, `daily_id`) filters, and `/dailies/insights` are **implemented** by [#350](https://github.com/thalesraymond/galaxify-monorepo/issues/350). Read-time per-Daily streaks (`GET /dailies/streaks`) and streak UI (`/dailies/insights` Streaks section and `DailyRow` streak badges) are **implemented** by [#351](https://github.com/thalesraymond/galaxify-monorepo/issues/351). Source: [#329](https://github.com/thalesraymond/galaxify-monorepo/issues/329) and [ADR-0022](../adr/0022-safe-orbit-streaks-and-consistency.md).

### 1. Safe Orbit (Account-Wide Pause)

- **Scope:** Safe Orbit is account-wide (per-Player, keyed by `user_id`), never per-Daily.
- **Interval Entity:** `SafeOrbit` `{ id, user_id, starts_at, ends_at | null }`, where `starts_at` and `ends_at` are UTC instants (RFC3339).
- **Eligibility Window:** `[starts_at, ends_at)` is a half-open instant interval (`starts_at <= due_date < ends_at`, or `starts_at <= due_date` when `ends_at` is `null`). Partial-day pauses are allowed; eligibility is determined per occurrence by whether its `due_date` falls in `[starts_at, ends_at)`.
- **No Retroactivity:** `starts_at` is set to activation time (`now()`). Historical `daily_history` rows are immutable; an existing `MISSED` row is never rewritten to `SKIPPED`.
- **Duration & Abuse Boundaries:**
  - Minimum duration: **1 hour**.
  - No maximum duration, no cooldown between pauses, and no yearly cap.
  - `ends_at` is optional at activation: omitting it (`null`) leaves Safe Orbit open until manual exit. A scheduled `ends_at` expires naturally when `now() >= ends_at` and requires no catch-up sweep.
- **Outcome & Cross-Service Contract:**
  - `DailyHistory.status` extends `[COMPLETED|MISSED]` with **`SKIPPED`**.
  - During Safe Orbit, overdue `PENDING` occurrences whose `due_date` falls in `[starts_at, ends_at)` resolve to `DailyHistory.status = 'SKIPPED'` instead of `MISSED`. No `daily.missed` outbox event is emitted and no hull damage occurs.
  - Completing a Daily during Safe Orbit remains allowed: `POST /dailies/{id}/complete` records `COMPLETED`, emits `daily.completed`, rewards materials, and counts toward streaks and consistency. Pausing only forgives misses; it never grants rewards.
  - `daily-service` owns Safe Orbit intervals and endpoints. `ship-service` requires no contract change; it simply observes fewer `daily.missed` events because `workers/daily-cron` suppresses `daily.missed` at the source.

### 2. Worker Downtime, Mid-Pause Edits, and DST

- **Worker Downtime (Occurrence-Time Evaluation):** `workers/daily-cron` judges each overdue occurrence against stored Safe Orbit intervals **as of its `due_date`**, not sweep time (`now()`). Consequently, a single late sweep after worker downtime may write a mix of `MISSED` and `SKIPPED` rows for the same Daily depending on which `due_date` instants fell inside `[starts_at, ends_at)` and which fell outside.
- **Mid-Pause Edits:** Editing a Daily's `time_zone` or deadline (`PATCH /dailies/{id}`) affects only occurrences due after the edit; no retroactive adjustment is applied to past occurrences or history.
- **DST Handling:** Existing `daily-service` DST rules apply unchanged: an ambiguous fall-back wall time selects its first occurrence, and a nonexistent spring-forward wall time advances to the first valid local instant after it. Because `due_date`, `starts_at`, and `ends_at` are compared as UTC instants, Safe Orbit boundary evaluation has no DST ambiguity.

### 3. Streak Calculation Rules

- **Scope & Timezone:** Streaks are **per-Daily** (never per-Player), judged in each Daily's persisted IANA `time_zone`.
- **Informational Only:** Streaks are informational in the first release and have no material reward or hull effects.
- **Read-Time Derivation:** Streaks are computed on read from `daily_history` via bounded indexed queries—there are no cached or persisted counters. `PENDING` (unresolved) occurrences never enter streak calculations.
- **Backward Walk Rule:** Walking `daily_history` for a Daily in reverse chronological order (`due_date DESC`) from its latest resolved occurrence:
  - `COMPLETED` increments the current streak by `1` and continues.
  - `SKIPPED` is transparent (freezes the streak: neither increments nor breaks) and continues.
  - `MISSED` terminates the streak (resets current streak to `0` if latest, or stops the backward count).
- **Deleted Dailies & Pause Indicator:** A deleted Daily produces no new occurrences, reports `is_deleted: true`, `current_streak: 0`, `frozen_by_pause: false`, and its `title` from the latest `daily_history` row; deleted Dailies with `best_streak > 0` remain viewable (controlled by `include_deleted`, defaulting to `true`), while deleted Dailies with `best_streak == 0` are omitted from `GET /dailies/streaks` without rewriting `daily_history`. For active Dailies, `frozen_by_pause` is `true` only when `current_streak > 0` and the latest resolved `daily_history` row is `SKIPPED`.
- **Deterministic Ordering & Pagination:** `GET /dailies/streaks` computes streaks in a single SQL gap-and-islands pass ordered by `(is_deleted ASC, current_streak DESC, best_streak DESC, daily_id ASC)` with opaque HMAC-signed keyset pagination (`limit` default `20`, max `100`). `GET /dailies` and `GET /dailies/{id}` remain unchanged.

### 4. Consistency Calculation Rules

- **Formula:** `completed / (completed + missed)` over resolved occurrences (`COMPLETED` and `MISSED`) within the evaluation window.
  - `SKIPPED` and `PENDING` occurrences are excluded from both numerator and denominator.
  - When `completed + missed == 0` (e.g., all occurrences in the window were `SKIPPED` or none exist), consistency is undefined (`null`), not `0` or `1`.
- **Scope & Windows:** Reported **per-Daily** and aggregated **per-Player** over rolling **7-day** and **30-day** windows.
- **Informational Only & Read-Time Derivation:** Consistency is informational only (no material or hull effects) and is computed on read from `daily_history` (no cached counters).
- **Reporting Timezone:** Individual occurrences are judged in each Daily's persisted `time_zone`. Player-facing rolling summaries use the browser-detected IANA timezone at read time; no new persisted user timezone setting is introduced.
- **Deleted Dailies:** Historical `daily_history` rows for deleted Dailies still count in per-Player rolling consistency aggregates.

### 5. Worked Examples

1. **Streak with a pause in the middle:**
   A Daily due at `23:59:59` (`America/New_York`) has resolved history: Mon `COMPLETED`, Tue `COMPLETED`, Wed `SKIPPED` (Safe Orbit), Thu `SKIPPED` (Safe Orbit), Fri `COMPLETED`. Walking backward from Fri: Fri (`+1`), Thu (`SKIPPED`, freeze), Wed (`SKIPPED`, freeze), Tue (`+1`), Mon (`+1`) → **current streak = 3**. If Sat is then `MISSED`, walking backward from Sat stops immediately → **current streak = 0** (`best_streak = 3`).
2. **Late worker sweep spanning a pause boundary:**
   Safe Orbit is active for `[2026-12-10T08:00:00Z, 2026-12-12T08:00:00Z)`. `workers/daily-cron` experiences downtime and sweeps at `2026-12-12T12:00:00Z`. An occurrence with `due_date = 2026-12-10T23:59:59Z` satisfies `starts_at <= due_date < ends_at` → written as `SKIPPED` with no `daily.missed` event. An earlier occurrence with `due_date = 2026-12-09T23:59:59Z` or a later occurrence with `due_date = 2026-12-12T08:00:00Z` (note half-open `ends_at`) falls outside the interval → written as `MISSED` with `daily.missed`. One late sweep produces both `SKIPPED` and `MISSED` rows based on each occurrence's `due_date`.
3. **DST edge cases (spring-forward and fall-back):**
   A Daily in `America/New_York` has a `02:30` local deadline. On spring-forward day, `02:30` does not exist, so `due_date` advances to the first valid local instant after it (`03:00 EDT` = `07:00:00Z`). On fall-back day, `01:30` is ambiguous, so `due_date` selects its first occurrence (`01:30 EDT` = `05:30:00Z`). If Safe Orbit ends at `2026-11-01T06:00:00Z`, the fall-back `01:30 EDT` (`05:30:00Z`) occurrence is `< ends_at` and is `SKIPPED`, whereas an occurrence resolved to `06:30:00Z` is `>= ends_at` and is `MISSED`.
4. **Completing a Daily during Safe Orbit:**
   While Safe Orbit is active, the Player completes an active `PENDING` Daily via `POST /dailies/{id}/complete` before its `due_date`. The service records `DailyHistory.status = 'COMPLETED'`, emits `daily.completed`, awards materials, increments the Daily's streak, and includes the occurrence in both numerator and denominator of consistency.
5. **Deleted Daily in per-Player aggregates:**
   A Player deletes a Daily that had 4 `COMPLETED` and 1 `MISSED` occurrences in the last 7 days, while another active Daily had 5 `COMPLETED` and 0 `MISSED`. For the deleted Daily: current streak is no longer active (`null`), `best_streak` (e.g. `4`) remains viewable, and no new occurrences are generated. For the Player's 7-day consistency: `(4 + 5) / (4 + 1 + 5 + 0) = 9 / 10` (`0.90`).

### 6. Explicit Non-Goals

- Per-Daily pauses (Safe Orbit is account-wide only).
- Retroactive pauses (backdating `starts_at` or rewriting `MISSED` history rows to `SKIPPED`).
- Streaks or consistency affecting Ship materials, hull condition, or Expedition outcomes.
- Cached or persisted streak/consistency counters.
- Tighter abuse limits (maximum duration, cooldowns, or yearly pause caps beyond the 1-hour minimum).
- Leaderboard-scale or cross-Player aggregates.
- A new persisted user-level reporting timezone setting.
