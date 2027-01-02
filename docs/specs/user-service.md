# User Service Spec — Phase 1

This document specifies the User Service for Galaxify Phase 1. It resolves
map ticket [#9](https://github.com/thalesraymond/galaxify-monorepo/issues/9).

The User Service owns user identity, authentication, and token management.
It is the only service that holds the Ed25519 signing keypair and issues JWTs;
all other services verify tokens via the JWKS endpoint exposed here.

Shared contracts this spec builds on:
[cross-cutting.md](cross-cutting.md), [ADR-0003](../adr/0003-asymmetric-jwt-eddsa-with-jwks.md),
[ADR-0006](../adr/0006-shared-http-error-envelope-and-request-id.md).

---

## 1. Domain model

```
User { id (UUID), email, username, password_hash, created_at, updated_at }
```

- **Email**: canonical unique identifier. Normalized to `LOWER(TRIM(email))`
  before storage and lookup.
- **Username**: display name. Stored as-entered; uniqueness enforced on
  `LOWER(username)`. Allowed characters: `[a-zA-Z0-9_-]`, length 3–30.
- **Password**: hashed with argon2id via `pkg/auth.HashPassword` /
  `pkg/auth.ComparePasswordAndHash` (alexedwards/argon2id, default params).

---

## 2. Database schema

All tables live in `user_db`. Migrations are goose SQL files under
`apps/user-service/sql/schema/`.

### 2.1 `users` table

```sql
-- 003_users.sql
-- +goose Up
CREATE TABLE users (
    id            UUID        PRIMARY KEY DEFAULT gen_random_uuid(),
    email         TEXT        NOT NULL UNIQUE,
    username      TEXT        NOT NULL,
    password_hash TEXT        NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE UNIQUE INDEX users_username_lower_idx ON users (LOWER(username));

-- +goose Down
DROP TABLE users;
```

### 2.2 `refresh_tokens` table

```sql
-- 004_refresh_tokens.sql
-- +goose Up
CREATE TABLE refresh_tokens (
    id         BIGSERIAL   PRIMARY KEY,
    user_id    UUID        NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    token      TEXT        NOT NULL UNIQUE,
    family_id  UUID        NOT NULL,
    used       BOOLEAN     NOT NULL DEFAULT false,
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE refresh_tokens;
```

**Token format**: opaque random string (32 bytes, base64url-encoded).
Stored as-is (no hashing).

**Family-based revocation**: all tokens issued from the same login/signup
share a `family_id`. On rotation, the old token is marked `used = true`
(not deleted). If a used token is presented again (reuse detected), all
tokens sharing that `family_id` are deleted, forcing re-login. This
contains token theft — see §4.3.

**Cleanup**: expired tokens (`expires_at < now()`) are eligible for periodic
deletion. A cron or manual cleanup query suffices for Phase 1.

### 2.3 `jwt_keys` table

```sql
-- 005_signing_keys.sql
-- +goose Up
CREATE TABLE jwt_keys (
    kid         TEXT        PRIMARY KEY,
    private_key BYTEA       NOT NULL,
    public_key  BYTEA       NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- +goose Down
DROP TABLE jwt_keys;
```

**Deviation from cross-cutting spec / ADR-0003**: the keypair is stored in
`user_db`, not on the filesystem. This avoids the `JWT_PRIVATE_KEY_PATH` env
var and works correctly when multiple instances scale up — every instance
loads the same keypair from the DB instead of generating its own.

**Bootstrap** (on startup):
1. `SELECT * FROM jwt_keys ORDER BY created_at DESC LIMIT 1`.
2. If zero rows: generate Ed25519 keypair via `pkg/auth`, insert with
   `kid = today's date (YYYY-MM-DD)`.
3. Cache the keypair in memory for the lifetime of the process.

Phase 1 uses a single active keypair. Key rotation (multiple kids) is
deferred.

### 2.4 Outbox table

The service owns an `outbox` table (migration `007_outbox.sql`) plus the shared
sqlc queries (`InsertOutbox`, `ListPendingOutbox`, `MarkOutboxPublished`).
Registration and account deletion stage their `user.created` / `user.deleted`
events **inside the same transaction** as the domain mutation, capturing the
originating request ID — see
[`registration.go`](../../apps/user-service/internal/handler/registration.go)
and [`me.go`](../../apps/user-service/internal/handler/me.go). `main.go` wraps
the mux with `pkg/events.OutboxDrainer.DrainAfterRequest(mux, 50)`: after each
handled request it runs a bounded asynchronous drain of pending rows, calling
`MarkPublished` only after a successful `Publish`
([`pkg/events/outbox.go`](../../pkg/events/outbox.go)). Broker delivery is
therefore asynchronous and independent of the HTTP response; only the staging
is atomic with the domain write (ADR-0004, cross-cutting §6; ADR-0013
supersedes ADR-0004 only for the Expedition ownership exception).
`TestSignup` in
[`registration_test.go`](../../apps/user-service/internal/handler/registration_test.go)
and `TestDeleteMe` in
[`me_test.go`](../../apps/user-service/internal/handler/me_test.go) cover the
staged outbox payload and failure paths.
Consumer-side idempotency (`events.NewIdempotentHandler`) handles duplicate
delivery.

---

## 3. HTTP API

Base URL: `http://localhost:8081` (default `HTTP_ADDR`). All endpoints use
the cross-cutting error envelope and request ID middleware.

### 3.1 `POST /users` — Signup

**Request:**

```json
{
  "email": "user@example.com",
  "username": "spacecadet",
  "password": "secret123"
}
```

**Validation:**

| Field    | Rules                                          |
|----------|------------------------------------------------|
| email    | Required, valid email format, normalized       |
| username | Required, `[a-zA-Z0-9_-]`, 3–30 chars         |
| password | Required, min 8 chars, no max                  |

**Handler flow:**

1. Validate input → 422 `VALIDATION_FAILED` on failure. Validation also
   normalizes the email to `LOWER(TRIM(email))`.
2. Hash password with `auth.HashPassword`.
3. In a single transaction: `INSERT INTO users (email, username,
   password_hash)` and `INSERT INTO outbox` staging the `user.created` event
   with the originating request ID (see §5.1), then commit.
   - Email conflict → 409 `USER_EMAIL_TAKEN`.
   - Username conflict (functional index) → 409 `USER_USERNAME_TAKEN`.
   - A rollback discards both the user row and the staged event.
4. **After** the commit, `tokenIssuer.IssueSession` generates the refresh
   token (32 bytes, crypto/rand, base64url), inserts it into
   `refresh_tokens` with a new `family_id` (UUID v4) and
   `expires_at = now() + 7 days`, and issues the access token via
   `auth.IssueAccessToken(privKey, kid, userID, email)`. Session issuance is
   not part of the user/outbox transaction.
5. Return 201.

**Response (201 Created):**

```json
{
  "user": {
    "id": "uuid",
    "email": "user@example.com",
    "username": "spacecadet",
    "created_at": "2026-09-01T12:00:00Z",
    "updated_at": "2026-09-01T12:00:00Z"
  },
  "access_token": "eyJ...",
  "refresh_token": "dGhpcyBpcy..."
}
```

### 3.2 `POST /auth/login`

**Request:**

```json
{
  "email": "user@example.com",
  "password": "secret123"
}
```

Login by email (not username). Same error for wrong email and wrong
password to prevent user enumeration.

**Handler flow:**

1. Validate input → 422 `VALIDATION_FAILED`.
2. Normalize email.
3. `SELECT * FROM users WHERE email = $1` → not found → 401
   `USER_INVALID_CREDENTIALS`.
4. `auth.ComparePasswordAndHash(password, user.password_hash)` → mismatch →
   401 `USER_INVALID_CREDENTIALS`.
5. Generate refresh token, insert with new `family_id`.
6. Issue access token.
7. Return 200.

**Response (200 OK):** same shape as signup.

### 3.3 `POST /auth/refresh`

**Request:**

```json
{
  "refresh_token": "dGhpcyBpcy..."
}
```

**Handler flow — implements `pkg/auth.RefreshTokenStore.Rotate`:**

1. Look up presented token: `SELECT * FROM refresh_tokens WHERE token = $1`.
2. **Not found** → 401 `AUTH_INVALID_TOKEN` (expired and purged, or
   never existed).
3. **Found, `used = true`** → reuse detected (token theft):
   - `DELETE FROM refresh_tokens WHERE family_id = $1` (nuke entire family).
   - Return 401 `AUTH_INVALID_TOKEN`.
4. **Found, `used = false`, `expires_at < now()`** → expired →
   401 `AUTH_INVALID_TOKEN`.
5. **Found, `used = false`, not expired** → valid rotation:
   a. `UPDATE refresh_tokens SET used = true WHERE id = $1`.
   b. Generate new token, `INSERT INTO refresh_tokens` with same `family_id`.
   c. Look up user by `user_id` (need email for JWT claims).
   d. Issue new access token.
   e. Return 200.

**Response (200 OK):**

```json
{
  "access_token": "eyJ...",
  "refresh_token": "bmV3IHRva2Vu..."
}
```

### 3.4 `POST /auth/logout`

**Request:**

```json
{
  "refresh_token": "dGhpcyBpcy..."
}
```

**Handler flow:**

1. Validate input → 422 `VALIDATION_FAILED`.
2. Delete the refresh token's family.
3. Return 204 No Content.

This endpoint explicitly requires no authorization header and is idempotent to avoid disclosing the existence of a session.

**Response (204 No Content)**

### 3.5 `GET /users/me` — Auth-protected

**Response (200 OK):**

```json
{
  "id": "uuid",
  "email": "user@example.com",
  "username": "spacecadet",
  "created_at": "2026-09-01T12:00:00Z",
  "updated_at": "2026-09-01T12:00:00Z"
}
```

Uses `sharedhttp.RequireAuth` middleware. Reads `userID` from context via
`sharedhttp.UserIDFromContext`.

### 3.6 `PATCH /users/me` — Auth-protected

**Request:**

```json
{
  "username": "new_name"
}
```

Phase 1: **username only**. Email change and password change require
verification/confirmation flows not in scope.

**Validation:** same username rules as signup.

**Handler flow:**

1. Validate input → 422 `VALIDATION_FAILED`.
2. `UPDATE users SET username = $1, updated_at = now() WHERE id = $2`.
   - Username conflict → 409 `USER_USERNAME_TAKEN`.
3. Return 200 with updated user.

**Response (200 OK):** same shape as `GET /users/me`.

### 3.7 `DELETE /users/me` — Auth-protected

**Request:**

```json
{
  "password": "current_password"
}
```

Password confirmation required to prevent stolen-token account deletion.

**Handler flow:**

1. Look up user by ID from context.
2. `auth.ComparePasswordAndHash` → mismatch → 401 `USER_INVALID_CREDENTIALS`.
   The password is confirmed before any transaction begins.
3. In a single transaction: `DELETE FROM users WHERE id = $1` (cascades to
   `refresh_tokens`) and `INSERT INTO outbox` staging the `user.deleted`
   event with the originating request ID (see §5.2), then commit.
4. Return 204 No Content.

### 3.8 `GET /.well-known/jwks.json`

**Response (200 OK):**

```json
{
  "keys": [
    {
      "kid": "2026-09-02",
      "kty": "OKP",
      "crv": "Ed25519",
      "x": "<base64url-encoded public key>",
      "use": "sig",
      "alg": "EdDSA"
    }
  ]
}
```

Reads from the in-memory keypair loaded at startup. No auth required.
Consumer services (`pkg/auth.SimpleJWKSCache`) fetch this endpoint to
verify JWTs.

---

## 4. Auth wiring in `main.go`

1. Load or generate keypair from `signing_keys` table (§2.3).
2. Create `auth.SimpleJWKSCache` pointed at `http://localhost:8081/.well-known/jwks.json`
   (self, for the auth middleware — or inject the key directly since User
   Service owns it).
3. Wire `sharedhttp.RequireAuth(cache)` on protected routes.
4. Pass `privKey` and `kid` to signup/login/refresh handlers for token
   issuance.

---

## 5. Events

### 5.1 `user.created`

Staged on signup inside the same transaction as the `users` insert (§3.1);
published to the broker asynchronously by the outbox drainer after the
request completes (§2.4).

```go
// pkg/events/user_created.go (already exists)
type UserCreated struct {
    Version  int    `json:"version"`   // 1
    UserID   string `json:"user_id"`
    Email    string `json:"email"`
    Username string `json:"username"`
}
```

Routing key: `user.created`. Staged in the `outbox` table inside the signup
transaction; the shared outbox drainer publishes it to `galaxify.events`.

### 5.2 `user.deleted`

Staged on account deletion inside the same transaction as the `users`
delete (§3.7); published to the broker asynchronously by the outbox drainer
(§2.4).

```go
// pkg/events/user_deleted.go (new)
type UserDeleted struct {
    Version int    `json:"version"`  // 1
    UserID  string `json:"user_id"`
}
```

Routing key: `user.deleted`. Consumers (daily, ship, expedition) should
cascade-delete their per-user data on receipt.

---

## 6. Error codes

| Code                       | HTTP Status | When                                      |
|----------------------------|-------------|-------------------------------------------|
| `VALIDATION_FAILED`        | 422         | Invalid input (see `details.field_errors`) |
| `USER_EMAIL_TAKEN`         | 409         | Email already registered                  |
| `USER_USERNAME_TAKEN`      | 409         | Username already taken (case-insensitive) |
| `USER_INVALID_CREDENTIALS` | 401         | Wrong email/password on login or delete   |
| `USER_RATE_LIMITED`        | 429         | Per-IP rate limit exceeded (`Retry-After`) |
| `USER_VERIFICATION_RATE_LIMITED` | 429   | Per-user verification resend limit (`Retry-After`) |
| `USER_VERIFICATION_TOKEN_INVALID` | 400  | Verification token invalid, revoked, or email-mismatched |
| `USER_VERIFICATION_TOKEN_REUSED` | 409   | Verification token already consumed       |
| `USER_VERIFICATION_TOKEN_EXPIRED` | 410  | Verification token expired                |
| `USER_EMAIL_CHANGE_RATE_LIMITED` | 429   | Per-user email-change request/resend limit (`Retry-After`) |
| `USER_EMAIL_CHANGE_NOT_PENDING` | 409    | No active non-expired pending email-change request to resend |
| `USER_EMAIL_CHANGE_TOKEN_INVALID` | 400  | Email-change token invalid or revoked     |
| `USER_EMAIL_CHANGE_TOKEN_REUSED` | 409   | Email-change token already consumed       |
| `USER_EMAIL_CHANGE_TOKEN_EXPIRED` | 410  | Email-change token expired                |
| `USER_EMAIL_DELIVERY_UNAVAILABLE` | 503  | Verification or email-change delivery provider unavailable |
| `AUTH_INVALID_TOKEN`       | 401         | Refresh token invalid, expired, or reused |
| `AUTH_SERVICE_UNAVAILABLE` | 503         | Refresh-token database/infrastructure failure; retry with the same token |
| `AUTH_MISSING_HEADER`      | 401         | No Authorization header (middleware)      |
| `AUTH_MISSING_KID`         | 401         | No kid in JWT header (middleware)         |
| `AUTH_UNKNOWN_KID`         | 401         | kid not found in JWKS (middleware)        |
| `AUTH_KEY_FETCH_FAILED`    | 500         | JWKS fetch failed (middleware)            |
| `INTERNAL_ERROR`           | 500         | Unexpected server error                   |

---

## 7. Implementation tickets

All tickets are children of [map #8](https://github.com/thalesraymond/galaxify-monorepo/issues/8).
Each is independently shippable.

| Order | Ticket                                                      | Depends on | Slice                                                                                             |
|-------|-------------------------------------------------------------|------------|---------------------------------------------------------------------------------------------------|
| 1     | User schema + sqlc queries                                  | —          | Migrations 003–005, sqlc queries for users/refresh_tokens/signing_keys, generated Go code.         |
| 2     | Signup handler + keypair bootstrap + JWKS endpoint          | 1          | `POST /users`, `GET /.well-known/jwks.json`, keypair load/generate, stage `user.created` in the outbox. |
| 3     | Login handler                                               | 2          | `POST /auth/login`.                                                                               |
| 4     | Refresh handler                                             | 3          | `POST /auth/refresh`, family-based rotation.                                                      |
| 5     | Me handlers (GET / PATCH / DELETE)                          | 2          | Auth-protected routes, `user.deleted` event, `UserDeleted` type in `pkg/events`.                  |
| 6     | Integration tests                                           | 5          | Full signup→login→refresh→me→update→delete flow against docker-compose.                           |

---

## 8. Out of scope (Phase 1)

- Email verification, password reset flows.
- OAuth / social login.
- Roles, permissions, RBAC.
- Multi-factor auth.
- Audit log.
- Email and password change via `PATCH /users/me`.
- Key rotation (multiple active kids).

---

## 9. Approved post-Phase-1 password-change contract (#332)

**Status:** Approved post-Phase-1 contract (#332); implemented. Source: issue #332 and the maintainer's explicit approval of all three authentication/session decisions.

### Request and response

The implementation target is authenticated `POST /users/me/password` with JSON fields `current_password` and `new_password`. Require the current password even when the access token is valid. Validate the new password using the existing signup password rules, without introducing a new password policy. Return `204 No Content` on success with no access token or refresh token. The Player must log in again with the new password.

Malformed or invalid input uses `422 VALIDATION_FAILED` and the existing field-error envelope. A wrong current password uses `401 USER_INVALID_CREDENTIALS` and leaves credentials and sessions unchanged. Existing authentication middleware handles missing or invalid access tokens. Database or hashing failures must not leave a partially changed password or partially revoked sessions; report failures using the existing error envelope without logging passwords or tokens.

### Atomic credential change and account-wide refresh revocation

Persist the new password hash and revoke every refresh-token family belonging to the Player, including the caller's family, in one transaction. Issue no replacement session. A failed or rolled-back operation preserves the previous credentials and refresh sessions.

Serialize password changes with refresh rotation and password-based login/session issuance at an account-wide boundary. A concurrent operation using pre-change credentials must either finish before that boundary, with its refresh token included in the revocation, or be rejected after it. It must not leave a usable refresh token after the password-change commit. Revalidate credentials within that boundary so two concurrent changes cannot both succeed using the same stale password. Preserve token-family reuse detection and ordinary logout behavior.

Access-token minting must respect the same credential-change ordering; delaying a response must not allow pre-change credentials to mint a newly timed JWT after the boundary and extend the approved residual-validity window.

### Access-token residual validity

Retain local EdDSA/JWKS verification under ADR-0003 and the existing 15-minute access-token lifetime. Previously issued access JWTs remain valid until their normal expiry, at most 15 minutes after the credential-change boundary. Revoking refresh tokens does not immediately invalidate access JWTs or cancel already accepted requests. The API and eventual UI must not describe this as immediate sign-out on every device.

A token denylist, per-request account lookup, per-password-change signing-key rotation, and other immediate access-token revocation mechanisms are outside this ticket. This preserves independent service verification at the explicit cost of a bounded residual access window.

> **SSE stream boundary ([ADR-0021](../adr/0021-authenticated-sse-player-notifications.md), #328 — approved contract, not implemented):** Long-lived SSE streams on `apps/notification-service` inherit this same ≤ 15-minute residual access-token validity boundary (`claims.ExpiresAt.Time`) without introducing a token denylist or `user_db` lookup. Locally, `SessionManager` immediately aborts the browser's active `fetch()` stream on logout, session replacement, or terminal refresh failure.

### Implementation acceptance and scope

- Prove success revokes refresh tokens from multiple independent families, including the caller, returns no replacement credentials, rejects the old password on subsequent login, and permits login with the new password.
- Prove wrong current password, invalid new password, and transaction failure leave credentials and refresh sessions unchanged.
- Use deterministic real-database concurrency tests for password change versus refresh, password change versus old-password login, and concurrent password changes. Assert that no pre-change session escapes revocation and no stale password authorizes a second change after the boundary.
- Verify an already issued access JWT retains its existing expiry and is rejected when expired; do not equate refresh revocation with immediate access-token invalidation.
- Update OpenAPI and conformance tests when the endpoint is implemented; keep the Phase-1 username-only `PATCH /users/me` contract unchanged.
- Password recovery, email verification/change, new password-policy rules, and frontend account-security screens are separate work. Frontend flows belong to #353.

---

## 10. Email verification & abuse controls (#331)

- **Schema (`008_email_verification.sql`):**
  - `users` adds `email_verified BOOLEAN NOT NULL DEFAULT false` and `email_verified_at TIMESTAMPTZ` (existing accounts migrate unverified without lockout).
  - `email_verification_tokens` stores `user_id`, normalized `email`, `token_hash` (hex SHA-256 of 256-bit CSPRNG `base64.RawURLEncoding` token; raw tokens are never stored or logged), `expires_at` (24h TTL), `consumed_at`, `revoked_at`, and `created_at`.
- **Unverified-account capabilities:** Unverified accounts retain Phase 1 signup/login/refresh/logout, `/users/me` (`GET`/`PATCH`/`DELETE`), `#332` `POST /users/me/password`, and downstream gameplay endpoints. `email_verified` and `email_verified_at` are exposed on `UserResponse`, and `email_verified` is included in `pkg/auth.Claims` (subject to the 15-minute residual access-JWT window until expiry or `/auth/refresh`).
- **Endpoints:**
  - `POST /users/me/email-verification` (auth-protected): returns `204 No Content` if already verified; otherwise enforces 60s per-user cooldown and 5/hour rolling cap (`429 USER_VERIFICATION_RATE_LIMITED` + `Retry-After`), revokes prior unconsumed tokens, commits the new challenge before calling `mail.Sender`, and deletes the unsent token + returns `503 USER_EMAIL_DELIVERY_UNAVAILABLE` if delivery fails (`202 Accepted` on success).
  - `POST /auth/email-verification/confirm` (public, `{ "token": "..." }`): atomically locks the token row with `FOR UPDATE`, rejects invalid/revoked/email-mismatched (`400`), reused (`409`), or expired (`410`) tokens, sets `consumed_at`, and marks `users.email_verified = true`, returning `200 OK` (`{ "email_verified": true }`).
- **IP rate limiting & delivery boundary:** `POST /users` and `POST /auth/email-verification/confirm` apply bounded per-IP token-bucket rate limiting (`10 req/min`, burst `10`, returning `429 USER_RATE_LIMITED` + `Retry-After`). `internal/mail.Sender` supports `MemorySink`, `LocalSink` (`MAIL_PROVIDER=sink`), `SMTPSender` (`MAIL_PROVIDER=smtp`), and `HTTPSender` (`MAIL_PROVIDER=http`) without logging tokens or `VerifyURL`.

---

## 11. Overlapping signing-key rotation contract (#327)

**Status:** Implemented (#327). Source: issue #327 and [ADR-0020](../adr/0020-overlapping-signing-key-rotation.md).

### Key lifecycle and schema evolution

`jwt_keys` (migrations `005_signing_keys.sql` and `009_jwt_keys_rotation.sql`) tracks explicit lifecycle states (`ACTIVE`, `VERIFY_ONLY`, `RETIRED`, `REVOKED`), a nullable `private_key`, `verify_until`, and `updated_at`:

- A partial unique index (`jwt_keys_single_active_idx`) enforces at most one `ACTIVE` row at a time; cold-start bootstrap uses `ON CONFLICT (status) WHERE status = 'ACTIVE' DO NOTHING` so concurrent replicas converge on a single `ACTIVE` key.
- Whenever a key leaves `ACTIVE` (`VERIFY_ONLY`, `RETIRED`, or `REVOKED`), `private_key` is wiped (`NULL`) in the same transaction so demoted or retired keys can never sign again.
- **Overlap window:** defaults to **30 minutes** (15-minute `AccessTokenLifetime` plus 15-minute margin for replica keyring reload lag and clock skew), configurable with a safe floor strictly greater than `AccessTokenLifetime`.
- **Back-to-back rotations:** multiple non-expired `VERIFY_ONLY` keys may coexist in JWKS alongside the single `ACTIVE` key.
- **Automatic time-bounded retirement:** JWKS and verification queries publish `status = 'ACTIVE' OR (status = 'VERIFY_ONLY' AND verify_until > now())` without relying on a cron. `rotate` and `revoke` also sweep expired `VERIFY_ONLY` rows to `RETIRED` in-place while retaining rows for audit history.
- **Migration:** existing Phase-1 `jwt_keys` rows migrate with the newest row marked `ACTIVE` and older rows marked `RETIRED` (`private_key = NULL`).

### Operator CLI and emergency revocation

Key rotation is operated via transactional CLI subcommands (`user-service keys <rotate|revoke|status>`) running against `user_db` (no admin HTTP endpoint or in-process rotation timer):

- `rotate` (optional `--overlap`, default `30m`, rejected if `<= AccessTokenLifetime`): atomically sweeps expired `VERIFY_ONLY` rows to `RETIRED`, demotes `ACTIVE` → `VERIFY_ONLY` (`verify_until = now + overlap`, `private_key = NULL`), and activates a fresh Ed25519 `ACTIVE` key.
- `revoke` (`--kid <kid>` or `--active`): atomically transitions the target key to `REVOKED` (`private_key = NULL`, excluded from JWKS immediately); if revoking `ACTIVE`, generates and activates a replacement `ACTIVE` key in the same transaction.
- `status`: read-only summary (`kid`, `status`, timestamps). Private keys and tokens never appear in CLI output or logs.
- Emergency revocation does not wipe `refresh_tokens`; Players whose access tokens fail after verifiers refresh recover transparently via their refresh tokens.

### Multi-replica signing, self-verification, and `/.well-known/jwks.json`

- `GET /.well-known/jwks.json` serves all publishable keys (`ACTIVE` + non-expired `VERIFY_ONLY`) from `internal/keys.Keyring` and returns `Cache-Control: no-store`.
- Running `user-service` replicas reload the keyring from `user_db` every **30 seconds** and refresh immediately (with a 10-second cooldown) on unknown-`kid` verification misses for `/users/me`, replacing `StaticJWKSCache` in `user-service` runtime wiring.
- On transient `user_db` errors during reload, `user-service` falls back to its last-known-good in-memory keyring and logs the error.

### Downstream JWKS cache freshness and outage behavior

- `pkg/auth.SimpleJWKSCache` enforces a configurable **5-minute default max cache TTL**, lazily evaluated under `singleflight` on `GetKey`, while preserving the 10-second `minRefreshInterval` cooldown on unknown-`kid` misses.
- If a TTL-triggered `FetchJWKS` fails during an outage, `SimpleJWKSCache` logs a warning, continues serving already-known cached keys (naturally bounded by the 15-minute access-token `exp`), and applies the 10-second cooldown before retrying; unknown `kid`s still return `AUTH_KEY_FETCH_FAILED`.
- JWT `exp` validation remains strict (no added clock-skew leeway in `VerifyAccessTokenWithCache`).

---

## 12. Verified email change contract (#345)

**Status:** Implemented (#345). Source: issue #345 (settled grilling decisions) and parent #320, building on #331 (§10) and #332 (§9).

### Storage, normalization, and atomic uniqueness

- **Schema (`011_email_change.sql`):**
  - Adds functional unique index `users_email_lower_idx ON users (LOWER(TRIM(email)))` enforcing normalized uniqueness at the database boundary alongside `users_email_key`.
  - Adds `email_change_requests (id, user_id FK users(id) ON DELETE CASCADE, new_email, token_hash UNIQUE, expires_at, consumed_at, revoked_at, created_at)` with user-created and active-request partial indexes.
- `users.email` and `users.email_verified` remain completely unchanged until confirmation succeeds.
- `new_email` is normalized via `strings.ToLower(strings.TrimSpace(...))` before uniqueness checks, challenge storage, and confirmation update.
- Uniqueness is checked at request time (`409 USER_EMAIL_TAKEN`) and re-enforced atomically at confirmation via the `users` unique constraints (`23505` → `409 USER_EMAIL_TAKEN`, rolling back without consuming the token). Two Players may hold concurrent pending requests for the same target address; the first to confirm wins (`200 OK`) and the second receives `409 USER_EMAIL_TAKEN` without consuming its token.
- `UserResponse` (`GET /users/me`, `PATCH /users/me`, `POST /users`, `POST /auth/login`) exposes nullable `pending_email`, populated from the active non-expired `email_change_requests` row when present.

### Reauthentication, replacement, resend, cancellation, and abuse controls

- **`POST /users/me/email-change`** (auth-protected, `{ "new_email": "...", "current_password": "..." }`):
  - Requires `current_password` reauthentication (`401 USER_INVALID_CREDENTIALS` on mismatch), rejects malformed/empty input or `new_email == normalized(user.Email)` with `422 VALIDATION_FAILED`, and checks normalized uniqueness (`409 USER_EMAIL_TAKEN`).
  - Unverified accounts (`email_verified = false`) are allowed to initiate and confirm email changes.
  - Atomically revokes any prior active pending requests for `user_id`, persists a fresh 256-bit CSPRNG SHA-256-hashed 24-hour challenge, commits, and dispatches `/confirm-email-change?token=...` via `mail.Sender.SendVerification`. On delivery failure, deletes the unsent row (preserving rate-limit quota) and returns `503 USER_EMAIL_DELIVERY_UNAVAILABLE`. On success, returns `202 Accepted` (`{ "status": "sent", "pending_email": "..." }`).
- **`POST /users/me/email-change/resend`** (auth-protected, empty body, no password re-entry):
  - Requires an active non-expired pending request (`409 USER_EMAIL_CHANGE_NOT_PENDING` if none exists; `409 USER_EMAIL_TAKEN` if another account has since claimed the address).
  - Persists a new 24-hour challenge for the active `new_email` and sends the email before revoking older active tokens (`id < newID`). If delivery fails, deletes only the unsent row and returns `503 USER_EMAIL_DELIVERY_UNAVAILABLE`, keeping the prior active challenge intact. Returns `202 Accepted` (`{ "status": "sent", "pending_email": "..." }`).
- **`DELETE /users/me/email-change`** (auth-protected): idempotently revokes any active pending email-change requests for the caller and returns `204 No Content`.
- **Abuse controls & logging:** Per-user 60-second cooldown and 5/hour rolling cap (`429 USER_EMAIL_CHANGE_RATE_LIMITED` + `Retry-After`) span `POST /users/me/email-change` and `POST /users/me/email-change/resend`. Public `POST /auth/email-change/confirm` applies bounded per-IP token-bucket throttling (`10 req/min`, burst `10` → `429 USER_RATE_LIMITED` + `Retry-After`). Raw tokens, hashes, confirmation URLs, and email addresses are never written to `slog` logs or error envelopes.

### Confirmation, previous-address notification, session revocation, and stale JWT claims

- **`POST /auth/email-change/confirm`** (public, `{ "token": "..." }`):
  - Acquires locks in canonical order (`users` → `email_change_requests` → `email_verification_tokens` → `refresh_tokens`) to prevent deadlocks with `session.Manager` (`Login`, `Rotate`, `Logout`, `ChangePassword`).
  - Rejects missing/revoked tokens with `400 USER_EMAIL_CHANGE_TOKEN_INVALID`, consumed tokens with `409 USER_EMAIL_CHANGE_TOKEN_REUSED`, and expired tokens with `410 USER_EMAIL_CHANGE_TOKEN_EXPIRED`.
  - Atomically updates `users.email = new_email`, `users.email_verified = true`, `users.email_verified_at = now()`, `users.updated_at = now()`, consumes the token, revokes any other active `email_change_requests` and stale `email_verification_tokens` for `user_id`, and deletes all `refresh_tokens` for `user_id`.
  - Returns `200 OK` (`{ "email": "...", "email_verified": true }`) with no replacement tokens.
- **Previous-address security notice:** After commit, dispatches a best-effort security notice to `oldEmail` via `mail.Sender.SendEmailChangedNotice` (including for previously unverified accounts). Delivery failure logs a warning without PII or secrets and never rolls back the confirmed change.
- **Stale access-JWT `email` claim:** Retains ADR-0003 / #332 local EdDSA/JWKS verification without token denylists or per-request `user_db` lookups. Previously issued access JWTs remain valid up to their normal 15-minute `exp` carrying the pre-change `email` claim; downstream services authorize by `sub` (`user_id`), and `GET /users/me` returns the authoritative email.
