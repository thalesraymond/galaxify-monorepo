# Context — Galaxify

Galaxify is the final project of the Boot.dev backend track: a space-themed
daily-task tracker ("mini Habitica"). It is built as a Go workspace monorepo
(`go.work`) of event-driven microservices, each with its own isolated
PostgreSQL database, communicating through a RabbitMQ message bus.

Repo layout, architecture decisions, and their rationale are recorded in
`docs/adr/`. The README records the completed Phase 1 baseline and links to the
live GitHub issue backlog.

> This file is intentionally minimal: domain vocabulary and glossary entries
> are added lazily as terminology gets settled during implementation.

## Glossary

- **Player**: A person with a Galaxify account who completes Dailies, maintains a Ship, and launches Expeditions.
- **Player Account**: The domain identity and lifecycle aggregate (`apps/user-service/internal/account`) owning **Player** registration, lookup, username updates, and password-verified deletion, along with Argon2id credential hashing/verification, PostgreSQL unique-constraint error translation, and transactional `user.created`/`user.deleted` outbox staging. Distinct from authentication sessions (`internal/session`) and email verification (`internal/verification`).
- **Daily**: A recurring task a Player schedules and either completes or misses; its outcome changes the Player's Ship resources or hull condition.
- **Current Dailies**: A Player's active recurring **Dailies** for a selected date, including pending and completed occurrences. Daily History records past outcomes, even after a recurrence is deleted.
- **Ship**: The Player's persistent game asset, defined by its hull condition and material inventory.
- **Ship Level**: A Player's **Ship** progression tier (`1` to `5`, default `1`), increased strictly by `+1` via `POST /ships/upgrade` using materials (`50 * 2^(level - 1)`). Each level above `1` grants a `+5%` multiplicative **Expedition** success-chance bonus (`1.00x` to `1.20x`, total `success_chance` capped at `0.95`). *(Approved contract in ADR-0023, not yet implemented.)*
- **Expedition**: A venture a Player launches by investing Ship materials, then tracks until it resolves as a success or failure.
- **Current Expedition**: The single **Expedition** a **Player**'s **Ship** is currently committed to, either in flight or awaiting a read of its result, distinct from Expedition History.
- **Dead Letter Exchange (DLX)**: A global fanout exchange (`galaxify.dlx`) and queue (`galaxify.dead_letters`) that collects messages that permanently failed processing in any service — immediately on non-retryable contract or domain rejections, or after exhausting bounded delayed retries for transient failures.
- **Alternate Exchange (AE)**: A global fanout exchange (`galaxify.ae`) and queue (`galaxify.unroutable`) that catches messages published to `galaxify.events` which do not match *any* currently bound queues, preventing silent drops of unmapped routing keys.
- **Idempotent Consumer Pipeline**: The transaction-bound, at-least-once message processing pipeline that guarantees exactly-once domain mutation semantics across initial deliveries, bounded delayed retries, and dead-letter replays by executing envelope deduplication against `processed_events` and domain mutations within a single atomic database transaction, rolling both back on failure and classifying transient infrastructure or missing-provisioning errors separately from terminal rejections.
- **Daily Task Lifecycle**: The domain module and state machine that governs daily task states (`PENDING`, `COMPLETED`, `MISSED`), enforces transition invariants, calculates difficulty-based reward materials and damage penalties, and coordinates atomic event publishing within transactional boundaries.
- **Downstream Reconciliation**: Bounded observation of the effects of an accepted Player action on related game state, owned by a deep frontend module (`src/shared/reconciliation`) that coordinates the active-time schedule, scoped expectation metadata, duplicate conflict policies, atomic `publish -> isSatisfied` evaluation, and Player session guards. An observed state can satisfy the expected change without proving which action caused it; a delayed observation does not mean the accepted action failed.
- **Balance Gate**: Session-owned freshness gate inside `Downstream Reconciliation` that closes balance-spending actions (`Ship Repair`, `Expedition Launch`) while a balance-gating observation updates and, after expiry, requires a successful authoritative Ship read for that monotonic expiry generation before reopening.
- **Safe Orbit**: An account-wide pause interval during which a Player's Daily occurrences that come due are forgiven: no hull damage, no `daily.missed` event, and a distinct `SKIPPED` history outcome instead of `MISSED`. Completing a Daily during Safe Orbit remains allowed and is still rewarded and recorded `COMPLETED`.
- **Streak**: A per-Daily count of consecutive completed occurrences, judged in the Daily's persisted `time_zone`. A `SKIPPED` occurrence neither increments nor breaks the streak (it freezes); a `MISSED` occurrence resets it. Informational only — no material or hull effects.
- **Consistency**: An informational ratio `completed / (completed + missed)` over eligible occurrences, reported per-Daily and aggregated per-Player over standard rolling windows in the reporting timezone; `SKIPPED` occurrences are excluded from numerator and denominator.
- **Expedition Funding**: The authoritative settlement of a Player's material investment against their Ship before an Expedition enters flight. A newly launched Expedition waits in `FUNDING_PENDING` (occupying the Player's single active-Expedition slot) until the Ship either confirms the debit and starts the flight timer (`IN_FLIGHT`, locking in success chance from the Ship's hull condition at debit time) or rejects the investment for insufficient materials (`FUNDING_REJECTED`, freeing the active slot without triggering cooldown).
- **Fleet**: An invite-only cooperative group of 1–5 **Players** (`min_members = 1`, `max_members = 5`) hosted in `expedition-service` (`internal/fleet`), led by a single `OWNER` with automatic longest-tenure ownership transfer on departure. Excludes chat, trading, pooled spending, and competitive rankings (approved contract, not implemented; [ADR-0024](docs/adr/0024-cooperative-fleet-goals-and-membership.md)).
- **Fleet Goal**: A fixed 7-day shared **Daily** completion target (MVP default `15` completions, one `ACTIVE` goal per **Fleet**) whose progress accrues from `daily.completed` events occurring while a member is in the Fleet and is never paused or rescaled by **Safe Orbit** or member departures; expires non-punitively as `FAILED` if unmet (approved contract, not implemented; [ADR-0024](docs/adr/0024-cooperative-fleet-goals-and-membership.md)).
- **Fleet Reward**: A one-time material grant (MVP default `25` materials, identified by `reward_id`) awarded at **Fleet Goal** completion to each active **Fleet** member with `>= 1` attributed contribution, settled idempotently in `ship-service` via `fleet_reward_ledger` and `deleted_users` tombstones (approved contract, not implemented; [ADR-0024](docs/adr/0024-cooperative-fleet-goals-and-membership.md)).
