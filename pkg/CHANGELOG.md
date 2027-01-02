# Changelog

## [1.2.0](https://github.com/thalesraymond/galaxify-monorepo/compare/pkg-v1.1.0...pkg-v1.2.0) (2027-01-02)


### Features

* **events:** add JSON Schema validation and adversarial delivery tests ([#337](https://github.com/thalesraymond/galaxify-monorepo/issues/337)) ([#409](https://github.com/thalesraymond/galaxify-monorepo/issues/409)) ([3b108e1](https://github.com/thalesraymond/galaxify-monorepo/commit/3b108e168d15187f5bca87266de4d7338f886082))
* **events:** add safe dead-letter inspection and targeted replay CLI ([#336](https://github.com/thalesraymond/galaxify-monorepo/issues/336)) ([#408](https://github.com/thalesraymond/galaxify-monorepo/issues/408)) ([51251db](https://github.com/thalesraymond/galaxify-monorepo/commit/51251db1f3e720fdb7588d42655fd20b997d7216))
* **ship:** serialize spending and add idempotent expedition funding ([#335](https://github.com/thalesraymond/galaxify-monorepo/issues/335)) ([#398](https://github.com/thalesraymond/galaxify-monorepo/issues/398)) ([455b941](https://github.com/thalesraymond/galaxify-monorepo/commit/455b941c47c9a27679990480afc68fddbf3e5a01))
* **telemetry,events:** expose event-delivery health metrics and trace walkthrough ([#338](https://github.com/thalesraymond/galaxify-monorepo/issues/338)) ([#411](https://github.com/thalesraymond/galaxify-monorepo/issues/411)) ([8bc3f35](https://github.com/thalesraymond/galaxify-monorepo/commit/8bc3f35306f80a6cfad05f9ad4202dfb91ba1df1))

## [1.1.0](https://github.com/thalesraymond/galaxify-monorepo/compare/pkg-v1.0.0...pkg-v1.1.0) (2026-12-18)


### Features

* **auth:** implement overlapping signing-key rotation ([#327](https://github.com/thalesraymond/galaxify-monorepo/issues/327)) ([#388](https://github.com/thalesraymond/galaxify-monorepo/issues/388)) ([5cdc5b7](https://github.com/thalesraymond/galaxify-monorepo/commit/5cdc5b7f540e54c1bf2eae9d6fbde73c92c3828f))
* **events:** add bounded delayed retries for transient consumer failures ([#325](https://github.com/thalesraymond/galaxify-monorepo/issues/325)) ([#384](https://github.com/thalesraymond/galaxify-monorepo/issues/384)) ([28ace85](https://github.com/thalesraymond/galaxify-monorepo/commit/28ace857c34bfaa4798514b2f8b6fd3a6db78538))
* **outbox:** implement scheduled per-database outbox relay ([#334](https://github.com/thalesraymond/galaxify-monorepo/issues/334)) ([#395](https://github.com/thalesraymond/galaxify-monorepo/issues/395)) ([db67575](https://github.com/thalesraymond/galaxify-monorepo/commit/db675759120608492932eb37ad18cb67c25cddba))
* **ship,expedition:** reject stale ship snapshots using aggregate revisions ([#324](https://github.com/thalesraymond/galaxify-monorepo/issues/324)) ([#387](https://github.com/thalesraymond/galaxify-monorepo/issues/387)) ([14e7466](https://github.com/thalesraymond/galaxify-monorepo/commit/14e74664a09ef7046431659697f038d6f1799ec7))
* **telemetry:** propagate W3C trace context through HTTP, outbox, and RabbitMQ ([#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)) ([#385](https://github.com/thalesraymond/galaxify-monorepo/issues/385)) ([22ca18c](https://github.com/thalesraymond/galaxify-monorepo/commit/22ca18c464dbb90e56233cca0137eeff4fbdd631))
* **user-service:** implement email verification with abuse controls ([#331](https://github.com/thalesraymond/galaxify-monorepo/issues/331)) ([#392](https://github.com/thalesraymond/galaxify-monorepo/issues/392)) ([27a2333](https://github.com/thalesraymond/galaxify-monorepo/commit/27a2333fe04359dc00b14012bfd1e17458dc9718))
* **user-service:** implement secure password change and session revocation ([#332](https://github.com/thalesraymond/galaxify-monorepo/issues/332)) ([#393](https://github.com/thalesraymond/galaxify-monorepo/issues/393)) ([382b90f](https://github.com/thalesraymond/galaxify-monorepo/commit/382b90f844858eb59e64b41b67dbd43269f533ac))

## 1.0.0 (2026-09-18)


### Features

* **auth:** add JWK generation and JWKS fetching functionality with tests ([#45](https://github.com/thalesraymond/galaxify-monorepo/issues/45)) ([9f1af06](https://github.com/thalesraymond/galaxify-monorepo/commit/9f1af0600a7b0fe28a555fb8f189d7469cf881eb))
* **auth:** add refresh token rotation functionality with tests ([#37](https://github.com/thalesraymond/galaxify-monorepo/issues/37)) ([1b2dfdd](https://github.com/thalesraymond/galaxify-monorepo/commit/1b2dfdd06a432dab46dc2c4004b3b34b7d6e532e))
* **auth:** implement Ed25519 keypair generation and loading functions ([#35](https://github.com/thalesraymond/galaxify-monorepo/issues/35)) ([caf7901](https://github.com/thalesraymond/galaxify-monorepo/commit/caf79014d7d1e5beb4a64580d989b34f26c1192e))
* **auth:** implement JWT access token issuance and verification with tests ([#44](https://github.com/thalesraymond/galaxify-monorepo/issues/44)) ([8787704](https://github.com/thalesraymond/galaxify-monorepo/commit/8787704f1b395c659daeda7e71c4c4e6f5b9e7a5))
* **auth:** Implement JWT authentication middleware with JWKS caching ([#46](https://github.com/thalesraymond/galaxify-monorepo/issues/46)) ([d200550](https://github.com/thalesraymond/galaxify-monorepo/commit/d20055078f0bf36cdbb3e030cf611cb9b997550b))
* **auth:** implement password hashing and comparison functions with tests ([#36](https://github.com/thalesraymond/galaxify-monorepo/issues/36)) ([c7c4be1](https://github.com/thalesraymond/galaxify-monorepo/commit/c7c4be1504f86ab4fc71ce0783d66907e957f67f))
* **auth:** refactor JWKS cache interface and update key retrieval logic ([#104](https://github.com/thalesraymond/galaxify-monorepo/issues/104)) ([aba3f9e](https://github.com/thalesraymond/galaxify-monorepo/commit/aba3f9ee1b00d208cd127b6791946d3890bcd225))
* **broker:** Implement event publishing and processing with RabbitMQ ([#21](https://github.com/thalesraymond/galaxify-monorepo/issues/21)) ([f674e79](https://github.com/thalesraymond/galaxify-monorepo/commit/f674e798baf351be5b2539c71ccbab6cec5480a3))
* **daily-service:** daily crud operations ([#101](https://github.com/thalesraymond/galaxify-monorepo/issues/101)) ([9a7ab2b](https://github.com/thalesraymond/galaxify-monorepo/commit/9a7ab2b095cf6e3659d7cf27c1346450ef8bb2cd))
* **events:** dead-letter failed events to galaxify.dead_letters via galaxify.dlx ([#98](https://github.com/thalesraymond/galaxify-monorepo/issues/98)) ([62791dd](https://github.com/thalesraymond/galaxify-monorepo/commit/62791dd0cade2af654e95fd1734e5088dea1908a)), closes [#96](https://github.com/thalesraymond/galaxify-monorepo/issues/96)
* **events:** declare galaxify.ae alternate exchange to capture unroutable events ([#97](https://github.com/thalesraymond/galaxify-monorepo/issues/97)) ([8043c12](https://github.com/thalesraymond/galaxify-monorepo/commit/8043c12c35ab37488d7f949b403d612031df747f)), closes [#95](https://github.com/thalesraymond/galaxify-monorepo/issues/95)
* **events:** implement generic Idempotent Consumer Pipeline and migrate daily-service consumers ([#105](https://github.com/thalesraymond/galaxify-monorepo/issues/105)) ([#106](https://github.com/thalesraymond/galaxify-monorepo/issues/106)) ([ba0e379](https://github.com/thalesraymond/galaxify-monorepo/commit/ba0e37956bb05e6f6e1760d8c0b58698844e66ba))
* **expedition:** implement expedition resolution worker ([#75](https://github.com/thalesraymond/galaxify-monorepo/issues/75)) ([#126](https://github.com/thalesraymond/galaxify-monorepo/issues/126)) ([3d8f88a](https://github.com/thalesraymond/galaxify-monorepo/commit/3d8f88ad636d1dd8baa76ba7dfb02510a213059f))
* **expedition:** implement launch endpoint ([#70](https://github.com/thalesraymond/galaxify-monorepo/issues/70)) ([#124](https://github.com/thalesraymond/galaxify-monorepo/issues/124)) ([7964f5b](https://github.com/thalesraymond/galaxify-monorepo/commit/7964f5b7fa7da6e0d52b3fa30d773ae8d3f548f6))
* **httperr:** implement error handling and response envelope for HTTP services ([#23](https://github.com/thalesraymond/galaxify-monorepo/issues/23)) ([8c677da](https://github.com/thalesraymond/galaxify-monorepo/commit/8c677da8f04a550048d3866a5a28cc4f574b4517))
* implement expedition read endpoints ([#122](https://github.com/thalesraymond/galaxify-monorepo/issues/122)) ([c58d821](https://github.com/thalesraymond/galaxify-monorepo/commit/c58d82133d894153f6f64441a9ca54e6280e485e))
* **middleware:** Refactor health check handling and add request ID middleware ([#22](https://github.com/thalesraymond/galaxify-monorepo/issues/22)) ([db2087c](https://github.com/thalesraymond/galaxify-monorepo/commit/db2087ca0d8219503d3c838307c34304af77beed))
* **missed-daily:** Implement missed dailies cron worker and outbox setup ([#103](https://github.com/thalesraymond/galaxify-monorepo/issues/103)) ([0a859ff](https://github.com/thalesraymond/galaxify-monorepo/commit/0a859ff7d4c9e2fb10a5b468f22971974bd5854d))
* **openapi:** add service contracts and kin-openapi conformance tests ([#164](https://github.com/thalesraymond/galaxify-monorepo/issues/164)) ([b53f314](https://github.com/thalesraymond/galaxify-monorepo/commit/b53f3141f796edfc75a2c6e2ce9555e9f70dd676))
* **outbox:** Implement transactional outbox for event staging ([#125](https://github.com/thalesraymond/galaxify-monorepo/issues/125)) ([e39bb32](https://github.com/thalesraymond/galaxify-monorepo/commit/e39bb320a3a9102ae49850a63741986add093a21))
* **phase-1:** land frontend foundations and Daily/User capabilities ([#146](https://github.com/thalesraymond/galaxify-monorepo/issues/146) [#144](https://github.com/thalesraymond/galaxify-monorepo/issues/144) [#149](https://github.com/thalesraymond/galaxify-monorepo/issues/149) [#147](https://github.com/thalesraymond/galaxify-monorepo/issues/147) [#148](https://github.com/thalesraymond/galaxify-monorepo/issues/148)) ([#167](https://github.com/thalesraymond/galaxify-monorepo/issues/167)) ([2047b68](https://github.com/thalesraymond/galaxify-monorepo/commit/2047b68c7adb3e470e889274baf231c0241df628))
* serve HTTP health endpoint in each Go service (ADR-0002) ([#6](https://github.com/thalesraymond/galaxify-monorepo/issues/6)) ([32ebd2f](https://github.com/thalesraymond/galaxify-monorepo/commit/32ebd2f1dfa6097240cbeb5c8c4a8b38e41f50f0))
* **ship-service:** Implement expedition lifecycle event consumers ([#123](https://github.com/thalesraymond/galaxify-monorepo/issues/123)) ([e1cee84](https://github.com/thalesraymond/galaxify-monorepo/commit/e1cee84e0b3fab173cb69260bdd866215abfc888))
* **user-service:** implement GET/PATCH/DELETE /users/me handlers ([#92](https://github.com/thalesraymond/galaxify-monorepo/issues/92)) ([398cc06](https://github.com/thalesraymond/galaxify-monorepo/commit/398cc06cb51cb3214ddcaf0b88dde0e3e7baa59b))


### Performance Improvements

* optimize authorization header prefix check via slicing ([#81](https://github.com/thalesraymond/galaxify-monorepo/issues/81)) ([843f865](https://github.com/thalesraymond/galaxify-monorepo/commit/843f865c3251336a11e6033606c580948d397597))
