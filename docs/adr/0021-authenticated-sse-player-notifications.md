# ADR-0021: Authenticated SSE player notifications

- **Status:** Accepted; approved contract, not implemented
- **Date:** 2026-12-17
- **Source:** Maintainer decisions on [#328](https://github.com/thalesraymond/galaxify-monorepo/issues/328) (part of [#315](https://github.com/thalesraymond/galaxify-monorepo/issues/315))
- **Related:** [ADR-0003](0003-asymmetric-jwt-eddsa-with-jwks.md) (EdDSA/JWKS), [ADR-0005](0005-galaxify-event-bus-topology.md) (event bus topology), [ADR-0006](0006-shared-http-error-envelope-and-request-id.md) (HTTP error envelope), [ADR-0014](0014-deep-downstream-reconciliation-and-balance-gate.md) (Downstream Reconciliation), [ADR-0015](0015-ship-snapshot-aggregate-revisions.md) (Ship aggregate revisions), [ADR-0016](0016-scheduled-outbox-relay.md) (scheduled outbox relay), and [`docs/specs/user-service.md`](../specs/user-service.md) §9 (#332)

## Context

Galaxify's Phase 1 web frontend relies on `DownstreamReconciliation` (ADR-0014) to poll dependent resources on a bounded active-time schedule (`1/2/4/8s`) after a local Player command. That mechanism does not notify an open browser tab when state changes outside a local command—for example, when `workers/daily-cron` rolls over missed Dailies, when `workers/expedition-worker` resolves an Expedition, or when another tab completes an action.

Any live-update transport must fit the repository's settled architectural constraints:

- **Hosting and outbox delivery (ADR-0016):** Target deployment is Azure Container Apps (ACA) with scale-to-zero API replicas and a 1-minute scheduled per-database outbox relay (`* * * * *` UTC, 2-minute commit-to-broker-ack objective under healthy load, awaiting #334; HTTP-triggered and productive-worker drains remain the delivered baseline).
- **Authentication and session boundaries (ADR-0003, #332):** Access tokens are 15-minute EdDSA (Ed25519) JWTs (`auth.AccessTokenLifetime = 15 * time.Minute`) validated locally via JWKS (`GET /.well-known/jwks.json`). On the frontend, access tokens live in memory only (`AccessTokenStore`) and must never appear in URLs, query parameters, logs, or persisted storage. Under #332 (`docs/specs/user-service.md` §9), refresh-token revocation does not immediately invalidate already-issued access JWTs, which retain up to a bounded ≤ 15-minute residual validity until `exp`.
- **Event bus and ordering (ADR-0005, ADR-0015):** Services publish envelopes to topic exchange `galaxify.events` with `event_type` as the routing key. `pkg/events.NewSubscriber` declares durable shared queues (`durable=true, autoDelete=false, exclusive=false`) with `galaxify.dlx` dead-lettering for competing-consumer domain mutations—not multi-replica broadcast fan-out. Under ADR-0015, `ShipStatusUpdated` v2 adds a per-Ship `revision`, reinforcing that events can arrive out of order and that live notifications must not be treated as authoritative state.

## Decision

### D1: Fetch-based Server-Sent Events (no WebSockets, no native `EventSource`)

Use **Server-Sent Events (`text/event-stream`)** consumed in the browser via `fetch()` + `ReadableStream` with an `AbortController` (not browser-native `EventSource`).

- All Player updates are strictly one-way (server → browser); commands continue using standard HTTP via `ApiTransport`.
- Native `EventSource` cannot send `Authorization: Bearer <token>` headers, which would force tokens into URLs or require cookie auth + CSRF surface.
- `fetch()` streaming sends standard `Authorization: Bearer <token>` and optional `X-Request-Id` headers, integrates directly with `AbortController` for teardown, and reuses `SessionManager`'s token rotation and single `AUTH_INVALID_TOKEN` refresh-and-retry lifecycle.

### D2: Dedicated stateless `apps/notification-service`

Host `GET /events/stream` (proxied at `/api/notifications/events/stream` in Vite and ingress) on a dedicated, stateless **`apps/notification-service`**.

- Holds **no database**; validates JWTs locally via `pkg/auth` / `sharedhttp.AuthHandshake.RequireAuth` (JWKS) and subscribes to `galaxify.events` via `pkg/events`.
- Preserves `apps/user-service` as a pure identity and signing boundary without coupling `jwt_keys` or `refresh_tokens` to cross-domain event subscriptions and long-lived SSE connections.
- Enables independent `http.Server` timeout tuning (`WriteTimeout: 0` for SSE, bounded `ReadHeaderTimeout: 10s`) and independent ACA horizontal scaling (scales to 0 when no browsers are connected; scales out without sticky sessions).
- Avoids opening 3–4 concurrent per-service SSE connections per browser tab, which would exhaust HTTP/1.1's 6-connection-per-origin limit.

### D3: Per-replica exclusive auto-delete RabbitMQ queues

Each running `notification-service` replica declares a **transient, exclusive, auto-delete** RabbitMQ queue (`notifications.replica.<instance-id>`, `durable=false, exclusive=true, autoDelete=true`, with **no** `x-dead-letter-exchange`) bound to `galaxify.events` for the notification routing keys.

- Topic-exchange fan-out delivers every candidate event to every active SSE replica without sticky sessions.
- Does not compete with or block durable domain-consumer queues (`ship.*`, `expedition.*`, `daily.*`).
- Omitting `x-dead-letter-exchange` ensures transient notification deliveries never pollute `galaxify.dead_letters`.

### D4: Authentication, token expiry, player isolation, logout, and session replacement

- **Handshake:** `sharedhttp.AuthHandshake.RequireAuth` validates `Authorization: Bearer <token>` locally via EdDSA/JWKS before writing `200 text/event-stream`. Pre-stream errors return the standard ADR-0006 JSON envelope (`401 AUTH_MISSING_HEADER | AUTH_INVALID_TOKEN | AUTH_MISSING_KID | AUTH_UNKNOWN_KID`, `500 AUTH_KEY_FETCH_FAILED`).
- **Player isolation:** Authenticated `userID` comes exclusively from verified JWT `claims.Subject` (`sub`). Replicas index active streams by `userID` and dispatch an event **only** when `event.UserID == stream.userID`. If `user.deleted` is observed for `userID`, the replica closes all active streams for that `userID`.
- **Token expiry during an open stream:** The server binds the stream context to `claims.ExpiresAt.Time` (`≤ 15 min` per `auth.AccessTokenLifetime`), optionally emits `event: stream.expired\ndata: {}\n\n`, and closes the stream cleanly at `exp`. The client proactively rotates ~60s before expiry (when visible and recently active, per `docs/specs/web-frontend.md` §4.2), aborts the old stream, and reconnects with the new Bearer token.
- **Logout, session replacement, and #332 password change:** Locally, `SessionManager` (`onCleared` / `onAuthenticated`, `BroadcastChannel` + `storage`) immediately aborts the active `fetch` `AbortController` and clears stream state. Server-side, per `docs/specs/user-service.md` §9 (#332), stateless EdDSA JWTs remain valid for at most their ≤ 15-minute residual `exp` window; no token denylist or per-request `user_db` lookup is introduced.

### D5: Non-authoritative invalidation hints only

Forward only **non-authoritative invalidation hints** (`event: player.changed`) for player-scoped domain events: `daily.completed`, `daily.missed`, `ship.status_updated`, `expedition.launched`, and `expedition.completed` (plus internal stream termination on `user.deleted`).

The SSE `data` JSON carries **only hint metadata**:

```json
{
  "event_id": "<uuid>",
  "event_type": "ship.status_updated",
  "occurred_at": "<rfc3339>",
  "resource": "ship",
  "entity_id": "<optional-uuid>"
}
```

It **never** carries balances, hull health, or reward amounts. The browser triggers authoritative `GET` reads via `DownstreamReconciliation` and TanStack Query rather than applying SSE payloads as state, enforcing #315, ADR-0015, and #349 at the wire contract level.

### D6: Refetch-on-reconnect and polling fallback

Use **refetch-on-reconnect with no server-side event replay buffer**, paired with silent fallback to `DownstreamReconciliation`.

- On every connect or reconnect (initial mount, network recovery, tab becoming visible, token rotation), the frontend invalidates and refetches visible active queries.
- Reconnect uses bounded exponential backoff with full jitter (`1s, 2s, 4s, 8s, ...` capped at `30s`), and closes/pauses the stream whenever the tab is hidden, offline, or the session is not `authenticated`.
- Incoming `player.changed` hints accelerate active `DownstreamReconciliation` rounds (immediately triggering the observation read for that `resource`) while preserving the `1/2/4/8s` active-time schedule, `SessionGuard`, and Balance Gate as the non-streaming fallback when SSE is unavailable or an event is missed.

### D7: Slow-client backpressure, proxy lifetime constraints, and target latency

- **Slow-client backpressure:** Each client connection owns a bounded outbound channel (initial default: **16 events**). RabbitMQ fan-out dispatch is strictly **non-blocking** (`select { case ch <- evt: default: closeSlowClient() }`). On buffer overflow or write deadline exceeded, the server closes that slow client's stream so it reconnects with backoff and refetches—never blocking RabbitMQ consumption or other Players.
- **Proxy and hosting lifetime:** Emit `Content-Type: text/event-stream`, `Cache-Control: no-cache, no-transform`, and `X-Accel-Buffering: no`. Set `WriteTimeout: 0` on `notification-service` and emit `: keepalive\n\n` heartbeats every **20 seconds** (well below ACA Envoy's ~240s idle timeout). Bound maximum stream lifetime to JWT `exp` (≤ 15 min) and drain on `SIGTERM` with a short grace window (5s).
- **Target latency (aligned with ADR-0016):**
  - *Broker-publish-to-browser-SSE:* **< 1s p95** under healthy broker and service conditions.
  - *End-to-end commit-to-browser:* Bounded by upstream outbox drain latency (sub-second under HTTP-triggered/active-worker drains; up to ADR-0016's **2-minute** objective for scheduled-only outbox drains).

## Alternatives Considered

- **WebSockets:** Unnecessary bidirectional framing, proxy upgrade complexity, and browser `WebSocket` lacks arbitrary `Authorization` header support without subprotocol or query-token workarounds.
- **Native `EventSource` + one-time ticket exchange:** Adds a stateful ticket endpoint and extra round-trip when `fetch()` streaming supports Bearer JWTs directly.
- **Hosting SSE on `user-service` or per-service endpoints:** Coupling `user-service` to cross-domain event fan-out weakens its identity boundary; per-service endpoints exhaust browser connection pools across tabs.
- **Shared durable queue + sticky sessions / Redis pub-sub:** Adds Redis infrastructure or ingress session-affinity coupling when `galaxify.events` already provides topic fan-out.
- **Per-request `user_db` revocation checks or Redis denylist:** Contradicts ADR-0003 and #332's settled stateless-JWT boundary.
- **Carrying full domain payloads in SSE:** Risks clients bypassing authoritative `GET` reads or applying stale/out-of-order snapshots (ADR-0015).
- **Server-side `Last-Event-ID` replay buffer:** In-memory buffers break across scale-to-zero/replica restarts; Redis adds stateful infrastructure for hints superseded by `GET` refetch.
- **Unbounded per-client buffers or blocking consumer sends:** Allows one stalled browser tab to exhaust replica memory or stall domain-event delivery.

## Consequences

Completing #328 is this accepted specification and aligned documentation—not the delivery of the streaming service or frontend client. Follow-up work:

- **#340** — Backend implementation: `apps/notification-service/`, OpenAPI spec (`docs/openapi/notification-service.yaml`), `go.work`, `Makefile`, `docker-compose.yml`, Vite `/api/notifications` proxy, exclusive-queue fan-out, and slow-client/isolation tests.
- **#349** — Frontend implementation: `fetch()` SSE client, MSW stream scenarios, and `DownstreamReconciliation` acceleration/fallback tests.

This documentation-only change does not implement application, schema, OpenAPI, deployment, or CI changes.
