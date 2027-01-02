# Agent Wiki

Long-lived working memory for agents working in this repository. It survives
sessions and context compaction; it is not product documentation.

**Read this first.** Before making a decision, read the pages linked below.
When you learn something durable, update every page it touches and append an
entry to [`log.md`](log.md).

This wiki complements, and does not replace, [`docs/adr/`](../adr/) and
[`docs/specs/`](../specs/).

## Conventions

- This repository is **public**. Never write secrets, credentials, personal
  data, private URLs, or local absolute paths here. Write only what is safe to
  publish.
- One topic per page. File names are kebab-case inside a type folder:
  - `decisions/` — choices and their rationale
  - `problems/` — recurring failures and their fixes
  - `subsystems/` — how a part of the codebase works
  - `preferences/` — user and team working preferences
- Cite sources; never copy them. Cite commits as `galaxify-monorepo@<sha>`.
- Write history, not the present: date every claim. When something changes, add
  a new dated claim and mark the old one superseded; do not rewrite it.
- `log.md` is append-only:
  `## [YYYY-MM-DD] <verb> | <title>`.

## Decisions

- [Event-delivery health metrics and local trace walkthrough (#338)](../specs/cross-cutting.md) —
  On 2027-01-02, #338 extended `pkg/telemetry.Setup` with an OpenTelemetry
  `MeterProvider` (in-memory Prometheus reader served on `GET /metrics` across
  all 4 HTTP services, excluded from OpenAPI and `DrainAfterRequest`; optional
  OTLP/HTTP metric push gated strictly on `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`
  so local Jaeger `:4318` receives zero `/v1/metrics` pushes), instrumented all
  6 low-cardinality delivery metrics (`galaxify_outbox_pending_count`,
  `galaxify_outbox_oldest_pending_age_seconds`,
  `galaxify_outbox_publish_duration_seconds`,
  `galaxify_outbox_publish_failures_total`,
  `galaxify_event_consumer_retries_total`, `galaxify_event_dlq_messages_total`)
  in `pkg/events` with `CountAndOldestPendingOutbox` across all 4 services and
  `WithDrainerServiceName` across all services/workers, and documented
  ADR-0016-aligned thresholds plus the runnable local Daily-to-Ship trace and
  RabbitMQ outage/recovery walkthrough in `docs/specs/cross-cutting.md`.
- [Dead-letter inspection and targeted replay CLI (ADR-0009 addendum)](../adr/0009-dead-letter-and-alternate-exchanges.md) —
  On 2027-01-01, #336 added `pkg/events/dlq.go` and the operator-only CLI
  `workers/dlq-replay` (registered in `go.work` and `Makefile`, no HTTP admin
  API) with read-only `inspect` default, `--dry-run=true` replay default,
  explicit selectors (`--all --confirm <N>` count-checked before mutating),
  dot-safe `x-origin-queue` → `x-death[0].queue` routing to `<service>.retry`
  (falling back to `galaxify.events`), `x-retry-count` reset to `0`,
  `x-replayed-at`/`x-replay-id` stamping, ack-after-confirmed-republish,
  30-day (`720h`) retention guard, malformed skip/purge controls, and
  allowlist-based PII redaction.
- [Asynchronous contract validation (#337)](../specs/cross-cutting.md) —
  On 2026-12-22, #337 added embedded Draft 2020-12 JSON Schemas
  (`pkg/events/schemas/`, `additionalProperties: false`, compiled via
  `github.com/santhosh-tekuri/jsonschema/v6` with format assertions) for
  `envelope.v1`, all 7 Phase 1 events (`ship.status_updated` v1 legacy & v2),
  and the landed `expedition.funding_*` v1 contracts (#335), plus opt-in
  `WithSchemaValidation(DefaultSchemaValidator())` wired on all production
  consumers (`daily-service`, `ship-service`, `expedition-service`).
  Envelope/payload version mismatches, `env.EventType != routingKey`, and
  schema violations fail closed as `NonRetryable` -> `galaxify.dead_letters`
  on attempt 1.
- [Overlapping signing-key rotation (ADR-0020)](../adr/0020-overlapping-signing-key-rotation.md) —
  On 2026-12-21, #339 added the `//go:build integration` cross-service test
  suite in `apps/user-service/internal/handler/rotation_integration_test.go`
  exercising multi-replica `user-service` + downstream `sharedhttp.AuthHandshake`
  / `auth.SimpleJWKSCache` across concurrent rotation/overlap/`ForceRefresh`,
  random-`kid` flood bounds, restart, expiry, emergency revocation + refresh
  recovery, `user_db` and sustained JWKS outages, and secret-free operational
  output; fixed `Keyring.GetKey` to preserve `lastReloadErr` during cooldown
  (matching `SimpleJWKSCache`); confirmed `daily-service`, `ship-service`, and
  `expedition-service` use `auth.NewSimpleJWKSCache(jwksURL)` with ADR-0020
  defaults (`5m` max TTL, `10s` cooldown).
- [Cooperative Fleet goals and membership (ADR-0024)](../adr/0024-cooperative-fleet-goals-and-membership.md) —
  On 2026-12-17, #333 approved the cooperative Fleet MVP inside
  `apps/expedition-service` (`internal/fleet`) and `workers/expedition-worker`:
  invite-only 1–5 member Fleets, automatic longest-tenure owner transfer,
  completion-time `daily.completed` attribution, private non-extending Safe
  Orbit interaction, non-punitive 7-day goal failure, and `ship-service`
  `fleet_reward_ledger` + `deleted_users` idempotency; approved contract, not
  implemented *(superseded for #346 scope on 2026-12-21)*. On 2026-12-21, #346
  implemented the `008_fleet_domain.sql` schema (mirrored in
  `workers/expedition-worker`), `internal/fleet`
  lifecycle/membership/invitation/goal-start module, and idempotent
  `user.deleted` and `daily.completed` consumers in `apps/expedition-service`
  (goal completion/rewards/events/expiry remain in #354; HTTP/OpenAPI/UI remain
  in #357).
- [Expedition funding state machine (ADR-0017)](../adr/0017-expedition-funding-state-machine.md) —
  On 2026-12-17, #323 approved the authoritative single-step Expedition funding
  protocol (`FUNDING_PENDING` → `IN_FLIGHT | FUNDING_REJECTED`), `expedition_id`
  Ship funding ledger, nullable `resolve_at` anchored at confirmation,
  authoritative `hull_health` recalculation, and three-event contract; approved
  contract, not implemented (tracked in #335, #348, #355). Superseded for #335
  on 2026-12-21: #335 implemented the `pkg/events` v1 funding contracts,
  `ship-service` `expedition_funding_ledger` (`007_expedition_funding_ledger.sql`),
  `FOR UPDATE` spending serialization with conditional debits, and
  `expedition.funding_requested` consumer (keeping legacy `expedition.launched`
  registered during rollout); #348 and #355 remain pending.
- [Ship progression, upgrade costs, and zero-hull recovery (ADR-0023)](../adr/0023-ship-progression-and-zero-hull-recovery.md) —
  On 2026-12-17, #330 approved direct-spend Ship levels `1..5` (`50 *
  2^(level - 1)` cost curve, `+5%` multiplicative Expedition success bonus per
  level above 1, `0.95` cap), budgeted stop-at-full-hull `[3..8]` repairs
  (#342), and zero-hull recovery (`EXPEDITION_HULL_ZERO` pre-check blocker,
  Dailies/repairs/upgrades allowed at `0` hull); approved contract, not
  implemented.
- [Safe Orbit, streaks, and consistency (ADR-0022)](../adr/0022-safe-orbit-streaks-and-consistency.md) —
  On 2026-12-17, #329 approved account-wide Safe Orbit pause intervals
  (`[starts_at, ends_at)`, `SKIPPED` history outcome, no `daily.missed`
  emission, 1-hour minimum, no retroactivity), per-Daily streaks (`SKIPPED`
  transparent), and read-time consistency (`completed / (completed + missed)`
  over rolling 7- and 30-day windows); approved contract, not implemented
  (superseded for Safe Orbit backend/worker by `#341` below).
  On 2026-12-21, #341 implemented Safe Orbit persistence (`007_safe_orbit.sql`,
  mirrored in `workers/daily-cron`), `GET /safe-orbit`, `POST /safe-orbit`,
  `POST /safe-orbit/exit`, `SKIPPED` history outcome + optional `status`
  filter, and occurrence-time suspension in `workers/daily-cron`
  (galaxify-monorepo@d334164). Read-time streaks/consistency (`#350`) and
  frontend UI (`#351`) remain pending.
- [Authenticated SSE player notifications (ADR-0021)](../adr/0021-authenticated-sse-player-notifications.md) —
  On 2026-12-17, #328 approved `fetch()`-based SSE over HTTP hosted on a
  dedicated stateless `apps/notification-service` (`GET /events/stream`), with
  per-replica exclusive auto-delete RabbitMQ queues, non-authoritative
  `player.changed` hints, refetch-on-reconnect, bounded slow-client buffers,
  and silent fallback to `DownstreamReconciliation`; approved contract, not
  implemented (deferred to #340 and #349).
- [Distributed trace context propagation (ADR-0019)](../adr/0019-distributed-trace-context-propagation.md) —
  On 2026-12-17, #326 implemented W3C `traceparent`/`tracestate` propagation
  across `pkg/telemetry`, `pkg/sharedhttp` (`TracingMiddleware`, `NewSlogHandler`),
  transactional `outbox` tables/workers (`OutboxDrainer` ambient-span isolation
  + `outbox.drain` Span Links), and RabbitMQ `Publisher`/`Subscriber` (with
  sibling retry spans and `x-prior-span-context` links), plus Jaeger in
  `docker-compose.yml`.
- [Bounded delayed consumer retries (ADR-0018)](../adr/0018-bounded-consumer-retries.md) —
  On 2026-12-17, #325 implemented classified, bounded delayed consumer retries
  in `pkg/events` (`Retryable`/`NonRetryable`/`IsRetryable`, fail-closed
  defaults, `1s/5s/15s/60s/180s` schedule) using per-service fixed-TTL
  RabbitMQ wait queues (`<service>.retry`, `<service>.retry.tier.<k>`,
  `<service>.retry.wait.<k>`), publisher-confirmed retry handoff
  (`WithRetryChannelOpener`), `ship-service` missing-provisioning `ErrNoRows`
  classification, and dead-lettering of unregistered routing keys.
- [Scheduled outbox relay (ADR-0016)](../adr/0016-scheduled-outbox-relay.md) —
  On 2026-11-16, #322 approved four per-database ACA scheduled Jobs draining
  each service outbox every minute through the shared drainer seam, with
  bounded batches, retries, and shutdown and a two-minute delivery objective.
  On 2026-12-17, #334 implemented `pkg/events.OutboxDrainer.DrainBatch`,
  `workers/outbox-relay`, ACA job manifests under `deploy/aca/jobs/`, and
  local 60s scheduling in `scripts/dev.mjs`.
- [Ship snapshot aggregate revisions (ADR-0015)](../adr/0015-ship-snapshot-aggregate-revisions.md) —
  On 2026-11-15, #324 approved a per-Ship revision on version 2
  `ShipStatusUpdated` payloads with strict-newer cache application, legacy
  snapshot acknowledgment, and a coordinated backfill/cutover; approved
  contract, not implemented.
- [Wiki location](decisions/wiki-location.md) — On 2026-10-31, the agent wiki
  moved to `docs/wiki/` in this repository, not the personal Obsidian vault.
- [Stack overlapping layout tickets](decisions/stacked-layout-prs.md) — On
  2026-10-31, six coupled layout PRs were stacked in merge order, each
  refreshing the snapshots the combined tree made stale.
- [Bounded reconciliation tickets](decisions/bounded-reconciliation-tickets.md) —
  On 2026-11-01, subsequent prompts were bounded and required regression fixes,
  locked browser installs, and review of retired callers and helpers.

## Problems

- [Parallel Playwright worktrees](problems/parallel-playwright-worktrees.md) —
  Fixed dev-server ports and shared screenshot baselines make independent
  parallel lanes test each other or drift after the first merge.
- [Fake timers freeze bounded observations](problems/fake-timers-freeze-bounded-observations.md) —
  A narrowed `toFake` list left `performance.now()` real, so shared-module
  observations read once and never advanced. On 2026-11-01, issue #224 also
  exposed visibility-polling margins and session cleanup requirements in tests.
- [Module-level subscriptions never pause observations](problems/module-level-subscription-never-pauses-observations.md) —
  A phase-only subscription counted as a visible observer, so pending
  observations never paused while no view displayed the affected resource.
- [Playwright lock/install mismatch](problems/playwright-lock-install-mismatch.md) —
  On 2026-11-01, stale installed Playwright requested different browser revisions;
  after a locked install, host WebKit libraries blocked full verification.
- [Reconciliation baseline capture](problems/reconciliation-baseline-capture.md) —
  On 2026-11-01, issues #225/#226 showed that success-callback and first-read
  baselines can already include the expected change; capture pre-command
  evidence and test the cache race.
- [Split UI settlement assertions](problems/split-ui-settlement-assertions.md) —
  On 2026-11-01, a coverage-only flake showed focus and `aria-current` settling
  in separate commits; wait for related UI facts together.
- [Reconciliation approval generations](problems/reconciliation-approval-generations.md) —
  On 2026-11-01, #227 showed that gate approvals need monotonic expiry
  generations and session-owned reads, not delayed-key sets or view-scoped reads.
- [TanStack revert retained cache](problems/tanstack-revert-retained-cache.md) —
  On 2026-11-01, #228 showed that a cancelled query can resolve the old cache;
  prove a real fetch and reject command-superseded reads at the Ship seam.

## Subsystems

- [Player Account lifecycle (`user-service`)](../../apps/user-service/internal/account/manager.go) —
  On 2026-12-21, #397 deepened Player Account lifecycle operations (`Get`,
  `Register`, `UpdateUsername`, `Delete`) behind `account.Manager` with
  standard Go types, sentinel errors (`ErrNotFound`, `ErrEmailTaken`,
  `ErrUsernameTaken`, `ErrInvalidCredentials`), Argon2id hashing/verification,
  unique-constraint translation, and transactional `user.created`/`user.deleted`
  outbox staging with request-ID and W3C trace propagation. Registration and
  `/users/me` handlers depend on narrow handler-owned interfaces
  (`AccountRegistrar`, `AccountService`), with `pgtype.UUID` retained in those
  files strictly for out-of-scope `SignupVerifier` and `PasswordChanger` (Q2);
  `session` and `verification` boundaries remained unchanged. `PATCH /users/me`
  intentionally aligns missing-row handling (`ErrNotFound`) to `401 AUTH_INVALID_TOKEN`
  matching `GET /users/me` and the OpenAPI contract.
- [Downstream reconciliation](subsystems/downstream-reconciliation.md) —
  On 2026-11-01, navigation pointers mapped the coordinator, public hook, and
  the Daily, repair, launch, and reward adapters through the reviewed SHA. On
  2026-11-14 (ADR-0014), `src/shared/reconciliation` was deepened to absorb
  `balanceGate.ts`, scoped `Meta` expectation stores, `ConflictPolicy`, atomic
  `publish -> isSatisfied`, `SessionGuard`, and `ReconciliationEnvironment`.

## Preferences

- On 2026-11-01, the user authorized a serial issue → review → PR → green CI →
  merge loop, and approved mocked-HTTP UI and public observation/coordinator
  APIs with controlled clocks as issue #224 test seams.
