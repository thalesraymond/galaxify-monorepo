# Wiki Log

Append-only record of wiki operations. Parse with:

```sh
grep '^## \[' docs/wiki/log.md | tail -5
```

## [2026-10-31] setup | Created `docs/wiki/` with index, log, and the wiki-location decision
## [2026-10-31] record | Parallel Playwright ports and stacked layout PRs
## [2026-10-31] launch | Parallel worktrees for reconciliation tickets #223-#226

Started four independent lanes from `main` for the open unblocked reconciliation
issues. Each lane has a dedicated branch and implementer-opencode subagent:

- `feature/223-daily-awards-reconcile` → #223
- `feature/224-ship-repair-readiness` → #224
- `feature/225-expedition-launch-deduction` → #225
- `feature/226-expedition-rewards-reconcile` → #226

Tickets are coupled through the shared Downstream Reconciliation module; the
previous stacked-layout decision recommends stacking for coupled UI work. These
branches are independent for now so implementers can work in parallel, but a
merge/integrate step will likely be needed before landing. See
[`decisions/stacked-layout-prs.md`](decisions/stacked-layout-prs.md) and
[`problems/parallel-playwright-worktrees.md`](problems/parallel-playwright-worktrees.md).

## [2026-11-01] record | Fake timers must fake `performance` for bounded observations

The shared Downstream Reconciliation module measures active time with
`performance.now()`. `apps/web-frontend/src/test/fakeTimers.ts` narrowed
Vitest's `toFake` list to keep React responsive and left `performance` out, so
every bounded observation read its first fact and then froze before its 1/2/4/8
second marks. The helper now fakes `performance` too. See
[`problems/fake-timers-freeze-bounded-observations.md`](problems/fake-timers-freeze-bounded-observations.md).

## [2026-11-01] record | A module-level subscription never pauses an observation

The shared Downstream Reconciliation module counts visible observers as the
only thing that keeps reads running. The Daily award adapter followed its
round's phase with a module-level `subscribe`, so `hasObserver` was
permanently true and pending observations never paused while no view
displayed the affected Ship balance (spec §3.2). The module now has a
phase-only seam (`subscribeToPhase`), the completed row is the visible
observer, and a completion after a delayed round restarts the bounded budget
instead of being swallowed by the expired one. See
[`problems/module-level-subscription-never-pauses-observations.md`](problems/module-level-subscription-never-pauses-observations.md).

## [2026-11-01] record | Serial workflow and Ship repair observation tests

The user authorized a serial issue → review → PR → green CI → merge loop and
approved mocked-HTTP UI and public observation/coordinator APIs with controlled
clocks as test seams for #224. The partial Ship repair migration is recorded at
galaxify-monorepo@535e41428b38cf25606f2c1c4d74ab50acffd576; review identified
that resuming a hidden tab can incur up to 250 ms of visibility polling before
active time accrues, and singleton observations must be cleared before fake
timers are restored to isolate tests. Completion and verification remain subject
to review and CI.

## [2026-11-01] cleanup | Remove unused Ship readiness probe

Review of galaxify-monorepo@89969b59acbbaec96f431b84280e50e07d98dcc2 found
the Ship API readiness probe was referenced only by its dedicated tests. Removed
the obsolete probe and those tests; the Ship API, query, and panel tests, full
unit suite, formatting, typecheck, lint, and production build passed. Full browser
verification remains for CI because Firefox and WebKit are unavailable locally.

## [2026-11-01] record | Locked Playwright verification and reconciliation navigation

At galaxify-monorepo@dfb2577db9d07c3f3dd0cf6340c3f0ff8df6923d, a locked
install corrected the stale Playwright version. Full verification reached the
cross-browser gate: Firefox passed, but WebKit and mobile WebKit could not
launch because host libraries were missing. See the
[problem note](problems/playwright-lock-install-mismatch.md),
[subsystem map](subsystems/downstream-reconciliation.md), and
[subsequent ticket decision](decisions/bounded-reconciliation-tickets.md).
This supersedes the earlier assumption that Firefox and WebKit were unavailable:
Firefox ran successfully, and the WebKit failure reported host libraries.
Issue #224 release was blocked by the implementer's push restriction; no PR
was created and no merge was performed in this task.

## [2026-11-01] merged | Expedition launch deduction

Issue #225 (PR #262, galaxify-monorepo@6ec832c) moved launch deduction onto the
shared module with a pre-submit baseline, session-owned expectation, navigation
resume, Retry, and session clearing. Review strengthened two tests that could
not detect success-time baselines or retained-data confirmation; the race and
the QueryClient route seam are recorded in
[`problems/reconciliation-baseline-capture.md`](problems/reconciliation-baseline-capture.md).
Full frontend gate passed in CI in 6m07s. Resolution reward remains on the local
scheduler for #226.

## [2026-11-01] merged | Expedition rewards across views

Issue #226 (PR #264, galaxify-monorepo@7a2e880) moved reward observation onto
the shared module, retained a pre-resolution Ship snapshot validated by
`updated_at < result.created_at`, registered from the overview, detail, and
Dashboard, and removed the last local probe scheduler. History deliberately
does not discover rewards. Review rejected `as unknown as` in E2E and required
pre-mounted and already-rewarded baseline cases plus two independent pending
identities; all landed in `01f695f`. Coverage mode exposed an unrelated
focus/`aria-current` race, stabilized in `0906a5e` and recorded in
[`problems/split-ui-settlement-assertions.md`](problems/split-ui-settlement-assertions.md).
Full frontend gate passed in CI in 5m50s.

## [2026-11-01] merged | Balance-dependent action gate

Issue #227 (PR #266, galaxify-monorepo@a95db7b) added a session registry of
pending Daily award keys and a Ship gate hook that observes those keys, closes
Repair/Launch while awards update, and releases only after a successful
authoritative Ship read following expiry. Review found and fixed two lifecycle
bugs: same-key retries reusing an approval, and generation reuse after the last
key settled. The fix uses monotonic session generations and a session-owned
one-shot read; see
[`problems/reconciliation-approval-generations.md`](problems/reconciliation-approval-generations.md).
Full frontend gate passed in CI in 5m50s. Cross-flow verification remains #228.

## [2026-11-01] merged | Reconciliation consolidation

Issue #228 (PR #268, galaxify-monorepo@268352d) completed the Downstream
Reconciliation migration: shared session generations guard Daily, repair,
launch, result, and reward callbacks; the Ship seam rejects cancelled/reverted
or command-superseded reads; the gate pauses hidden/offline; and a combined
real-caller suite plus a Chromium journey cover the flows together. Review found
and fixed a retained-cache publication path in `observeShip`; see
[`problems/tanstack-revert-retained-cache.md`](problems/tanstack-revert-retained-cache.md).
Full frontend gate passed in CI in 5m58s. Remaining non-blocking risk: hiding a
gate surface can abort a Ship read another observation joined; the round retries.

## [2026-11-13] record | Expedition launch deduction observed in the Ship slot

Issue #290 (`feat/290-expedition-after-hours`) pairs launch planning with the
shared `ShipStatusPanel` on `/expeditions` and moves the launch deduction's
visible observer into `LaunchDeductionSync`, mounted in the panel's
`materialsSync` slot; `ExpeditionOverview` no longer owns that observation.
The same change tightened launch readiness to the authoritative quote
(investment match, non-placeholder, settled, eligible, `blocker == null`),
made pre-launch revalidation failures observable via `refetchQueries`
`throwOnError` so a failed read cannot be launched from retained cache, and
kept mission facts plus the timeline on `ResultPending` while a typed result
is still missing. See the appended note in
[`subsystems/downstream-reconciliation.md`](subsystems/downstream-reconciliation.md).

## [2026-11-14] refactor | Deepened Downstream Reconciliation and Balance Gate

Architectural deepening (ADR-0014) consolidated scoped expectation stores,
duplicate conflict policies (`resume`, `once-per-session`,
`replace-when-settled`, `restart`), atomic `publish -> isSatisfied` metadata
evaluation, `SessionGuard` (`captureDownstreamSession` / `useDownstreamSession`),
an injectable `ReconciliationEnvironment` seam (`createTestReconciliationEnvironment`),
and the full Balance Gate state machine (`gatesBalance` / `useBalanceGate`) inside
`apps/web-frontend/src/shared/reconciliation/downstreamReconciliation.ts`. Removed
`balanceGate.ts` and eliminated module-level `Map`/listener/controller state from
`dailyAwardObservation.ts`, `expeditionRewardObservation.ts`,
`launchDeductionObservation.ts`, and `useShipBalanceGate.ts`. Updated
`docs/specs/web-frontend.md` §3.4, `CONTEXT.md`, and
[`subsystems/downstream-reconciliation.md`](subsystems/downstream-reconciliation.md).

## [2026-11-14] verify | After hours frontend redesign verification (#292)

Completed verification and cleanup for the After hours redesign (`#292` under epic `#285`) on branch `feat/292-verify-after-hours-redesign`:

- **Legacy cleanup**: Removed 17 unused `--color-*` aliases and `--radius-panel` / `--radius-logbook` from `apps/web-frontend/src/shared/styles/tokens.css`, removed unused `tone` prop and `.on-light` rules from `PageHeader`, and removed orphaned `apps/web-frontend/src/features/ship/pages/ShipPage.*`.
- **Docs & design system alignment**: Reconciled `apps/web-frontend/DESIGN.md` (including `pyftsubset` Inter font provenance), `docs/specs/frontend-redesign.md`, `docs/specs/web-frontend-delivery.md`, `docs/specs/web-frontend-phase1-release-evidence.md`, and `docs/specs/web-frontend-accessibility-checklist.md` against base commit `galaxify-monorepo@f9339d1`.
- **Verification & performance fixes**: Fixed 320 px horizontal reflow overflow on `AppErrorBoundary` (`min-width: 0; overflow-wrap: anywhere`) with route error-boundary checks shared via `e2e/route-error-boundary.ts`, added `DailyRow` `640`/`641` px breakpoint checks in `e2e/dailies-layout.spec.ts`, updated `e2e/real-stack-smoke.spec.ts` to match shipped forms and regions, refreshed `ship-reflow-chromium-linux.png` (`320×1091 -> 320×1031`), subsetted `inter.woff2` (`350,352 B -> 67,792 B` source, `67.79 kB` built), and adjusted `DashboardDailiesPanel` `.loading` min-height (`18rem -> 8.75rem`) to restore authenticated Dashboard Lighthouse (`0.84 -> 0.95`, LCP `4.4 s -> 2.9 s`, CLS `0.070 -> 0`).
- **Automated results**: `npm run verify` (426 unit/integration tests, 6 orchestration tests, `api:check`, `bundle:check`, E2E/mock/cross-browser/a11y/visual, `/login` Lighthouse `0.98`), `npm run perf:dashboard` (`0.95`), and `real-stack-smoke` (Chromium against `make dev`) all pass. The human-only native screen-reader smoke (VoiceOver/Safari or NVDA/Chrome-or-Firefox) was **not performed** and blocks closing `#292`.

## [2026-11-15] specify | Approved password-change contract (#332)

The maintainer confirmed all three authentication/session decisions on issue
#332, and the approved contract is now recorded in
[`docs/specs/user-service.md`](../specs/user-service.md) section 9: an
authenticated `POST /users/me/password` that requires the current password,
reuses the signup new-password rules, and atomically persists the new hash
while revoking every refresh-token family (including the caller's) with no
replacement session. The contract is approved but not implemented; the
section records the account-wide serialization boundary and the acceptance
criteria the implementation must prove, including deterministic
real-database concurrency tests.

Refresh revocation is not instant JWT revocation: access tokens are verified
locally via EdDSA/JWKS under ADR-0003, so already-issued access JWTs remain
valid until their normal expiry, at most 15 minutes past the
credential-change boundary. Denylists and signing-key rotation were
explicitly left out of scope, preserving independent service verification at
the cost of a bounded residual access window.

## [2026-11-15] record | Approved (not implemented) ship snapshot revision contract for #324

[ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md) records the
approved contract ordering `ShipStatusUpdated` snapshots by a per-Ship
aggregate revision: version 2 payloads carry a strictly-increasing revision,
the Expedition cache applies only strictly-newer revisions (lower/equal are
no-ops, legacy v1 acknowledged), and existing Ships get a resumable
revision-1 baseline backfill published through the shared outbox during a
coordinated maintenance cutover. Phase 1 revision-blind upsert remains the
delivered baseline until #324 lands.

## [2026-11-16] specify | Approved (not implemented) scheduled outbox relay for #322

[ADR-0016](../adr/0016-scheduled-outbox-relay.md) records the approved
contract for idle outbox delivery: four per-database Azure Container Apps
scheduled Jobs on a one-minute cron, each holding only its own service
database credentials, reusing `OutboxBatch`/`OutboxDrainer` and bounded
`FOR UPDATE SKIP LOCKED` batches (50 rows, max 20 batches, 45-second budget,
3 consecutive failures with capped full-jitter backoff, bounded SIGTERM
cleanup). At-least-once semantics are explicit: publish-then-crash may replay
events with stable `event_id`/`request_id`/`occurred_at`/payload for
transactional consumer dedupe, and failed publications stay `PENDING`. The
two-minute commit-to-broker-ack objective applies only under healthy,
within-capacity conditions. The HTTP-triggered drain (ADR-0004) remains the
delivered baseline until implementation ticket #334 ships; recovery evidence
is #347, DLQ/replay #336, metrics #338.

## [2026-12-17] implement | Scheduled per-database outbox relay (#334)

Implemented [ADR-0016](../adr/0016-scheduled-outbox-relay.md) in `pkg/events` (`DrainResult` / `DrainBatch`), `workers/outbox-relay` (bounded 50-row batches, 20-batch cap, 45s budget, 3 consecutive failure limit with 1s/2s full-jitter backoff, SIGTERM handling, and PostgreSQL integration test), `deploy/aca/jobs/outbox-relay-{user,daily,ship,expedition}.yaml`, and local 60s orchestration in `scripts/dev.mjs`.

## [2026-12-17] specify | Approved (not implemented) Safe Orbit, streak, and consistency contract for #329

[ADR-0022](../adr/0022-safe-orbit-streaks-and-consistency.md) and
[`docs/specs/daily-service.md`](../specs/daily-service.md) record the approved
contract for Safe Orbit, streaks, and consistency: account-wide half-open
instant pause intervals `[starts_at, ends_at)` (1-hour minimum, optional
`ends_at`, no retroactivity), `DailyHistory.status = 'SKIPPED'` with
occurrence-time (`due_date`) evaluation in `workers/daily-cron` and source-side
suppression of `daily.missed`, per-Daily streaks in the Daily's persisted
`time_zone` (`SKIPPED` freezes, `MISSED` resets), and read-time consistency
`completed / (completed + missed)` per-Daily and per-Player over rolling 7- and
30-day windows (browser-detected reporting timezone, deleted Dailies included in
per-Player aggregates). Verified `CONTEXT.md` glossary entries (`Safe Orbit`,
`Streak`, `Consistency`) match the specification. Approved contract, not
implemented; downstream implementation is tracked in #341, #350, and #351.

## [2026-12-17] implement | Bounded delayed consumer retries for #325

[ADR-0018](../adr/0018-bounded-consumer-retries.md) records the implemented
bounded delayed consumer retry design in `pkg/events` and service consumers:
explicit `Retryable`/`NonRetryable`/`IsRetryable` classification seam with
fail-closed defaults (transient PostgreSQL SQLSTATEs and `NewIdempotentHandler`
tx lifecycle errors retryable; malformed JSON/UUIDs, `22xxx`/`23xxx` SQLSTATEs,
unmarked domain errors, and unregistered routing keys dead-lettered immediately),
per-service fixed-TTL wait queues (`<service>.retry`, `<service>.retry.tier.<1..N>`,
`<service>.retry.wait.<1..N>`) with default `1s/5s/15s/60s/180s` schedule,
publisher-confirmed retry handoff (`ConfirmedRetryPublisher` via
`WithRetryChannelOpener` wired in `daily-service`, `ship-service`, and
`expedition-service`), `ship-service` missing-Ship `pgx.ErrNoRows` wrapped as
`events.Retryable`, and graceful-shutdown requeue without budget burn.
Verified across unit tests, all 8 Go workspace modules, and real
PostgreSQL + RabbitMQ integration tests (`TestBoundedConsumerRetriesIntegration`).

## [2026-12-17] specify | Approved (not implemented) authenticated SSE player notifications for #328

[ADR-0021](../adr/0021-authenticated-sse-player-notifications.md) records the
approved contract for one-way Player event streaming: `fetch()` +
`ReadableStream` SSE (no WebSockets, no native `EventSource`, zero URL tokens)
hosted on a dedicated stateless `apps/notification-service`
(`GET /events/stream`), using per-replica exclusive auto-delete RabbitMQ queues
(`notifications.replica.<instance-id>`, no `x-dead-letter-exchange`) bound to
`galaxify.events`. Streams authenticate via `sharedhttp.AuthHandshake.RequireAuth`
(EdDSA/JWKS, ≤ 15-min residual validity aligned with #332), enforce `sub`
isolation, emit non-authoritative `player.changed` hints, use
refetch-on-reconnect with jittered backoff and silent fallback to
`DownstreamReconciliation`, and disconnect slow clients on a bounded 16-event
channel. Approved contract, not implemented; delivery belongs to #340 (backend)
and #349 (frontend).

## [2026-12-17] specify | Approved (not implemented) Ship progression and zero-hull recovery for #330

[ADR-0023](../adr/0023-ship-progression-and-zero-hull-recovery.md) records the
approved contract for Ship progression, budgeted repairs, and zero-hull
recovery: `POST /ships/upgrade` raises `level` (`1..5`) by `+1` via direct
material spending (`50 * 2^(level - 1)`), granting `+5%` multiplicative
Expedition success bonus per level above `1` (capped at `0.95`). `POST
/ships/repair` retains `[3..8]` randomized hull restoration per material, adds
optional `{"materials_budget": N}` (preserving empty-body compatibility), and
stops rolling at `hull == 100` without deducting unspent budget. Dailies,
repairs, and upgrades remain available at `hull_health == 0`, while
`EvaluateLaunch` blocks `0`-hull launches with `EXPEDITION_HULL_ZERO` (`422`).
Phase 1 behavior remains the delivered baseline until #342, #343, and #344
land.

## [2026-12-17] specify | Approved (not implemented) expedition funding state machine for #323

[ADR-0017](../adr/0017-expedition-funding-state-machine.md) records the approved
authoritative Expedition funding protocol: `POST /expeditions/launch` inserts
`FUNDING_PENDING` (`resolve_at = NULL`, provisional cached `success_chance`,
occupying `expeditions_current_idx`) and stages `expedition.funding_requested`
(v1). `ship-service` serializes spending against `POST /ships/repair`,
deduplicates by `expedition_id` in `expedition_funding_ledger`, and settles in
one atomic conditional debit: emitting `expedition.funding_confirmed` +
`ship.status_updated` (v2, ADR-0015 revision bump) on success, or
`expedition.funding_rejected` (`INSUFFICIENT_MATERIALS`, no Ship write/revision
bump) on insufficient materials. `IN_FLIGHT` anchors `resolve_at` at
confirmation time and overwrites `success_chance` from authoritative
`hull_health`; `FUNDING_REJECTED` frees the active slot without triggering
`EXPEDITION_COOLDOWN`. Phase 1 immediate `IN_FLIGHT` launch remains the
delivered baseline until #335 (`ship-service`), #348 (`expedition-service` /
`expedition-worker`), and #355 (`web-frontend`) ship.

## [2026-12-17] specify | Approved (not implemented) cooperative Fleet goals and membership (#333)

[ADR-0024](../adr/0024-cooperative-fleet-goals-and-membership.md) records the
approved cooperative Fleet MVP contract for `#333` (part of `#321`):
hosted in `apps/expedition-service` (`internal/fleet`) and
`workers/expedition-worker`, with 1–5 member invite-only Fleets (single-use
7-day invite codes, uniform `404 FLEET_INVITATION_INVALID`), automatic
longest-tenure ownership transfer, `user.deleted` cleanup, `UNIQUE (user_id)`
one-Fleet eligibility, `daily.completed` attribution by `env.OccurredAt` with
departure preservation, fixed 7-day goal windows (`target_progress = 15`,
`reward_materials = 25`), private non-extending Safe Orbit (`#329`)
interaction, non-punitive `FAILED` expiry, and `ship-service`
`fleet_reward_ledger` + `deleted_users` tombstone idempotency. Chat, trading,
pooled spending, rankings, and public discovery are excluded. Downstream
implementation is tracked in `#346`, `#354`, and `#357`.

## [2026-12-17] implement | Propagate W3C trace context across HTTP, outbox, and RabbitMQ (#326)

Implemented `pkg/telemetry`, `sharedhttp.TracingMiddleware` + `sharedhttp.NewSlogHandler`,
ambient-span-isolated `OutboxDrainer.Drain` with `outbox.drain` Span Links,
AMQP `Publisher`/`Subscriber` W3C propagation and sibling retry links,
migrations and `sqlc` updates across all 4 services and 2 workers, Jaeger in
`docker-compose.yml`, and [ADR-0019](../adr/0019-distributed-trace-context-propagation.md).

## [2026-12-21] implement | Serialize Ship spending and add idempotent expedition funding (#335)

Added `pkg/events/expedition_funding.go` (`ExpeditionFundingRequested`,
`ExpeditionFundingConfirmed`, `ExpeditionFundingRejected` v1 contracts + event
type/reason constants and unit tests). In `apps/ship-service`, added Goose
migration `007_expedition_funding_ledger.sql`, `GetByUserForUpdate`,
`DeductMaterialsIfSufficient`, balance-guarded `Repair`, and
`funding_ledger.sql` queries regenerated with `sqlc v1.31.1`; updated
`ship.Manager.Repair` to lock the Ship row via `GetByUserForUpdate`; implemented
and registered `expedition.funding_requested` consumer with double-checked
`expedition_funding_ledger` idempotency (preserving legacy `expedition.launched`
for rollout compatibility); and added PostgreSQL concurrency, race, replay,
rejection, conflict, and rollback integration tests in
`apps/ship-service/internal/ship/ship_integration_test.go`. Downstream `#348`
and `#355` remain pending.

## [2026-12-21] implement | Suspend missed-Daily penalties during Safe Orbit (#341)

Implemented account-wide Safe Orbit interval persistence (`007_safe_orbit.sql`,
mirrored in `workers/daily-cron/sql/schema/schema.sql`), `GET /safe-orbit`,
`POST /safe-orbit`, and `POST /safe-orbit/exit` with `users_cache FOR UPDATE`
concurrency serialization and 1-hour minimum duration enforcement,
`DailyHistory.status = 'SKIPPED'` with optional `GET /dailies/history?status=`
filtering (`DailyHistoryStatus` in `docs/openapi/daily-service.yaml`), and
occurrence-time `[starts_at, ends_at)` evaluation in `workers/daily-cron`
(skipping `GetDamageAmount` and `daily.missed` outbox staging when paused).
Read-time streaks/consistency (`#350`) and frontend UI (`#351`) remain pending.

## [2026-12-21] implement | Fleet membership and contribution accounting (#346)

Implemented the #346 slice of [ADR-0024](../adr/0024-cooperative-fleet-goals-and-membership.md)
in `apps/expedition-service` and `workers/expedition-worker`:
`008_fleet_domain.sql` (all 6 Fleet tables, mirrored in
`workers/expedition-worker/sql/schema/schema.sql`), `sql/queries/fleet.sql` and
`DeleteShipCache` with regenerated `sqlc` code, `internal/fleet` (name
validation, atomic initial 7-day `ACTIVE` goal, `1..5` capacity enforced under
`FOR UPDATE`, single-use 7-day invite codes never burned on failed redemption,
uniform `ErrInvitationInvalid`, longest-tenure owner transfer with
`joined_at ASC, user_id ASC` tie-break and lock-re-read race safety, last-member
disband transitioning `ACTIVE` goal to `FAILED` and revoking open invites,
`KickMember` authorization, `StartGoal`), and idempotent `user.deleted` and
`daily.completed` consumers wired in `apps/expedition-service/main.go` with
fail-closed ADR-0018 retry classification (consumers return plain wrapped
errors and rely on `pkg/events.IsRetryable` so only transient SQLSTATEs,
`context.DeadlineExceeded`, `net.Error`, and explicit
`fleet.ErrConcurrentMembershipChange` retry while invalid payloads, unmarked
errors, and non-transient SQLSTATEs fail closed to DLX). Goal completion, reward
staging, `fleet.goal_resolved`/`fleet.reward_granted` events, and expiry sweep
remain deferred to #354; HTTP handlers, OpenAPI, and frontend UI remain
deferred to #357.

## [2026-12-21] refactor | Deepen Player Account lifecycle in user-service (#397)

Introduced `apps/user-service/internal/account` (`Manager`, `Account`,
`RegisterInput`, sentinel errors `ErrNotFound`/`ErrEmailTaken`/`ErrUsernameTaken`/`ErrInvalidCredentials`,
and transactional `user.created`/`user.deleted` outbox staging with request-ID
and W3C trace propagation). Refactored `RegistrationHandler` and `MeHandler`
to depend on narrow handler-owned interfaces (`AccountRegistrar`,
`AccountService`) without SQL/tx/`pgx`/`pgconn` leaks on the account seam
(`pgtype.UUID` remains in `registration.go` and `me.go` strictly for
out-of-scope `SignupVerifier` and `PasswordChanger` per Q2), while preserving
`session` and `verification` boundaries, OpenAPI conformance, and existing HTTP
contracts — with `PATCH /users/me` intentionally aligning missing-row handling
(`ErrNotFound`) from `500 INTERNAL_ERROR` to `401 AUTH_INVALID_TOKEN` to match
`GET /users/me` and `docs/openapi/user-service.yaml`. Added **Player Account**
to `CONTEXT.md`.

## [2026-12-21] verify | Cross-service key rotation and failure scenarios (#339)

Added `apps/user-service/internal/handler/rotation_integration_test.go`
(`//go:build integration`) exercising multi-replica `user-service` HTTP servers
(`Keyring`, `JWKSHandler`, `SessionHandler`, `MeHandler`) and downstream
`sharedhttp.AuthHandshake` + `auth.SimpleJWKSCache` verifiers against real
PostgreSQL (`pkg/pgtest`): concurrent signing across replicas during rotation
with overlap and `ForceRefresh` (periodic reload and `/users/me` miss-reload),
concurrent random-`kid` floods bounded by `singleflight` + cooldown,
mid-overlap restart, `verify_until` expiry + downstream TTL rejection (`401
AUTH_UNKNOWN_KID`), emergency revocation (`--kid` and `--active`) with `POST
/auth/refresh` recovery, transient `user_db` and sustained JWKS (HTTP 503 and
connection refused) outages with stale fallback and `500 AUTH_KEY_FETCH_FAILED`
for unknown `kid`s, and secret-free operational output across `slog` (including
`SimpleJWKSCache` stale-key warnings), compiled `user-service keys` CLI
stdout/stderr (before/after rotate/revoke and error paths), JWKS JSON, and HTTP
401/500 error responses (including `POST /auth/refresh` `401` and malformed JWTs).
Confirmed `apps/daily-service/main.go`, `apps/ship-service/main.go`, and
`apps/expedition-service/main.go` use `auth.NewSimpleJWKSCache(jwksURL)` with
ADR-0020 defaults (`5m` max TTL, `10s` cooldown).

**Defect uncovered and fixed during review**: `Keyring.GetKey`
(`apps/user-service/internal/keys/keyring.go`) did not record `lastReloadErr`,
so during a `user_db` outage inside the 10s `minRefreshInterval` cooldown,
unknown-`kid` requests returned `401 AUTH_UNKNOWN_KID` instead of `500
AUTH_KEY_FETCH_FAILED` (unlike `SimpleJWKSCache`). Fixed `Keyring` to preserve
`lastReloadErr` across cooldown and clear it on successful `Reload`, with unit
and non-zero-cooldown integration regression tests.

## [2026-12-22] feat | Asynchronous contract validation and adversarial sequences (#337)

Added embedded Draft 2020-12 JSON Schemas (`pkg/events/schemas/*.json`,
`additionalProperties: false`, format assertions via
`github.com/santhosh-tekuri/jsonschema/v6`) for `envelope.v1`, all 7 Phase 1
events (`ship.status_updated` v1 legacy & v2), and the landed
`expedition.funding_*` v1 events (#335), canonical valid/invalid fixtures under
`pkg/events/testdata/fixtures/`, `DefaultSchemaValidator()`, and opt-in
`WithSchemaValidation` on `NewIdempotentHandler`. Wired
`WithSchemaValidation` across all production consumers in `daily-service`,
`ship-service`, and `expedition-service`. Extended unit and integration suites
covering `Publisher.Publish` contract parity, `env.EventType != routingKey`,
schema rejections to `galaxify.dead_letters` on attempt 1, duplicate delivery,
reordered provisioning (`daily.completed` and `expedition.launched` before
`user.created`, `user.created` after `ship.status_updated` v2), newer-then-older
snapshots, and restart redelivery (pre-commit shutdown requeue without retry
budget burn and post-commit/pre-Ack deduplication). Documented in
`docs/specs/cross-cutting.md` and `docs/specs/idempotent-consumer-pipeline.md`.

## [2027-01-01] implement | Safe dead-letter inspection and targeted replay (#336)

Added `pkg/events/dlq.go` (+ `dlq_test.go`) and operator-only CLI module
`workers/dlq-replay` (+ `main_test.go`, `dlq_integration_test.go`), registered
in `go.work` and `Makefile`, complementing ADR-0009 Phase 1 Shovel replay.
Enforces read-only `inspect` default (bounded `ch.Get(queue, false)` closing
without `Ack`/`Nack`), `--dry-run=true` replay default requiring `--execute`
plus an explicit selector (exact `--confirm <N>` match for `--all`), dot-safe
`x-origin-queue` / `x-death[0].queue` target routing to `<service>.retry`
(fallback `galaxify.events`), `x-retry-count` reset to `0`,
`x-replayed-at`/`x-replay-id` stamping, ack-after-confirm, no mid-loop
`Nack(false, true)`, 30-day (`720h`) retention guard, malformed skip/purge
handling, and allowlist-based PII redaction. Updated ADR-0009 addendum and
`docs/specs/cross-cutting.md`.

## [2027-01-02] implement | Event-delivery health metrics and local trace walkthrough (#338)

Extended `pkg/telemetry` (`Setup`, `WithMetricReader`, `PrometheusHandler`,
`RegisterMetricsRoute`) to configure an OpenTelemetry `MeterProvider` with an
in-memory Prometheus exporter (zero network I/O, fresh registry per `Setup`,
`WithoutScopeInfo()`) and optional OTLP/HTTP push gated strictly on
`OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` when `OTEL_SDK_DISABLED != "true"`.
Added `pkg/events/metrics.go`, `WithDrainerServiceName`, and
`RegisterOutboxMetrics` (2s callback timeout, 0 on empty outbox, error omits
fake zeros) covering all 6 low-cardinality metrics (`galaxify_outbox_pending_count`,
`galaxify_outbox_oldest_pending_age_seconds`,
`galaxify_outbox_publish_duration_seconds`,
`galaxify_outbox_publish_failures_total`,
`galaxify_event_consumer_retries_total`, `galaxify_event_dlq_messages_total`),
skipping `/metrics` in `OutboxDrainer.DrainAfterRequest`, and normalizing
unregistered routing keys to `event_type="unknown"` on DLQ metrics. Added
`CountAndOldestPendingOutbox` sqlc query, `GET /metrics` route, and
`WithDrainerServiceName` across all 4 HTTP services (`user`, `daily`, `ship`,
`expedition`) and wired `WithDrainerServiceName` in `workers/daily-cron`,
`workers/expedition-worker`, and `workers/outbox-relay` (`cfg.ServiceName`).
Documented metric schema, ADR-0016-aligned thresholds, and the runnable local
Daily-to-Ship trace + RabbitMQ outage/recovery walkthrough in
`docs/specs/cross-cutting.md`.
