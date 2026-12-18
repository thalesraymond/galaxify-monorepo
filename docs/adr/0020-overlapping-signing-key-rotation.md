# ADR-0020: Overlapping Ed25519 signing-key rotation and bounded JWKS cache freshness

- **Status:** Accepted
- **Date:** 2026-12-17
- **Source:** Issue [#327](https://github.com/thalesraymond/galaxify-monorepo/issues/327)
- **Supersedes in part:** [ADR-0003](0003-asymmetric-jwt-eddsa-with-jwks.md)'s single-keypair storage and no-TTL JWKS cache decisions; EdDSA (Ed25519), JWKS discovery, 15-minute access-token lifetime, refresh-token family rotation, and `user_db`-backed key storage remain in force

## Context

The Phase-1 authentication baseline ([ADR-0003](0003-asymmetric-jwt-eddsa-with-jwks.md)) stored a single Ed25519 keypair in `user_db`'s `jwt_keys` table (`kid`, `private_key`, `public_key`, `created_at`) and froze it in memory at `user-service` startup:

1. `jwt_keys` had no lifecycle state, expiration timestamp, or uniqueness constraint preventing concurrent cold-start replicas from inserting divergent keys.
2. `user-service` froze the startup keypair in `TokenIssuer`, `JWKSHandler`, and `StaticJWKSCache`, so `/users/me` could not verify tokens signed by a key rotated on another replica or retained during an overlap window.
3. Downstream services (`daily-service`, `ship-service`, `expedition-service`) used `pkg/auth.SimpleJWKSCache` with no periodic TTL: unknown `kid`s triggered `ForceRefresh` (with a 10-second cooldown), leaving retired or emergency-revoked `kid`s trusted in memory indefinitely whenever no unknown `kid` arrived.
4. `user-service` has no operator RBAC or admin HTTP authentication surface and targets scale-to-zero Azure Container Apps ([ADR-0016](0016-scheduled-outbox-relay.md)).

## Decision

### 1. Database-backed key lifecycle (`jwt_keys`)

Track explicit lifecycle states on `jwt_keys` (migration `009_jwt_keys_rotation.sql`):

- **`ACTIVE`**: the single key currently used to sign new access JWTs and published in JWKS. A partial unique index (`jwt_keys_single_active_idx` on `(status) WHERE status = 'ACTIVE'`) enforces at most one `ACTIVE` row at a time, guaranteeing concurrent cold-start replicas converge on a single `ACTIVE` key via `ON CONFLICT (status) WHERE status = 'ACTIVE' DO NOTHING`.
- **`VERIFY_ONLY`**: a rotated-out key retained for verification until `verify_until`, published in JWKS while `verify_until > now()`.
- **`RETIRED`**: a key whose overlap window has ended; excluded from JWKS and retained in `jwt_keys` as audit history (rows are never deleted).
- **`REVOKED`**: an emergency-revoked key; excluded from JWKS immediately regardless of `verify_until` and retained as audit history.

Key hygiene and overlap rules:

- **`private_key` erasure on demotion**: `private_key` is nullable in `jwt_keys` and wiped (`NULL`) in the same transaction whenever a key leaves `ACTIVE` (`VERIFY_ONLY`, `RETIRED`, or `REVOKED`), so demoted or retired keys can never sign again.
- **Overlap window**: defaults to **30 minutes** (15-minute `AccessTokenLifetime` plus a 15-minute margin for replica keyring reload lag and host clock skew), configurable with a safe floor strictly greater than `AccessTokenLifetime`.
- **Back-to-back rotations**: rotations within an active overlap window are supported; multiple non-expired `VERIFY_ONLY` keys coexist in JWKS alongside the single `ACTIVE` key.
- **Time-bounded automatic retirement**: JWKS and verification queries select `status = 'ACTIVE' OR (status = 'VERIFY_ONLY' AND verify_until > now())`, so expired keys leave JWKS automatically without depending on a background cron. `rotate` and `revoke` also sweep expired `VERIFY_ONLY` rows to `RETIRED` in-place.
- **Phase-1 migration**: existing `jwt_keys` rows migrate with the newest row marked `ACTIVE` and any older rows marked `RETIRED` with `private_key = NULL`.

### 2. Operator CLI trigger and emergency revocation

Key rotation is operated via transactional CLI subcommands on `user-service` (`user-service keys <rotate|revoke|status>`) running against `user_db` using `user_db` credentials — no admin HTTP rotation endpoint and no in-process background rotation timer:

- **`rotate`**: accepts `--overlap` (default `30m`, rejecting values `<= AccessTokenLifetime`), sweeps expired `VERIFY_ONLY` keys to `RETIRED`, demotes `ACTIVE` to `VERIFY_ONLY` (`verify_until = now + overlap`, `private_key = NULL`), and generates and activates a fresh Ed25519 `ACTIVE` key in one transaction.
- **`revoke`**: accepts `--kid <kid>` or `--active` for immediate emergency revocation, transitioning the target key to `REVOKED` (`private_key = NULL`, excluded from JWKS immediately). If revoking `ACTIVE`, it atomically generates and activates a replacement `ACTIVE` key in the same transaction.
- **`status`**: read-only summary (`kid`, `status`, timestamps). Private keys and tokens are never printed to CLI output or logs.
- **Refresh sessions untouched**: emergency revocation does **not** wipe `refresh_tokens`; Players whose access tokens fail verification after verifiers refresh recover transparently via their refresh tokens.

### 3. Multi-replica coordination and `user-service` keyring

- `GET /.well-known/jwks.json` serves all publishable keys (`ACTIVE` and non-expired `VERIFY_ONLY`) from `internal/keys.Keyring` and sends `Cache-Control: no-store`.
- Running `user-service` replicas reload `Keyring` from `user_db` every **30 seconds** (`StartPeriodicReload`) and refresh immediately (bounded by a 10-second cooldown under `singleflight`) on unknown-`kid` verification misses for `/users/me`, replacing `StaticJWKSCache` in `user-service` runtime wiring.
- On a transient `user_db` outage during reload, `user-service` logs the error and continues using its last-known-good in-memory keyring.

### 4. Downstream JWKS cache freshness (amends ADR-0003)

- `pkg/auth.SimpleJWKSCache` enforces a configurable **5-minute default max cache TTL** (`SetMaxCacheTTL`), lazily checked under `singleflight` on `GetKey`, while preserving the 10-second `minRefreshInterval` cooldown on unknown-`kid` misses.
- When the max cache TTL expires and `FetchJWKS` fails during a transient outage, `SimpleJWKSCache` logs a warning, keeps serving already-known cached keys (naturally bounded by the 15-minute access-token `exp`), and applies the 10-second `minRefreshInterval` cooldown before retrying. Unknown `kid`s still return a fetch error (`AUTH_KEY_FETCH_FAILED`).
- JWT `exp` validation remains strict: no clock-skew leeway is added to `VerifyAccessTokenWithCache`.

## Alternatives Considered

- **Admin HTTP rotation endpoint with a static shared secret:** Adds an authentication and network-exposure surface to `user-service` without operator RBAC; a transactional DB CLI reuses existing database credentials and works identically on demand or under a scheduled Job.
- **In-process background rotation timer inside `user-service`:** Requires distributed leader election across replicas and conflicts with scale-to-zero ACA behavior.
- **Wiping `refresh_tokens` on signing-key revocation:** Forces global re-login for all Players even when only a signing key rotated or was revoked; refresh-token families are a separate incident boundary.
- **Keeping `SimpleJWKSCache` without a periodic TTL:** Leaves retired and emergency-revoked keys trusted indefinitely in downstream services whenever no unknown `kid` triggers a refresh.

## Consequences

- `user-service` and `pkg/auth` implement overlapping signing-key rotation, emergency revocation, live keyring reload, and bounded JWKS cache TTL.
- Cross-service live integration and adversarial verification (concurrent signer replicas, random-`kid` floods, retired/revoked keys, and key-source outages) are tracked in [#339](https://github.com/thalesraymond/galaxify-monorepo/issues/339).
