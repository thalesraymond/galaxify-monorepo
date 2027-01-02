# Cross-Cutting Backend Concerns — Phase 1

This document specifies the shared contracts and shared code that every Galaxify
Phase 1 service (user, daily, ship, expedition) depends on. Per-service
concerns (schemas, endpoints, business logic) are specified separately in
`docs/specs/<service>.md` and graduated by tickets #9, #10, #12, #13.

This spec resolves map ticket
[#11](https://github.com/thalesraymond/galaxify-monorepo/issues/11). It is the
foundation those per-service spec tickets build on; once it lands, they become
unblocked.

The decisions recorded here are also captured in
[ADR-0003](../adr/0003-asymmetric-jwt-eddsa-with-jwks.md) (auth),
[ADR-0004](../adr/0004-transactional-outbox-http-triggered-drain.md) (outbox),
[ADR-0005](../adr/0005-galaxify-event-bus-topology.md) (event bus),
[ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md) (HTTP
error envelope and request ID middleware),
[ADR-0009](../adr/0009-dead-letter-and-alternate-exchanges.md) (DLX/AE),
[ADR-0010](../adr/0010-idempotent-consumer-pipeline.md) (idempotent consumer
pipeline), and [ADR-0018](../adr/0018-bounded-consumer-retries.md) (bounded
delayed consumer retries).

---

## 1. Event contracts (`pkg/events`)

### Exchange topology

Single topic exchange `galaxify.events`, declared by every service on startup
(idempotent). Each service creates its own queues and binds them with patterns
it cares about. See ADR-0005 for the full rationale.

To prevent message loss and handle processing failures, we use global safety nets:
- **Alternate Exchange (AE)**: A global fanout exchange `galaxify.ae` and queue `galaxify.unroutable` catches messages published to `galaxify.events` that have no bound queues (e.g., unmapped routing keys). Configured via the `alternate-exchange` argument on the main exchange.
- **Dead Letter Exchange (DLX)**: A global fanout exchange `galaxify.dlx` and queue `galaxify.dead_letters` collects messages that permanently fail processing (immediately for non-retryable rejections and unregistered routing keys, or after exhausting bounded delayed retries). Configured via the `x-dead-letter-exchange` argument on service queues.
- **Per-Service Retry Wait Topology (ADR-0018)**: Each consuming service idempotently declares a direct return exchange `<service>.retry` (bound to its `<service>.<event_type>` queues on `<event_type>`), per-tier fanout entry exchanges `<service>.retry.tier.<1..N>`, and durable fixed-TTL wait queues `<service>.retry.wait.<1..N>` (`x-message-ttl` per tier, `x-dead-letter-exchange: <service>.retry`). Default schedule: `1s`, `5s`, `15s`, `60s`, `180s` (5 retries, 6 total attempts).

Replaying messages from either queue can be done manually via the RabbitMQ Shovel plugin (moving them back to `galaxify.events`) or surgically via the operator CLI `workers/dlq-replay` (backed by `pkg/events/dlq.go`), which enforces safe defaults, PII redaction, targeted `<service>.retry` routing, publisher-confirmed ack-after-confirm, and the 30-day deduplication retention guard. See [ADR-0009](../adr/0009-dead-letter-and-alternate-exchanges.md) and [ADR-0018](../adr/0018-bounded-consumer-retries.md) for full details.

### Dead-letter inspection and targeted replay (`pkg/events/dlq.go`, `workers/dlq-replay`, #336)

- **Authorization boundary:** Operator-only Go CLI (`workers/dlq-replay`, compiled into `workers/dlq-replay/bin/`), authenticated via `RABBITMQ_URL` at the infrastructure boundary. No HTTP admin endpoints or Player JWT roles are added.
- **Allowed source queues:** `galaxify.dead_letters` (default) and `galaxify.unroutable`.
- **Safe inspection (`inspect`, default subcommand):** Reads via bounded `ch.Get(queue, false)` (`autoAck=false`, default `--limit=50`), stops early when empty, never calls `Ack` or `Nack`, and closes the channel so all messages stay intact.
- **Safe replay (`replay`):** Defaults to `--dry-run=true`. Mutation requires `--execute` plus an explicit selector (`--event-id`, `--event-type`, `--origin-queue`, `--since`/`--until`, or `--all --confirm <expected-count>`). For `--all --execute`, the matched eligible count must equal `--confirm` before any message is published or acknowledged. Scans are bounded by `--scan-limit` (default `1000`); skipped messages are never `Nack(false, true)` mid-loop and instead requeue when the channel closes.
- **Origin resolution & target routing:** Resolves origin queue from `x-origin-queue` first, falling back to `x-death[0].queue` (covering attempt-1 `NonRetryable` rejections that lack `x-origin-queue`). Extracts `<service>` with dot-safe `strings.Cut(originQueue, ".")` (ignoring `galaxify.dead_letters` / `galaxify.unroutable`). Under `--target=origin` (default), publishes to `<service>.retry` with routing key `<event_type>` (or `galaxify.events` when origin is absent or `--target=events`).
- **Identity, metadata & ack-after-confirm:** Preserves byte-identical `Envelope` body, `ContentType`, `DeliveryMode: Persistent`, and incoming headers (`x-request-id`, `traceparent`, `tracestate`, `x-prior-span-context`, `x-first-failure-at`, `x-origin-queue`, `x-death`). Resets `x-retry-count` to `0` for a fresh retry budget and stamps `x-replayed-at` (RFC3339Nano) and `x-replay-id` (UUID). Calls `msg.Ack(false)` strictly after positive broker publisher confirmation; on publish/confirm failure, leaves the source message unacked (requeued on channel close), logs `FAILED_PUBLISH`, aborts, and exits nonzero.
- **30-day deduplication retention guard (`--max-age=720h`):** Evaluated against `Envelope.OccurredAt` (falling back to `x-first-failure-at` when zero/unparseable). Messages older than `--max-age` are skipped as `SKIPPED_STALE` (left unacked) unless `--allow-stale` is set. Passing `--max-age<=0` is rejected. Already-processed events within the 30-day window are safely deduplicated by `NewIdempotentHandler` / `processed_events`.
- **Malformed messages:** Unparseable JSON envelopes or envelopes missing `event_type`/routing key are skipped as `SKIPPED_MALFORMED` (left unacked) unless `--purge-malformed` is supplied with `--execute` and a non-`--event-id` selector (`--all`, `--event-type`, or `--origin-queue`).
- **Allowlist PII redaction & audit output (`--audit-format=json|table`):** Inspection and replay audit output allowlist only safe non-PII payload fields (`version`, `user_id`, `daily_id`, `expedition_id`, `difficulty`, `outcome`, `resolve_at`, `reward_materials`, `damage_amount`, `hull_health`, `materials_balance`, `revision`, `materials_invested`, `success_chance`, `materials_reward`). All other fields (including `email`, `username`, tokens, nested objects, and future fields) are replaced with `[REDACTED]`. Malformed/non-object bodies report `byte_length`, `sha256_prefix`, and a sanitized, truncated ASCII `preview`.

### Envelope

Every message published has this shape:

```json
{
  "event_id": "UUID v4",
  "event_type": "string (routing key)",
  "occurred_at": "RFC3339 with sub-second precision",
  "version": 1,
  "payload": {
    /* typed payload, see §Phase 1 event types */
  }
}
```

- `event_id` (UUID v4) is the **idempotency key**.
- `event_type` is also set as the AMQP routing key on publish.
- `version` is the envelope schema version (bumped on incompatible envelope
  changes — payload changes are tracked separately inside the payload).
- The originating HTTP request's `X-Request-Id` (if any) is propagated as the
  AMQP header `x-request-id`. Consumers read it back into `context.Context`.

### Phase 1 event types

```go
// pkg/events/user_created.go
type UserCreated struct {
    Version  int    `json:"version"`   // 1
    UserID   string `json:"user_id"`   // UUID
    Email    string `json:"email"`
    Username string `json:"username"`
}

// pkg/events/daily_completed.go
type DailyCompleted struct {
    Version         int    `json:"version"`          // 1
    UserID          string `json:"user_id"`          // UUID
    DailyID         string `json:"daily_id"`         // UUID
    Difficulty      string `json:"difficulty"`       // EASY | MEDIUM | HARD
    RewardMaterials int    `json:"reward_materials"`
}

// pkg/events/daily_missed.go
type DailyMissed struct {
    Version      int    `json:"version"`        // 1
    UserID       string `json:"user_id"`        // UUID
    DailyID      string `json:"daily_id"`       // UUID
    DamageAmount int    `json:"damage_amount"`
}

// pkg/events/ship_status_updated.go
type ShipStatusUpdated struct {
    Version          int   `json:"version"`            // 2 (1 is legacy)
    UserID           string `json:"user_id"`           // UUID
    HullHealth       int   `json:"hull_health"`        // 0-100
    MaterialsBalance int   `json:"materials_balance"`
    Revision         int64 `json:"revision,omitempty"` // positive per-Ship aggregate revision (required in v2)
}

// pkg/events/user_deleted.go
type UserDeleted struct {
    Version int    `json:"version"`        // 1
    UserID  string `json:"user_id"`        // UUID
}

// pkg/events/expedition_launched.go
type ExpeditionLaunched struct {
    Version           int     `json:"version"`       // 1
    UserID            string  `json:"user_id"`       // UUID
    ExpeditionID      string  `json:"expedition_id"` // UUID
    MaterialsInvested int     `json:"materials_invested"`
    SuccessChance     float64 `json:"success_chance"`
    ResolveAt         string  `json:"resolve_at"` // RFC3339
}

// pkg/events/expedition_completed.go
type ExpeditionCompleted struct {
    Version         int    `json:"version"`       // 1
    UserID          string `json:"user_id"`       // UUID
    ExpeditionID    string `json:"expedition_id"` // UUID
    Outcome         string `json:"outcome"`       // SUCCESS | FAILURE
    MaterialsReward int    `json:"materials_reward"`
}
```

The `expedition.process` queue referenced in the project notes is a
**command queue**, not an event broadcast — it belongs in the Expedition spec
ticket (Note: pending implementation).

### Approved follow-up: Cooperative Fleet events (#333)

**Status: approved contract, not implemented.** Published to `galaxify.events` per [ADR-0005](../adr/0005-galaxify-event-bus-topology.md) via the `expedition-service` transactional outbox when `#354` lands ([ADR-0024](../adr/0024-cooperative-fleet-goals-and-membership.md)):

```go
// pkg/events/fleet_goal_resolved.go (routing key: "fleet.goal_resolved")
type FleetGoalResolved struct {
    Version     int    `json:"version"`       // 1
    FleetID     string `json:"fleet_id"`      // UUID
    FleetGoalID string `json:"fleet_goal_id"` // UUID
    Outcome     string `json:"outcome"`       // COMPLETED | FAILED
    ResolvedAt  string `json:"resolved_at"`   // RFC3339
}

// pkg/events/fleet_reward_granted.go (routing key: "fleet.reward_granted")
type FleetRewardGranted struct {
    Version          int    `json:"version"`           // 1
    RewardID         string `json:"reward_id"`         // UUID
    FleetID          string `json:"fleet_id"`          // UUID
    FleetGoalID      string `json:"fleet_goal_id"`     // UUID
    UserID           string `json:"user_id"`           // UUID
    MaterialsReward  int    `json:"materials_reward"`  // 25 (MVP default)
}
```

### Go API (`pkg/events`)

### Schema validation (`pkg/events/schemas/`, #337)

Event envelopes and versioned payloads are validated using **JSON Schema Draft 2020-12** compiled via `github.com/santhosh-tekuri/jsonschema/v6` (already in `pkg/go.mod` — no AsyncAPI toolchain or codegen). Schemas are embedded into `pkg/events` via `//go:embed schemas/*.json` with `"additionalProperties": false` and format assertions enabled (`uuid`, `date-time`, `email`):

- `envelope.v1.json`: requires `event_id` (UUID), `event_type` (non-empty string), `occurred_at` (RFC3339 `date-time`), `version` (`const: 1`), and `payload` (object).
- Versioned payload schemas (`<event_type>.v<N>.json`):
  - `user.created.v1.json`, `user.deleted.v1.json`, `daily.completed.v1.json`, `daily.missed.v1.json`, `expedition.launched.v1.json`, `expedition.completed.v1.json`
  - `ship.status_updated.v1.json` (legacy, acknowledged as a no-op per ADR-0015) and `ship.status_updated.v2.json` (requires positive `int64` `revision` `1..9223372036854775807`)
  - `expedition.funding_requested.v1.json`, `expedition.funding_confirmed.v1.json`, `expedition.funding_rejected.v1.json` (landed in #335)
- Canonical valid and invalid envelope fixtures live under `pkg/events/testdata/fixtures/` and are exercised alongside `Publisher.Publish` contract-parity tests in `pkg/events/schema_test.go`.
- Validation is opt-in via `events.WithSchemaValidation(events.DefaultSchemaValidator())` on `NewIdempotentHandler` (preserving synthetic unit-test payloads) and wired on all production consumers in `daily-service`, `ship-service`, and `expedition-service`. In the pre-transaction fast path it validates `envelope.v1.json`, asserts `env.EventType == eventType`, and validates `env.Payload` against `<event_type>.v<payload.version>.json` using strict base-10 integer version parsing. Violations return `events.NonRetryable(...)`, routing directly to `galaxify.dead_letters` on attempt 1 (ADR-0018).

```go
// Publisher side — services that emit events.
type PublisherChannel interface { /* subset of amqp091.Channel */ }
type Publisher struct { /* ... */ }
func NewPublisher(channel PublisherChannel, opts ...Option) (*Publisher, error)
//   - Accepts functional options; WithLogger(logger *slog.Logger) sets the
//     logger used for debug output (defaults to slog.Default()).
func (p *Publisher) Publish(ctx context.Context, eventType string, payload any) error
//   - Generates event_id (UUID v4).
//   - Sets occurred_at (now).
//   - Wraps payload in envelope, serializes to JSON.
//   - Reads request_id from ctx, sets as AMQP header x-request-id.
//   - Publishes to galaxify.events with routing key = eventType.
//   - Returns error if publish fails (caller — typically the outbox drain — is
//     responsible for retry/leave-pending semantics).

// Subscriber side — services that receive events.
type SubscriberChannel interface { /* subset of amqp091.Channel */ }
type RetryPublisher interface { /* confirmed retry publish seam */ }
type RetryChannelOpener func() (PublisherChannel, error)
type Subscriber struct { /* ... */ }
func NewSubscriber(channel SubscriberChannel, serviceName string, opts ...Option) (*Subscriber, error)
//   - Accepts functional options: WithLogger(logger *slog.Logger),
//     WithRetrySchedule(delays []time.Duration) (default 1s, 5s, 15s, 60s, 180s),
//     WithRetryChannelOpener(opener RetryChannelOpener), and
//     WithRetryPublisher(publisher RetryPublisher).
func (s *Subscriber) On(eventType string, handler HandlerFunc)
//   - Registers a handler for one event type.
//   - Internally creates a queue bound to galaxify.events and <service>.retry
//     with routing key = eventType. Queue is auto-delete=false, durable=true.
func (s *Subscriber) Start(ctx context.Context) error
//   - Declares per-service retry topology and begins consuming; non-blocking.
func (s *Subscriber) Shutdown(ctx context.Context) error
//   - Cancels consumers, waits for in-flight handlers, closes subscriber and
//     retry publish channels.

// Error classification helpers (ADR-0018):
func Retryable(err error) error
func NonRetryable(err error) error
func IsRetryable(err error) bool
//   - Honors explicit Retryable/NonRetryable wrappers (outermost wins),
//     transient PostgreSQL SQLSTATEs (08xxx, 40001, 40P01, 53xxx, 57P01-57P03),
//     and network/deadline errors; fails closed to non-retryable on 22xxx/23xxx
//     SQLSTATEs, JSON/UUID decode errors, and unmarked domain errors.

type HandlerFunc func(ctx context.Context, eventType string, payload []byte) error
//   - Receives the raw JSON payload; consumer is responsible for unmarshaling
//     into its own typed struct (typically the canonical type from pkg/events).
//   - ctx carries request_id (from AMQP header) and event_id (from envelope).
```

### Idempotency

Consumers dedupe on `event_id`. Per-service table:

```sql
CREATE TABLE processed_events (
    event_id     UUID PRIMARY KEY,
    processed_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX processed_events_processed_at_idx ON processed_events (processed_at);
```

Consumer-side pattern (governed by [ADR-0010](../adr/0010-idempotent-consumer-pipeline.md) and specified in [`idempotent-consumer-pipeline.md`](./idempotent-consumer-pipeline.md)):

Consumers wrap their domain mutations in `events.NewIdempotentHandler[T]`, which atomically checks `processed_events`, executes the domain handler, and commits the transaction:

```go
subscriber.On("user.created", events.NewIdempotentHandler(
    pool,
    func(tx pgx.Tx) events.IdempotencyStore { return database.New(tx) },
    consumer.HandleUserCreated,
    events.WithLogger(logger),
))
```

**Retention: 30 days** via nightly cron per consumer service:

```sql
DELETE FROM processed_events WHERE processed_at < now() - interval '30 days';
```

---

## 2. Auth model (`pkg/auth`)

### Algorithm

EdDSA (Ed25519). User Service holds the keypair; non-user services hold the
public key via JWKS. See ADR-0003 for the full rationale.

### Keypair bootstrap

User Service generates the keypair on first startup if `JWT_PRIVATE_KEY_PATH`
is not set, writing to a configured path (e.g., `./keys/jwt-private.pem` and
`./keys/jwt-public.pem`). On subsequent startups, the existing keypair is
loaded. The public key is exposed via JWKS.

### JWKS endpoint

`GET /.well-known/jwks.json` on User Service returns:

```json
{
  "keys": [
    {
      "kid": "2026-08-31",
      "kty": "OKP",
      "crv": "Ed25519",
      "x": "<base64url-encoded public key>",
      "use": "sig",
      "alg": "EdDSA"
    }
  ]
}
```

### JWT claims

```json
{
  "sub": "user_id (UUID)",
  "iss": "galaxify-user-service",
  "aud": "galaxify",
  "iat": 1725024131,
  "exp": 1725027731,
  "email": "user@example.com"
}
```

### Lifetimes

- **Access token**: 15 minutes.
- **Refresh token**: 7 days. **Single-use** — rotated on every
  `POST /auth/refresh` call. The old refresh token is invalidated atomically
  with the issuance of the new one.

### Verification flow (non-user service)

The auth middleware in `pkg/sharedhttp/middleware.go`:

1. Read `Authorization: Bearer <token>`.
2. Decode JWT header, extract `kid`.
3. Look up `kid` in `auth.SimpleJWKSCache`. The cache has no time-based TTL;
   when `kid` is missing, the middleware **force-refreshes** the JWKS
   document (subject to a 10-second cooldown) and retries.
4. If still missing, return 401 with code `AUTH_UNKNOWN_KID`.
5. Verify signature with the public key (EdDSA).
6. Verify `iss == "galaxify-user-service"`, `aud == "galaxify"`, `exp > now`.
7. Set `userID` (from `sub`) into `context.Context` for handler use.

The complete error-code matrix emitted by the middleware
(`AUTH_MISSING_HEADER`, `AUTH_INVALID_TOKEN`, `AUTH_MISSING_KID`,
`AUTH_UNKNOWN_KID`, `AUTH_KEY_FETCH_FAILED`) is documented in
[ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md).

### Password hashing

argon2id via `alexedwards/argon2id` with default params. The hashing function
lives in `pkg/auth/password.go` (`auth.HashPassword` /
`auth.ComparePasswordAndHash`) for reuse; User Service calls it from its
signup handler.

### Refresh token storage

User Service owns the `refresh_tokens` table. `pkg/auth` defines the
`RefreshTokenStore` interface; User Service provides the implementation:

```go
type RefreshTokenStore interface {
    Rotate(ctx context.Context, presentedToken string) (newToken string, userID string, err error)
    // Rotate atomically invalidates `presentedToken` and inserts a fresh one
    // bound to the same user. Returns ErrInvalidRefreshToken if the presented
    // token is unknown or already used.
}
```

This decoupling lets `pkg/auth` be tested with a mock store and keeps the
auth package free of User Service's specific schema.

---

## 3. HTTP error envelope (`pkg/sharedhttp`)

> Design rationale, alternatives considered, and the full contract:
> [ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md).
> This section records the on-the-wire shape the spec and tests assert
> against.

### Shape

Every error response has this shape:

```json
{
  "error": {
    "code": "DAILY_NOT_FOUND",
    "message": "Daily task not found"
  }
}
```

The `X-Request-Id` response header is set on every response (success and
error) — it does **not** appear in the envelope body. See §4 for the
middleware that propagates it.

### Code naming

`code` is flat SCREAMING_SNAKE with a service prefix. Each service owns its
prefix by convention; there is no central registry. Code review enforces
uniqueness.

- **User Service**: `USER_NOT_FOUND`, `USER_EMAIL_TAKEN`,
  `USER_INVALID_CREDENTIALS`, `USER_USERNAME_TAKEN`
- **Daily Service**: `DAILY_NOT_FOUND`, `DAILY_ALREADY_COMPLETED`
- **Ship Service**: `SHIP_NOT_FOUND`, `SHIP_INSUFFICIENT_MATERIALS`,
  `SHIP_HULL_FULL`
- **Expedition Service**: `EXPEDITION_NOT_FOUND`, `EXPEDITION_ALREADY_ACTIVE`, `EXPEDITION_SHIP_STATE_NOT_READY`
- **Cross-cutting**: `AUTH_MISSING_HEADER`, `AUTH_INVALID_TOKEN`,
  `AUTH_MISSING_KID`, `AUTH_UNKNOWN_KID`, `AUTH_KEY_FETCH_FAILED`,
  `VALIDATION_FAILED`, `INTERNAL_ERROR`

### Validation errors

422 Unprocessable Entity for validation failures:

```json
{
  "error": {
    "code": "VALIDATION_FAILED",
    "message": "request validation failed",
    "details": {
      "field_errors": {
        "title": "is required",
        "difficulty": "must be one of: EASY, MEDIUM, HARD"
      }
    }
  }
}
```

`details.field_errors` is a flat `{field: human_message}` map.

### Malformed JSON

A request body that fails to parse returns 400 Bad Request with
`code: VALIDATION_FAILED` and a `details.field_errors` map indicating the
parse failure (e.g., `{"body": "invalid JSON"}`).

### Internal errors

500 Internal Server Error returns a generic message:

```json
{
  "error": {
    "code": "INTERNAL_ERROR",
    "message": "An unexpected error occurred"
  }
}
```

The actual error is logged with the `request_id` so support can correlate
logs to the failed request. The `X-Request-Id` response header is the lookup
key.

### Status ↔ code mapping

Codes are **not** derivable from HTTP status — they're orthogonal. Clients
branch on `code`, not status. Multiple errors can share a status (e.g.,
`USER_EMAIL_TAKEN` is 409 Conflict; `USER_INVALID_CREDENTIALS` is 401
Unauthorized).

---

## 4. Cross-cutting HTTP middleware (`pkg/sharedhttp`)

> Design rationale and contract: see
> [ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md).
> This section records the middleware behavior on the wire.

### Request ID middleware

Every service installs this middleware at the top of its handler chain:

1. Read `X-Request-Id` from incoming request. If absent, generate UUID v4.
2. Put in `context.Context` via a private key type.
3. Set `X-Request-Id` response header on every response (success and error).
4. Provide `RequestIDFromContext(ctx) string` for handlers and loggers.

The middleware is the single source of `request_id` — handlers read it from
ctx, never from a parameter.

### Logging convention

Every service uses `log/slog` with JSON handler in production. Log lines
include `request_id`, `service`, and any handler-specific structured fields.
A full observability middleware (structured log line per request, request
duration, response status) is deferred to a future ticket — see the map's
"Not yet specified" section under Observability.

---

## 5. Health Check Endpoint

Every Galaxify service provides a standard health check endpoint to indicate it is running and responsive.

### `GET /health`

**Response (200 OK):**

```json
{
  "status": "ok",
  "service": "user-service"
}
```

- `status` is always `"ok"` if the service is reachable.
- `service` is the name of the service (e.g., `"user-service"`, `"daily-service"`).
- This endpoint does not require authentication and is not protected by the `RequireAuth` middleware.

---

## 6. Outbox pattern (`pkg/events/outbox.go`)

See ADR-0004 for the full rationale. This section records the schema and the
Go helpers.

**Trigger status.** Both the legacy HTTP-triggered drain (`DrainAfterRequest` + productive-worker drains in `workers/daily-cron` and `workers/expedition-worker`) and the scheduled per-database outbox relay ([ADR-0016](../adr/0016-scheduled-outbox-relay.md), `workers/outbox-relay`, implemented in #334) are now delivered. The schema, handler transaction, and `FOR UPDATE SKIP LOCKED` drain semantics below are shared across both triggers.

### Schema (per publishing service)

```sql
CREATE TABLE outbox (
    id            BIGSERIAL PRIMARY KEY,
    event_id      UUID        NOT NULL UNIQUE,
    event_type    TEXT        NOT NULL,
    payload       JSONB       NOT NULL,
    request_id    TEXT,
    status        TEXT        NOT NULL DEFAULT 'PENDING',  -- PENDING | PUBLISHED
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    published_at  TIMESTAMPTZ
);
CREATE INDEX outbox_pending_idx ON outbox (created_at) WHERE status = 'PENDING';
```

`request_id` stores the originating HTTP request ID for AMQP header propagation.
It is nullable for events created outside an HTTP request.

### Handler pattern

```go
err := h.db.InTx(r.Context(), func(tx pgx.Tx) error {
    if err := updateState(tx, ...); err != nil {
        return err
    }
    return insertOutboxRow(tx, eventID, "entity.verb", payload)
})
if err != nil {
    sharedhttp.WriteInternal(w, r, err, logger)
    return
}
sharedhttp.WriteJSON(w, http.StatusOK, ...)
```

The drain is triggered after the response completes via the middleware wrapping the router in `main.go`:

```go
srv := &http.Server{
    Addr:    httpAddr,
    Handler: sharedhttp.RequestIDMiddleware(outboxDrainer.DrainAfterRequest(mux, 50)),
}
```

### Drain function

`OutboxDrainer.DrainBatch(ctx, maxRows)` returns a `DrainResult` (`Claimed`, `Published`, `Failed`, `Err`) so callers such as `workers/outbox-relay` can distinguish empty batches, partial publication failures, and transaction failures; `Drain(ctx, maxRows)` preserves the void signature for `DrainAfterRequest` and existing worker callers.

```go
func (drainer *OutboxDrainer) Drain(ctx context.Context, maxRows int32) {
    _ = drainer.DrainBatch(ctx, maxRows)
}
```

### Legacy triggers vs. scheduled outbox relay

The legacy HTTP-triggered drain (`DrainAfterRequest`) and productive-batch drains in `workers/daily-cron` and `workers/expedition-worker` couple event latency to user activity or new domain work: with no traffic, committed `PENDING` rows wait for the next request or productive tick.

`workers/outbox-relay` implements [ADR-0016](../adr/0016-scheduled-outbox-relay.md): four per-database scheduled Jobs (`deploy/aca/jobs/outbox-relay-{user,daily,ship,expedition}.yaml`, plus local 60-second scheduling in `scripts/dev.mjs`) that drain each service's `outbox` table on a one-minute schedule through the same `OutboxBatch`/`OutboxDrainer` seam, preserving the schema, handler transaction, `FOR UPDATE SKIP LOCKED` arbitration, and `event_id`-based idempotency contract.

### Scheduled-relay runtime behavior

Per ADR-0016, `workers/outbox-relay` implements:

- Four independently configured ACA Jobs (cron `* * * * *` UTC, `parallelism: 1`, `replicaCompletionCount: 1`, `replicaTimeout: 60`, `replicaRetryLimit: 1`, shared image from `workers/outbox-relay/Dockerfile`), each holding only its own service `DATABASE_URL` plus `RABBITMQ_URL`. No central all-DB credential and no in-app persistent polling; API scale-to-zero is preserved.
- Finite executions: jobs exit even on empty tables, and each tick queries existing pending rows. Bounded `FOR UPDATE SKIP LOCKED` batches (default 50 rows, max 20 total attempted batches per invocation including failed attempts) hold locks through publish ack, `MarkPublished`, and commit — no early lock-release leases. A batch with any failed publication counts as failed for retry/outcome purposes even if other rows published; unpublished rows stay `PENDING` rather than being discarded.
- Bounded operation: 45-second execution budget, max 3 consecutive failed batch attempts with exponential full-jitter waits capped at 1 then 2 seconds, cancellable I/O, bounded SIGTERM handling (stops claiming new rows while allowing in-flight work within the remaining budget), and nonzero exit on failure, retry exhaustion, cancellation, or deadline expiry (normal batch-cap stop logs `capacity_limited=true` and exits 0).
- At-least-once semantics: publish-then-crash may replay an event; consumers dedupe on `event_id` and the relay never regenerates `event_id`, `request_id`, `occurred_at`, or payload/event type. Failed publications stay `PENDING`.
- Delivery objective: two minutes from committed outbox write to confirmed broker publish under healthy, within-capacity conditions only — not a hard SLA or end-to-end consumer-convergence guarantee.

### `workers/daily-cron` uses the outbox

The missed-daily cron worker (`workers/daily-cron`) stages each `daily.missed`
event in the shared `outbox` table **inside the same transaction** as the
`MISSED` rollover, then drains the outbox after each non-empty batch with the
same `pkg/events.OutboxDrainer` used by the HTTP services (bounded to 50 rows
per drain). It shares `daily_db` and therefore the `outbox` table with
`daily-service`.

---

## 7. Implementation tickets

This spec graduates into the following implementation tickets, all children of
map #8:

1. **`pkg/events` package** — envelope, Publisher, Subscriber, per-event-type
   structs, idempotent consumer pipeline (per ADR-0010), outbox drain helper.
2. **`pkg/auth` package** — Ed25519 keypair generation, JWT signing/verification,
   JWKS fetcher with TTL + force-refresh, HTTP middleware, refresh token store
   interface, password hashing.
3. **`pkg/sharedhttp` package** — ErrorResponse struct, WriteError,
   WriteValidationError, WriteInternal helpers, and the request ID
   middleware (per [ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md)).
   (Originally specified as `pkg/httperr` + `pkg/http`; the two packages were
   merged into `pkg/sharedhttp` for consistency.)

Per-service implementation (User Service signup/login/refresh/JWKS endpoint;
Daily/Ship/Expedition handlers and consumers) is specified in the per-service
spec tickets (#9, #13, #12, #10), which are unblocked once these three
implementation tickets land.

## Ship snapshot payload version 2 (#324)

**Status: implemented (#324).**

[ADR-0015](../adr/0015-ship-snapshot-aggregate-revisions.md) adds a required
positive signed 64-bit `revision` to `ShipStatusUpdated` payload version 2.
The envelope version remains unchanged. Aggregate revision orders committed
writes to one Ship; it is distinct from schema version, event identity, and
timestamps. Existing event-ID deduplication and transactional outbox semantics
remain in force. The ADR specifies strict-newer cache application, legacy
snapshot acknowledgment, validation failures, and the coordinated maintenance
cutover; zero-downtime mixed-version operation is not required.

---

## 8. Distributed Trace Context Propagation (`pkg/telemetry`, #326)

Governed by [ADR-0019](../adr/0019-distributed-trace-context-propagation.md).

### Telemetry bootstrap (`pkg/telemetry`)

- `telemetry.Setup(ctx, serviceName, opts...)` configures W3C `TraceContext` propagation, `ParentBased(TraceIDRatioBased(ratio))` sampling (`OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG`, defaulting to `1.0`), `service.name` resource attribute, and OTLP/HTTP (`otlptracehttp`) export when `OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) is set and `OTEL_SDK_DISABLED != "true"`.
- When no OTLP endpoint is configured, `Setup` installs a live non-exporting `TracerProvider` so valid `traceparent`/`tracestate` IDs are still generated, persisted, propagated, and logged with zero network I/O.
- Local development uses `jaegertracing/all-in-one` in `docker-compose.yml` (OTLP/HTTP `:4318`, Jaeger UI `:16686`).

### HTTP ingress & structured logging (`pkg/sharedhttp`)

- `sharedhttp.TracingMiddleware` extracts W3C `traceparent`/`tracestate` (capping `tracestate` at `<= 512` ASCII bytes and dropping invalid/oversized values) and opens a `SpanKindServer` span named `<METHOD> <route_pattern>`, recording `request_id`, `http.request.method`, `http.route`, `http.response.status_code`, and Galaxify `error.code`. Absent or malformed `traceparent` never returns `4xx` and starts a fresh root trace.
- `sharedhttp.NewSlogHandler` wraps `telemetry.NewSlogHandler` so context-aware `slog` records carry `trace_id`, `span_id`, and `request_id` whenever present in `ctx`.

### Outbox & RabbitMQ propagation (`pkg/events`)

- Every service `outbox` table and mirrored worker schema stores nullable `traceparent TEXT` and `tracestate TEXT` alongside `request_id`.
- `OutboxDrainer.Drain` strips any ambient span/request ID from `ctx`, records an internal `outbox.drain` batch span, and for each `OutboxRecord` extracts only that row's `traceparent`/`tracestate` onto a clean context as the parent of a `SpanKindProducer` span (`<event_type> publish`) linked via Span Link to `outbox.drain`.
- `Publisher.Publish` injects W3C `traceparent`/`tracestate` into AMQP `Publishing.Headers` alongside `x-request-id` (keeping `Envelope` JSON unchanged per ADR-0005).
- `Subscriber` extracts `traceparent`/`tracestate` from `Delivery.Headers` into a `SpanKindConsumer` span (`<event_type> process`). Delayed/republish retries preserve the upstream `traceparent`/`tracestate` as sibling spans, recording `retry_count` (`x-retry-count`) and linking to `x-prior-span-context` when present.
- Tokens, passwords, emails, usernames, Daily `title`/`description`, raw bodies, SQL parameters, and credential-bearing URLs are excluded from all spans, links, `tracestate`, and logs.

### Event-delivery health metrics (`pkg/telemetry`, `pkg/events`, #338)

#### Exposure architecture

- `telemetry.Setup(ctx, serviceName, opts...)` initializes an OpenTelemetry `MeterProvider` alongside `TracerProvider` with zero network I/O by default:
  - **HTTP services (`user-service`, `daily-service`, `ship-service`, `expedition-service`)** attach an in-memory OpenTelemetry Prometheus exporter (`go.opentelemetry.io/otel/exporters/prometheus`, with scope info disabled so series stay clean) and expose an unauthenticated internal operational endpoint `GET /metrics` via `telemetry.RegisterMetricsRoute(mux)` (excluded from `docs/openapi/*.yaml`). `OutboxDrainer.DrainAfterRequest` skips `/metrics` so scrapes never trigger outbox drains or inflate publish failure counts during broker outages.
  - **Short-lived scheduled jobs (`workers/outbox-relay`) and background workers (`workers/daily-cron`, `workers/expedition-worker`)** support optional OTLP/HTTP metric push (`otlpmetrichttp`) gated **strictly** on `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` (when `OTEL_SDK_DISABLED != "true"`). Leaving `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` unset while `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` points traces at local Jaeger performs zero `/v1/metrics` pushes and preserves ADR-0016 scale-to-zero behavior without requiring an always-on HTTP server or Pushgateway.

#### Metric catalog, units, buckets, and cardinality rules

All 6 event-delivery health metrics use strictly bounded labels. **`player_id`, `user_id`, `event_id`, `request_id`, `trace_id`, and raw error strings are forbidden as metric labels.**

| Metric | Instrument | Unit | Allowed Labels | Buckets / Domain | Source |
| --- | --- | --- | --- | --- | --- |
| `galaxify_outbox_pending_count` | ObservableGauge | `{events}` | `service` | `>= 0` (`0` when empty) | `events.RegisterOutboxMetrics` via `CountAndOldestPendingOutbox` (`2s` timeout, uses `outbox_pending_idx`) |
| `galaxify_outbox_oldest_pending_age_seconds` | ObservableGauge | `s` | `service` | `>= 0` (`0` when empty) | `events.RegisterOutboxMetrics` via `CountAndOldestPendingOutbox` (`2s` timeout, uses `outbox_pending_idx`) |
| `galaxify_outbox_publish_duration_seconds` | Histogram | `s` | `service`, `event_type`, `outcome` (`success` \| `error`) | `[0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10]` | `OutboxDrainer.DrainBatch` around `Publisher.Publish` |
| `galaxify_outbox_publish_failures_total` | Counter | `{failures}` | `service`, `event_type` | monotonic counter | `OutboxDrainer.DrainBatch` on `Publisher.Publish` error |
| `galaxify_event_consumer_retries_total` | Counter | `{retries}` | `service`, `event_type`, `retry_tier` (`1`..`5`) | monotonic counter | `Subscriber.handleDelivery` after confirmed retry publish |
| `galaxify_event_dlq_messages_total` | Counter | `{messages}` | `service`, `event_type`, `reason` (`non_retryable` \| `exhausted` \| `unregistered`) | monotonic counter (`event_type="unknown"` when `reason="unregistered"`) | `Subscriber.handleDelivery` on `Nack(false, false)` to `galaxify.dlx` |

- `events.NewOutboxDrainer` accepts `events.WithDrainerServiceName(name)` (defaulting to `"unknown"` when unset) and is wired in all 4 HTTP services, `workers/daily-cron`, `workers/expedition-worker`, and `workers/outbox-relay` (`cfg.ServiceName`).
- Outbox backlog scrapes run a single query (`CountAndOldestPendingOutbox`) with a strict `2s` timeout; on DB error, the callback logs a warning and omits the observation rather than emitting misleading zeros.

#### Operational thresholds (aligned with ADR-0016)

Thresholds are anchored to [ADR-0016](../adr/0016-scheduled-outbox-relay.md)'s **2-minute healthy commit-to-broker-ack delivery objective** (45s relay execution budget, 50-row batch size, 20-batch cap = 1,000 rows/run). These are operational inspection/alerting thresholds, **not** a hard SLA or end-to-end projection guarantee:

| Metric | Warning | Critical | Rationale |
| --- | --- | --- | --- |
| `galaxify_outbox_oldest_pending_age_seconds` | `> 120s` | `> 300s` | Exceeds ADR-0016's 2-minute healthy objective (`120s`); `> 300s` indicates a multi-minute outage or stalled relay. |
| `galaxify_outbox_pending_count` | `> 500` | `> 1000` | `500` is 50% of single-run relay capacity (`20 batches * 50 rows = 1000`); `> 1000` exceeds one scheduled run. |
| `galaxify_outbox_publish_duration_seconds` | `p95 > 1s` | `p95 > 5s` | High per-message publish latency threatens the 45-second relay execution budget on 50-row batches. |
| `galaxify_outbox_publish_failures_total` | Sustained rate `> 0` over `2m` | 2+ consecutive relay runs failing or retry exhaustion | Indicates broker connectivity or publisher confirmation failures leaving rows `PENDING`. |
| `galaxify_event_dlq_messages_total` | Any `increase > 0` | Sustained increase or critical domain event in DLQ | Permanently rejected or retry-exhausted messages require operator inspection/replay via `workers/dlq-replay` (#336). |

#### Runnable local Daily-to-Ship trace & broker outage/recovery walkthrough

Prerequisites: Docker Compose, Go, `goose`, `curl`, and `jq`.

1. **Start the local stack with Jaeger tracing enabled** (`OTEL_EXPORTER_OTLP_METRICS_ENDPOINT` remains unset so services/workers emit zero failing `/v1/metrics` pushes to Jaeger):

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 make dev
```

Wait until all services report healthy (`user-service` `:8081`, `daily-service` `:8082`, `ship-service` `:8083`, `expedition-service` `:8084`, Jaeger UI `http://localhost:16686`).

2. **Sign up a Player, create a Daily, and verify the healthy Daily-to-Ship trace**:

```sh
# 2a. Register a Player and capture the access token
TOKEN=$(curl -sS -X POST http://localhost:8081/users \
  -H 'Content-Type: application/json' \
  -d "{\"email\":\"trace-$(date +%s)@example.com\",\"username\":\"trace_$(date +%s)\",\"password\":\"secret123\"}" \
  | jq -r '.access_token')

# 2b. Wait briefly for user.created to provision daily_db and ship_db
sleep 2
curl -sS http://localhost:8083/ships/me -H "Authorization: Bearer $TOKEN" | jq .

# 2c. Create a MEDIUM Daily (+20 materials on completion)
DAILY_ID=$(curl -sS -X POST http://localhost:8082/dailies \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"title":"Trace walkthrough","difficulty":"MEDIUM","due_date":"2030-01-01T12:00:00Z","time_zone":"UTC"}' \
  | jq -r '.id')

# 2d. Complete the Daily with an explicit traceparent so you can look up the trace directly
TRACE_ID=$(openssl rand -hex 16)
SPAN_ID=$(openssl rand -hex 8)
curl -sS -X POST "http://localhost:8082/dailies/$DAILY_ID/complete" \
  -H "Authorization: Bearer $TOKEN" \
  -H "traceparent: 00-$TRACE_ID-$SPAN_ID-01" | jq .
echo "Healthy trace_id: $TRACE_ID"

# 2e. Confirm Ship materials increased by 20 and daily-service outbox backlog is 0
sleep 2
curl -sS http://localhost:8083/ships/me -H "Authorization: Bearer $TOKEN" | jq .
curl -sS http://localhost:8082/metrics | grep '^galaxify_outbox_'
```

Open Jaeger at `http://localhost:16686/trace/<TRACE_ID>` and confirm one continuous causal trace:
- `daily-service`: `POST /dailies/{id}/complete` (`SpanKindServer`)
- `daily-service`: `daily.completed publish` (`SpanKindProducer`, linked via Span Link to internal `outbox.drain`)
- `ship-service`: `daily.completed process` (`SpanKindConsumer`)
- `ship-service`: `ship.status_updated publish` (`SpanKindProducer`, linked via Span Link to `outbox.drain`)

3. **Exercise a RabbitMQ outage and verify outbox metrics + recovery**:

```sh
# 3a. Create a second Daily while the stack is healthy
DAILY2_ID=$(curl -sS -X POST http://localhost:8082/dailies \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"title":"Outage recovery walkthrough","difficulty":"HARD","due_date":"2030-01-01T12:00:00Z","time_zone":"UTC"}' \
  | jq -r '.id')

# 3b. Simulate a broker outage
docker compose stop rabbitmq

# 3c. Complete the second Daily — HTTP still commits and returns 200 OK; outbox row stays PENDING
OUTAGE_TRACE_ID=$(openssl rand -hex 16)
OUTAGE_SPAN_ID=$(openssl rand -hex 8)
curl -sS -X POST "http://localhost:8082/dailies/$DAILY2_ID/complete" \
  -H "Authorization: Bearer $TOKEN" \
  -H "traceparent: 00-$OUTAGE_TRACE_ID-$OUTAGE_SPAN_ID-01" | jq .
echo "Outage trace_id: $OUTAGE_TRACE_ID"

# 3d. Observe rising backlog, age, and publish failures on daily-service /metrics
sleep 2
curl -sS http://localhost:8082/metrics | grep '^galaxify_outbox_'
# Expect:
#   galaxify_outbox_pending_count{service="daily-service"} 1
#   galaxify_outbox_oldest_pending_age_seconds{service="daily-service"} > 0
#   galaxify_outbox_publish_failures_total{event_type="daily.completed",service="daily-service"} >= 1

# 3e. Restore RabbitMQ and let scheduled workers/outbox-relay drain the pending row
# (or invoke workers/outbox-relay immediately instead of waiting up to 60s)
docker compose start rabbitmq
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 \
  SERVICE_NAME=daily \
  DATABASE_URL=postgres://postgres:password@localhost:5432/daily_db \
  RABBITMQ_URL=amqp://guest:guest@localhost:5672/ \
  ./workers/outbox-relay/bin/outbox-relay

# Confirm daily-service outbox backlog returned to 0 immediately after relay drain
curl -sS http://localhost:8082/metrics | grep '^galaxify_outbox_'
# Expect:
#   galaxify_outbox_pending_count{service="daily-service"} 0
#   galaxify_outbox_oldest_pending_age_seconds{service="daily-service"} 0

# 3f. Reconnect ship-service to RabbitMQ so its subscriber consumes the durable
# ship-service.daily.completed queue (amqp091-go does not auto-reconnect on
# broker restart; restarting ship-service or `make dev` re-establishes the consumer)
# Once ship-service reconnects, confirm Ship materials increased by +30 (HARD):
sleep 2
curl -sS http://localhost:8083/ships/me -H "Authorization: Bearer $TOKEN" | jq .
```

Open Jaeger at `http://localhost:16686/trace/<OUTAGE_TRACE_ID>` and verify the delayed `outbox-relay` publish (`daily.completed publish`) and `ship-service` consumption (`daily.completed process`) appear under the **original** `OUTAGE_TRACE_ID`.

---

## Approved follow-up: Live Player Event Streaming (SSE) (#328)

**Status: approved contract, not implemented.** Delivery belongs to follow-up
tickets #340 (backend `apps/notification-service`) and #349 (frontend stream
client).

[ADR-0021](../adr/0021-authenticated-sse-player-notifications.md) defines the
approved transport and security contract for one-way Player event streaming:

### Service ownership and replica fan-out

- **Stateless service:** `apps/notification-service` exposes
  `GET /events/stream` (proxied at `/api/notifications/events/stream`) with no
  database, independent ACA scale-to-zero / horizontal scaling, `WriteTimeout: 0`,
  and `ReadHeaderTimeout: 10s`.
- **Per-replica exclusive queues:** Each running replica declares a transient,
  exclusive, auto-delete queue (`notifications.replica.<instance-id>`,
  `durable=false, exclusive=true, autoDelete=true`, **no**
  `x-dead-letter-exchange`) bound to `galaxify.events` for the notification
  routing keys. Replicas receive every candidate event without sticky sessions,
  without competing against durable domain-consumer queues, and without
  polluting `galaxify.dead_letters`.

### Authentication, expiry, and player isolation

- **Handshake:** `sharedhttp.AuthHandshake.RequireAuth` validates
  `Authorization: Bearer <access-jwt>` locally via EdDSA/JWKS (ADR-0003) before
  writing `200 text/event-stream`. Pre-stream failures return the standard
  ADR-0006 JSON envelope (`401 AUTH_MISSING_HEADER | AUTH_INVALID_TOKEN |
  AUTH_MISSING_KID | AUTH_UNKNOWN_KID`, `500 AUTH_KEY_FETCH_FAILED`). Tokens must
  never appear in URLs or query parameters.
- **Player isolation:** `userID` is taken exclusively from verified JWT
  `claims.Subject` (`sub`). Replicas index active streams by `userID` and
  dispatch an event only when `event.UserID == stream.userID`, closing all
  active streams for `userID` if `user.deleted` is observed.
- **Stream expiry and residual validity:** The server binds each stream's
  context to `claims.ExpiresAt.Time` (`≤ 15 min` per `auth.AccessTokenLifetime`),
  optionally emits `event: stream.expired\ndata: {}\n\n`, and closes cleanly at
  `exp`. Consistent with [`docs/specs/user-service.md`](./user-service.md) §9
  (#332), stateless access JWTs retain up to their ≤ 15-minute residual
  validity window on logout or password change; no token denylist or per-request
  `user_db` lookup is introduced.

### Wire contract and non-authoritative hints

- **Response headers:** `200 OK`, `Content-Type: text/event-stream`,
  `Cache-Control: no-cache, no-transform`, `X-Accel-Buffering: no`.
- **Frames:** Advisory `retry: 3000\n\n` on open, `: keepalive\n\n` every **20
  seconds** (below ACA Envoy's ~240s idle timeout), optional
  `event: stream.expired\ndata: {}\n\n` at `exp`, and `event: player.changed`
  for `daily.completed`, `daily.missed`, `ship.status_updated`,
  `expedition.launched`, and `expedition.completed`:

```text
id: <event_id>
event: player.changed
data: {"event_id":"<uuid>","event_type":"ship.status_updated","occurred_at":"<rfc3339>","resource":"ship","entity_id":"<optional-uuid>"}

```

- **Non-authoritative payload:** `data` carries only hint metadata (`event_id`,
  `event_type`, `occurred_at`, `resource`, optional `entity_id`)—never
  balances, hull health, or reward amounts.

### Slow-client backpressure, shutdown, and target latency

- **Bounded per-client buffer:** Each connection owns a bounded outbound channel
  (initial default: **16 events**). RabbitMQ fan-out dispatch is strictly
  non-blocking (`select { case ch <- evt: default: closeSlowClient() }`). On
  buffer overflow or write deadline exceeded, the server closes that slow
  client's stream so it reconnects with jittered backoff and refetches.
- **Shutdown:** On `SIGTERM`, drain active streams within a short grace window
  (5s) and close cleanly.
- **Target latency:** `< 1s p95` from broker publish to browser SSE under
  healthy conditions; end-to-end commit-to-browser latency is bounded upstream by
  outbox drain behavior (sub-second under HTTP-triggered/active-worker drains;
  up to ADR-0016's 2-minute objective for scheduled-only outbox drains).

---

## Approved follow-up: Expedition funding event contracts (#323)

**Status: approved contract, not implemented.** The version 1 event definitions
above describe the delivered baseline.

[ADR-0017](../adr/0017-expedition-funding-state-machine.md) defines the
approved three-event funding contract on `galaxify.events` (using the standard
`pkg/events` envelope; `expedition.funding_requested` replaces
`expedition.launched` at launch time once #335 and #348 ship):

```go
// pkg/events/expedition_funding_requested.go (routing key: "expedition.funding_requested")
type ExpeditionFundingRequested struct {
    Version           int    `json:"version"`            // 1
    ExpeditionID      string `json:"expedition_id"`      // UUID
    UserID            string `json:"user_id"`            // UUID
    MaterialsInvested int    `json:"materials_invested"`
}

// pkg/events/expedition_funding_confirmed.go (routing key: "expedition.funding_confirmed")
type ExpeditionFundingConfirmed struct {
    Version           int    `json:"version"`            // 1
    ExpeditionID      string `json:"expedition_id"`      // UUID
    UserID            string `json:"user_id"`            // UUID
    MaterialsInvested int    `json:"materials_invested"`
    HullHealth        int    `json:"hull_health"`        // 0-100 (authoritative at debit)
    MaterialsBalance  int    `json:"materials_balance"`  // post-debit balance
}

// pkg/events/expedition_funding_rejected.go (routing key: "expedition.funding_rejected")
type ExpeditionFundingRejected struct {
    Version           int    `json:"version"`            // 1
    ExpeditionID      string `json:"expedition_id"`      // UUID
    UserID            string `json:"user_id"`            // UUID
    MaterialsInvested int    `json:"materials_invested"`
    Reason            string `json:"reason"`             // "INSUFFICIENT_MATERIALS"
}
```
