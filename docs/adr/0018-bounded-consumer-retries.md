# ADR-0018: Bounded Delayed Consumer Retries

- **Status:** Accepted
- **Date:** 2026-12-17
- **Source:** Issue #325 (extends ADR-0009 and ADR-0010)

## Context

Under ADR-0009 and ADR-0010, `pkg/events.Subscriber` previously handled every handler error by immediately calling `msg.Nack(false, false)`, routing the message straight to `galaxify.dlx` -> `galaxify.dead_letters` on the first failure. Conversely, deliveries with an unregistered routing key were rejected with `msg.Nack(false, true)`, creating an unbounded immediate requeue hot loop.

This caused two operational problems:
1. **Transient failures and out-of-order provisioning races** (e.g., transient PostgreSQL connection/serialization/deadlock errors, or `daily.completed`, `daily.missed`, `expedition.launched`, and `expedition.completed` arriving in `ship-service` before `user.created` provisions the `ships` row) were immediately dead-lettered on attempt 1, requiring manual operator replay.
2. **Unregistered routing keys** on a service queue spun in a CPU/network hot loop forever instead of dead-lettering.

We need bounded, delayed retries for recoverable failures without hot loops, without external RabbitMQ plugins, without cross-service retry fan-out, and without losing messages during broker disconnects or graceful shutdowns.

## Decision

### 1. Explicit Error Classification Seam (`pkg/events`)

`pkg/events` exposes an explicit classification API (`Retryable(err)`, `NonRetryable(err)`, `ErrRetryable`, `ErrNonRetryable`, and `IsRetryable(err)`) with fail-closed defaults:

- **Explicit wrapper precedence:** `IsRetryable` honors the outermost `Retryable`/`NonRetryable` wrapper first, then `ErrNonRetryable`/`ErrRetryable` sentinels.
- **Retryable by default:**
  - `NewIdempotentHandler` transaction-lifecycle errors (`Begin`, `InsertProcessedEvent`, `Commit`) unless the underlying error is `ErrNonRetryable` or a `22xxx`/`23xxx` PostgreSQL `PgError`.
  - Transient PostgreSQL SQLSTATEs (`08xxx` connection exceptions, `40001` serialization failure, `40P01` deadlock detected, `53xxx` insufficient resources, `57P01`–`57P03` admin/crash/cannot-connect-now).
  - `context.DeadlineExceeded` and `net.Error` timeouts/connection errors.
  - Domain handlers explicitly wrapping missing-provisioning `pgx.ErrNoRows` with `events.Retryable(...)` (specifically `ship-service` consumers `HandleDailyCompleted`, `HandleDailyMissed`, `HandleExpeditionLaunched`, and `HandleExpeditionCompleted` when `ships` row updates return `pgx.ErrNoRows`).
- **Non-retryable by default (fail-closed to DLQ):**
  - Malformed envelope/payload JSON and invalid `event_id` UUIDs (`NonRetryable` in `NewIdempotentHandler`).
  - Unregistered routing keys on a service queue (`msg.Nack(false, false)` instead of `requeue=true`).
  - PostgreSQL `22xxx` (data exception) and `23xxx` (integrity constraint violation, e.g., `23514` `materials_balance >= 0`).
  - Raw `pgx.ErrNoRows` outside explicit `Retryable` wrappers (e.g., unknown `expedition_id` contract bugs) and any unmarked domain/validation error.

### 2. Per-Service Fixed-TTL Wait-Queue Topology (Stock RabbitMQ 3)

Each consuming service idempotently declares its own retry infrastructure in `Subscriber.Start` without altering existing `<service>.<event_type>` `QueueDeclare` arguments (`x-dead-letter-exchange: "galaxify.dlx"` stays unchanged to avoid `PRECONDITION_FAILED`):

- **`<service>.retry`** (durable `direct` exchange): bound to each registered `<service>.<event_type>` queue on `<event_type>`.
- **`<service>.retry.tier.<1..N>`** (durable `fanout` entry exchanges): one per delay tier, preserving `<event_type>` as the AMQP routing key.
- **`<service>.retry.wait.<1..N>`** (durable wait queues): bound to `<service>.retry.tier.<k>` with fixed queue-level `x-message-ttl` matching tier `k` and `x-dead-letter-exchange: "<service>.retry"` (deliberately omitting `x-dead-letter-routing-key` so RabbitMQ preserves `<event_type>`).

When a wait queue's TTL expires, RabbitMQ dead-letters the message to `<service>.retry`, which routes it exclusively back to `<service>.<event_type>` with `<event_type>` intact for both `Subscriber` dispatch and ADR-0009 Shovel replay.

### 3. Retry Schedule & Budget

Default schedule: **5 retries (6 total attempts)** across fixed delay tiers **`1s`, `5s`, `15s`, `60s`, `180s`** (~4m21s total retry window), overridable via `events.WithRetrySchedule([]time.Duration{...})`.

**Rationale:** The ~4m21s window spans two 1-minute scheduled outbox relay cycles (ADR-0016) plus container cold starts so delayed `user.created` provisioning recovers automatically while still bounding poison/broken states.

### 4. Publisher-Confirmed Retry Handoff & Graceful Shutdown

- **Confirmed retry publish:** `Subscriber` accepts `WithRetryChannelOpener` (wired across `daily-service`, `ship-service`, and `expedition-service` startups via `ConfirmedRetryPublisher`) to publish retries over a dedicated, mutex-serialized publisher-confirm channel.
- **Identity & header preservation:** Retry publishes preserve the byte-identical `Envelope` body (`DeliveryMode: Persistent`), all incoming AMQP headers (`x-request-id`, `x-death`, future trace headers), and set/update `x-retry-count`, `x-origin-queue`, `x-first-failure-at` (set on first failure and preserved across hops), and `x-last-error` (sanitized and bounded to 512 bytes).
- **Ack-after-confirm:** The source delivery is acknowledged (`msg.Ack(false)`) **only after** positive broker publisher confirmation. If publishing or confirming fails, `Subscriber` never `Ack`s and never dead-letters; `ConfirmedRetryPublisher` closes/reopens the channel on the next attempt and `Subscriber` waits a bounded context-aware backoff before `msg.Nack(false, true)`.
- **Exhaustion & non-retryable rejections:** `Subscriber` logs structured failure context (`event_id`, `event_type`, `retry_count`, `classification`) and calls `msg.Nack(false, false)` -> `galaxify.dlx` -> `galaxify.dead_letters`.
- **Graceful shutdown:** If an in-flight handler fails while the subscriber's lifecycle `ctx` is cancelled (`Shutdown`), `Subscriber` requeues (`msg.Nack(false, true)`) without incrementing `x-retry-count` or dead-lettering.

## Alternatives Considered

1. **Immediate `Nack(requeue=true)`:** Causes CPU/network hot loops on persistent errors and lacks a retry budget.
2. **Per-message `expiration` in a single wait queue:** Suffers from RabbitMQ FIFO head-of-line blocking when a long-TTL message sits ahead of a short-TTL message.
3. **Re-publishing retries to `galaxify.events`:** Re-delivers one service's failure to every other service bound to that event type.
4. **RabbitMQ `rabbitmq_delayed_message_exchange` plugin:** Requires a non-standard third-party broker plugin not guaranteed in stock RabbitMQ 3 deployments.

## Consequences

- **For `#336` (Dead-letter inspection & replay CLI):** Dead-lettered messages in `galaxify.dead_letters` now carry `x-retry-count`, `x-origin-queue`, `x-first-failure-at`, `x-last-error`, `x-death`, and original `<event_type>` routing keys, enabling surgical filtering and replay.
- **For `#337` (Schema validation & adversarial sequence suite):** Contract/schema rejections should fail closed (non-retryable) so poison payloads land directly in `galaxify.dead_letters` on attempt 1 without occupying retry wait queues.
- **For `pkg/events` consumers:** All consuming services (`daily-service`, `ship-service`, `expedition-service`) wire `events.WithRetryChannelOpener` at startup.
