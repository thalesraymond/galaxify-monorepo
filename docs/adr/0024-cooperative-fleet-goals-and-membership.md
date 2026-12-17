# ADR-0024: Cooperative Fleet Goals, Membership, and Safety Rules

- **Status:** Accepted; approved contract, not implemented
- **Date:** 2026-12-17
- **Source:** Maintainer decisions on [#333](https://github.com/thalesraymond/galaxify-monorepo/issues/333) (`D2.1`, part of [#321](https://github.com/thalesraymond/galaxify-monorepo/issues/321))
- **Related ADRs:** [ADR-0005](./0005-galaxify-event-bus-topology.md), [ADR-0007](./0007-separate-background-workers.md), [ADR-0010](./0010-idempotent-consumer-pipeline.md), [ADR-0011](./0011-domain-lifecycle-modules-and-deep-seams.md), [ADR-0013](./0013-expedition-outbox-ownership.md), [ADR-0015](./0015-ship-snapshot-aggregate-revisions.md), [ADR-0016](./0016-scheduled-outbox-relay.md)

## Context

Issue [#321](https://github.com/thalesraymond/galaxify-monorepo/issues/321) (*Explore Cooperative Fleet Expeditions*, `D2`) calls for a bounded cooperative MVP where small groups of Players work together toward shared Daily completion goals for one-time material rewards, while explicitly excluding chat, trading, pooled material spending, and competitive rankings.

Before schemas, HTTP endpoints, or UI are built, the cooperative domain rules and bounded context must be settled against existing Phase 1 and Phase 2 contracts:

- **Idempotent ledger & Ship revisions:** `#323` (`expedition_funding_ledger` in `ship-service`) establishes domain-keyed ledger idempotency alongside [ADR-0015](./0015-ship-snapshot-aggregate-revisions.md) (`ship.status_updated` v2 revision increments). Fleet rewards reuse this pattern (`fleet_reward_ledger`).
- **Bounded consumer retries & missing-Ship classification:** `#325` classifies missing Ship provisioning (`pgx.ErrNoRows`) as retryable and terminal rejections as DLX. `ship-service` therefore needs a `user.deleted` tombstone (`deleted_users`) so rewards for deleted accounts ack-skip cleanly rather than exhausting retry budgets.
- **Safe Orbit (`#329`):** Establishes account-wide private pause intervals (`{ user_id, starts_at, ends_at | null }`, minimum 1 hour) where due Dailies become `SKIPPED` (no hull damage, no `daily.missed`), while completing a Daily during Safe Orbit remains allowed and emits `daily.completed`.

## Decision

### D1 — Owning Bounded Context (`apps/expedition-service` + `workers/expedition-worker`)

Host the Fleet cooperative domain inside `apps/expedition-service`—in a dedicated `internal/fleet` domain lifecycle module per [ADR-0011](./0011-domain-lifecycle-modules-and-deep-seams.md)—and `workers/expedition-worker`, sharing `expedition_db`, `outbox`, `processed_events`, the `user.created` consumer, and `docs/openapi/expedition-service.yaml`.

- Reuses transactional `outbox` draining ([ADR-0013](./0013-expedition-outbox-ownership.md), [ADR-0016](./0016-scheduled-outbox-relay.md)), `processed_events` idempotent consumer pipeline ([ADR-0010](./0010-idempotent-consumer-pipeline.md)), and timed-resolution worker infrastructure ([ADR-0007](./0007-separate-background-workers.md)) without standing up a fifth Go service, database, outbox relay job, or generated OpenAPI client for a P3 MVP.
- Keeping `internal/fleet` behind a clean ADR-0011 seam preserves future extractability into a standalone `fleet-service` if cooperative features outgrow `expedition-service`.

### D2 — Fleet Creation, Size Bounds, Ownership, Transfer & Dissolution

- **Creation (`POST /fleets`):** Any Player not currently in a Fleet creates a Fleet and becomes its founding `OWNER`. If the caller is already in a Fleet, `POST /fleets` returns `409 FLEET_ALREADY_IN_FLEET`.
- **Size bounds:** `min_members = 1` (creator is founding `OWNER`; 0 members = `DISBANDED`) and `max_members = 5` (hard cap enforced under `SELECT ... FOR UPDATE` on `fleets`).
- **Roles:** Exactly one `OWNER` per active Fleet; all other members have role `MEMBER`.
- **Leave (`POST /fleets/current/leave`):**
  - If a `MEMBER` leaves, their `fleet_members` row is deleted.
  - If the `OWNER` leaves while other members remain, ownership automatically transfers to the longest-tenured remaining member (`ORDER BY joined_at ASC, user_id ASC LIMIT 1`).
  - If the `OWNER` leaves as the last member, the Fleet is disbanded (`status = 'DISBANDED'`, `disbanded_at = now()`), any `ACTIVE` goal immediately transitions to `FAILED` (0 rewards, 0 penalties, `fleet.goal_resolved` emitted), and all open invitations are revoked.
- **Kick (`POST /fleets/current/kick`):** Owner-only (`403 FLEET_OWNER_REQUIRED` for non-owners; `404 FLEET_NOT_FOUND` for non-members; cannot kick self).
- **Account deletion (`user.deleted`):** `expedition-service` adds an idempotent `user.deleted` consumer (`processed_events`) that applies the exact same departure, ownership-transfer, and disband rules as `leave` and deletes the Player's `user_ship_state_cache` row. `expedition_db` stores only `user_id` (UUID) in Fleet tables—zero `email` or PII—avoiding any Phase 1 user-profile backfill dependency.

### D3 — Invitations & Discovery Scope (Zero Spam / Zero Public Directory)

- Fleets are strictly invite-only via **owner-generated, single-use, opaque invite codes** with a bounded `7-day` TTL (`POST /fleets/invitations`, `GET /fleets/invitations`, `DELETE /fleets/invitations/{id}`).
- Invitees join by redeeming the code (`POST /fleets/invitations/redeem`).
- Unknown, expired, revoked, or already-used codes return a uniform `404 FLEET_INVITATION_INVALID`, preventing enumeration oracles.
- Redemption locks the `fleets` row (`SELECT ... FOR UPDATE`), checks `fleet_members` for the caller first (`409 FLEET_ALREADY_IN_FLEET` if already in any Fleet), checks `member_count < max_members` (`409 FLEET_FULL`), and **only after both checks pass** marks the single-use `invite_code` as used (`used_at = now(), used_by = $user_id`) and inserts into `fleet_members` (backed by `UNIQUE (user_id)`). Failed redemptions never burn the invite code.

### D4 — Contribution Attribution, One-Fleet Eligibility & Anti-Double-Counting

- **One-Fleet eligibility:** Enforced structurally by `UNIQUE (user_id)` on `fleet_members`. A Player can belong to at most one active Fleet at any time.
- **Completion-time attribution:** `expedition-service` consumes `daily.completed` via `events.NewIdempotentHandler` (`processed_events`). A completion counts toward an `ACTIVE` goal **only if**:
  1. The Player is currently in `fleet_members` for that Fleet **and** `fleet_members.joined_at <= env.OccurredAt` (prevents pre-join completions from counting after joining or switching Fleets); and
  2. `goal.starts_at <= env.OccurredAt < goal.ends_at` (judged by event occurrence time `env.OccurredAt`, not consumer wall-clock arrival time).
- **Serialization & deduplication:** Attribution acquires `SELECT ... FOR UPDATE` on the `ACTIVE` `fleet_goals` row, inserts into `fleet_goal_contributions` with `ON CONFLICT (fleet_goal_id, event_id) DO NOTHING`, and increments `current_progress` only when a new row is inserted (preventing duplicate inflation even beyond 30-day `processed_events` pruning).
- **Departure preservation:** If a member leaves or is kicked mid-goal, their already-attributed `fleet_goal_contributions` rows and `current_progress` remain intact so departures never regress the remaining Fleet.

### D5 — Goal Windows, Start Trigger, Safe Orbit Interaction & Non-Punitive Failure

- **Goal window & start trigger:** Fixed `7-day` window (`ends_at = starts_at + 7 days`), at most one `ACTIVE` goal per Fleet (`UNIQUE (fleet_id) WHERE status = 'ACTIVE'`), with backend-owned MVP goal defaults (`target_progress = 15` Daily completions, `reward_materials = 25` per eligible member).
  - `POST /fleets` atomically creates the initial `ACTIVE` goal on Fleet creation.
  - After a goal resolves (`COMPLETED` or `FAILED`), the Fleet `OWNER` starts the next goal via `POST /fleets/current/goals` (`403 FLEET_OWNER_REQUIRED` for non-owners, `409 FLEET_GOAL_ALREADY_ACTIVE` if an `ACTIVE` goal already exists).
- **Safe Orbit interaction (`#329`):** Entering `Safe Orbit` is account-wide and private:
  - Paused members are **never** penalized, auto-kicked, or flagged/shamed in Fleet views (Safe Orbit status and individual Daily details are never exposed to Fleetmates).
  - The Fleet's shared `ends_at` window and `target_progress` are **not** paused, extended, or dynamically rescaled when a member enters Safe Orbit.
  - Consistent with `#329`, if a paused member chooses to complete a Daily during Safe Orbit, `daily.completed` is emitted and **does** count toward the Fleet goal (and satisfies the `>= 1` contribution eligibility threshold).
  - If a paused member makes `0` contributions during the window, they simply do not receive the completion reward if the Fleet succeeds—with zero penalty and retained Fleet membership.
- **Non-punitive failure:** If `ends_at <= now()` and `current_progress < target_progress`, `workers/expedition-worker` transitions `ACTIVE -> FAILED` (under `SELECT ... FOR UPDATE`) with `0` rewards, `0` hull damage, `0` material deductions, and `0` cooldown penalties, and stages `fleet.goal_resolved` (`outcome = "FAILED"`).

### D6 — Per-Player Reward Identity, Eligibility & Replay/Late-Event Idempotency

- **Eligibility at `resolved_at`:** When `current_progress >= target_progress` within the window, the transaction atomically transitions `ACTIVE -> COMPLETED`, sets `resolved_at = now()`, and creates one `fleet_goal_rewards` row (`reward_id UUID PK`, `UNIQUE (fleet_goal_id, user_id)`) for each **active** `fleet_members` member who has `>= 1` attributed contribution in `fleet_goal_contributions` for that goal. Departed/kicked members and `0`-contribution members receive no reward entitlement.
- **Outbox & `ship-service` ledger:** The resolution transaction atomically stages `fleet.goal_resolved` (v1) and one `fleet.reward_granted` (v1, carrying `reward_id`) per eligible Player in `outbox`. `apps/ship-service` consumes `fleet.reward_granted` via `events.NewIdempotentHandler` (`processed_events`) and inserts `reward_id` into `fleet_reward_ledger (reward_id UUID PRIMARY KEY, ...)` in the same transaction as `AddMaterials` and `ship.status_updated` v2 ([ADR-0015](./0015-ship-snapshot-aggregate-revisions.md)).
- **Deleted-user & late-event safety:** `ship-service` maintains a `deleted_users` tombstone via `user.deleted` so `fleet.reward_granted` for a deleted Player ack-skips `pgx.ErrNoRows` cleanly without burning `#325` retry budget. Late `daily.completed` events with `env.OccurredAt >= ends_at` or arriving after `COMPLETED`/`FAILED` resolution are ignored cleanly.

### Explicit MVP Exclusions

Per `#321` and `#333`, the following are explicitly excluded from the cooperative Fleet MVP:

- Chat, direct messaging, or social feed/activity walls.
- Ship-to-Ship material trading, pooled material spending, or shared Fleet treasuries.
- Competitive Fleet leaderboards, inter-Fleet rankings, or intra-Fleet MVP/shaming badges.
- Public Fleet directory or username/email-based player discovery.
- Dynamic/custom goal targets, multiple concurrent goals per Fleet, or WebSocket/SSE live push transport.

## Alternatives Considered

- **Standalone `apps/fleet-service` + `workers/fleet-worker` + `fleet_db`:** Rejected for MVP because it adds a fifth Go service, database, outbox relay job, and generated OpenAPI client for a bounded P3 feature. `internal/fleet` behind an ADR-0011 seam preserves future extractability.
- **Orphaned ownerless Fleets or disbanding with remaining members on owner leave:** Rejected; automatic longest-tenure transfer keeps active Fleets healthy when an owner steps away.
- **Public Fleet directory or username/email invitations:** Rejected; creates enumeration oracles, unsolicited invite spam, and social comparison pressure.
- **Allowing multi-Fleet membership or subtracting `current_progress` on departure:** Rejected; multi-Fleet membership enables cross-Fleet double counting, and subtracting progress punishes remaining teammates.
- **Pausing/extending shared `ends_at` or rescaling `target_progress` on Safe Orbit, or exposing Safe Orbit status to teammates:** Rejected; violates `#329`'s private guilt-free Safe Orbit contract and allows one member's pause to stall a multi-member Fleet's 7-day window.
- **Granting rewards to `0`-contribution members or relying solely on 30-day `processed_events` for reward deduplication:** Rejected; `0`-contribution eligibility enables last-second joiner freeloading, and `processed_events` pruning after 30 days leaves long-lived DLQ replays unprotected without `fleet_reward_ledger`.

## Consequences

This document records the **approved contract, not implemented**. No Go code, SQL migrations, OpenAPI endpoints, or frontend UI are changed by `#333`. Downstream implementation tickets inherit these settled decisions:

- **#346 (`D2.2`):** Fleet schema (`fleets`, `fleet_members`, `fleet_invitations`, `fleet_goals`, `fleet_goal_contributions`, `fleet_goal_rewards`), `internal/fleet` module, membership/invitation/ownership/deletion lifecycle, and idempotent `daily.completed` contribution accounting.
- **#354 (`D2.3`):** Atomic goal completion & reward staging, `workers/expedition-worker` expiry sweep, `pkg/events` (`fleet.goal_resolved`, `fleet.reward_granted`), and `ship-service` `fleet_reward_ledger` + `deleted_users` tombstone.
- **#357 (`D2.4`):** `docs/openapi/expedition-service.yaml` endpoints and `apps/web-frontend/src/features/fleets/` UI.
