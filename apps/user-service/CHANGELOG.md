# Changelog

## [1.2.0](https://github.com/thalesraymond/galaxify-monorepo/compare/user-service-v1.1.0...user-service-v1.2.0) (2027-01-02)


### Features

* **telemetry,events:** expose event-delivery health metrics and trace walkthrough ([#338](https://github.com/thalesraymond/galaxify-monorepo/issues/338)) ([#411](https://github.com/thalesraymond/galaxify-monorepo/issues/411)) ([8bc3f35](https://github.com/thalesraymond/galaxify-monorepo/commit/8bc3f35306f80a6cfad05f9ad4202dfb91ba1df1))
* **user-service:** verify new email ownership before changing account email ([#345](https://github.com/thalesraymond/galaxify-monorepo/issues/345)) ([#410](https://github.com/thalesraymond/galaxify-monorepo/issues/410)) ([e89971c](https://github.com/thalesraymond/galaxify-monorepo/commit/e89971c96909932d44d91e3c7eaaa459160cbefb))

## [1.1.0](https://github.com/thalesraymond/galaxify-monorepo/compare/user-service-v1.0.0...user-service-v1.1.0) (2026-12-18)


### Features

* **auth:** implement overlapping signing-key rotation ([#327](https://github.com/thalesraymond/galaxify-monorepo/issues/327)) ([#388](https://github.com/thalesraymond/galaxify-monorepo/issues/388)) ([5cdc5b7](https://github.com/thalesraymond/galaxify-monorepo/commit/5cdc5b7f540e54c1bf2eae9d6fbde73c92c3828f))
* **telemetry:** propagate W3C trace context through HTTP, outbox, and RabbitMQ ([#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)) ([#385](https://github.com/thalesraymond/galaxify-monorepo/issues/385)) ([22ca18c](https://github.com/thalesraymond/galaxify-monorepo/commit/22ca18c464dbb90e56233cca0137eeff4fbdd631))
* **user-service:** implement email verification with abuse controls ([#331](https://github.com/thalesraymond/galaxify-monorepo/issues/331)) ([#392](https://github.com/thalesraymond/galaxify-monorepo/issues/392)) ([27a2333](https://github.com/thalesraymond/galaxify-monorepo/commit/27a2333fe04359dc00b14012bfd1e17458dc9718))
* **user-service:** implement secure password change and session revocation ([#332](https://github.com/thalesraymond/galaxify-monorepo/issues/332)) ([#393](https://github.com/thalesraymond/galaxify-monorepo/issues/393)) ([382b90f](https://github.com/thalesraymond/galaxify-monorepo/commit/382b90f844858eb59e64b41b67dbd43269f533ac))

## 1.0.0 (2026-09-18)


### Features

* **auth:** implement JWT access token issuance and verification with tests ([#44](https://github.com/thalesraymond/galaxify-monorepo/issues/44)) ([8787704](https://github.com/thalesraymond/galaxify-monorepo/commit/8787704f1b395c659daeda7e71c4c4e6f5b9e7a5))
* **auth:** refactor JWKS cache interface and update key retrieval logic ([#104](https://github.com/thalesraymond/galaxify-monorepo/issues/104)) ([aba3f9e](https://github.com/thalesraymond/galaxify-monorepo/commit/aba3f9ee1b00d208cd127b6791946d3890bcd225))
* **broker:** Implement event publishing and processing with RabbitMQ ([#21](https://github.com/thalesraymond/galaxify-monorepo/issues/21)) ([f674e79](https://github.com/thalesraymond/galaxify-monorepo/commit/f674e798baf351be5b2539c71ccbab6cec5480a3))
* **daily-service:** daily crud operations ([#101](https://github.com/thalesraymond/galaxify-monorepo/issues/101)) ([9a7ab2b](https://github.com/thalesraymond/galaxify-monorepo/commit/9a7ab2b095cf6e3659d7cf27c1346450ef8bb2cd))
* implement user registration and session management ([#89](https://github.com/thalesraymond/galaxify-monorepo/issues/89)) ([4898ae9](https://github.com/thalesraymond/galaxify-monorepo/commit/4898ae929d1fa6ee5fed80a74ff5aa9185fca41c))
* **middleware:** Refactor health check handling and add request ID middleware ([#22](https://github.com/thalesraymond/galaxify-monorepo/issues/22)) ([db2087c](https://github.com/thalesraymond/galaxify-monorepo/commit/db2087ca0d8219503d3c838307c34304af77beed))
* **missed-daily:** Implement missed dailies cron worker and outbox setup ([#103](https://github.com/thalesraymond/galaxify-monorepo/issues/103)) ([0a859ff](https://github.com/thalesraymond/galaxify-monorepo/commit/0a859ff7d4c9e2fb10a5b468f22971974bd5854d))
* **openapi:** add service contracts and kin-openapi conformance tests ([#164](https://github.com/thalesraymond/galaxify-monorepo/issues/164)) ([b53f314](https://github.com/thalesraymond/galaxify-monorepo/commit/b53f3141f796edfc75a2c6e2ce9555e9f70dd676))
* **outbox:** Implement transactional outbox for event staging ([#125](https://github.com/thalesraymond/galaxify-monorepo/issues/125)) ([e39bb32](https://github.com/thalesraymond/galaxify-monorepo/commit/e39bb320a3a9102ae49850a63741986add093a21))
* **phase-1:** complete Daily, Ship, Expedition, and User convergence ([#177](https://github.com/thalesraymond/galaxify-monorepo/issues/177)) ([6e9b664](https://github.com/thalesraymond/galaxify-monorepo/commit/6e9b664929a2661a2f32dc7a20e79c69f9cf41db))
* **phase-1:** land frontend foundations and Daily/User capabilities ([#146](https://github.com/thalesraymond/galaxify-monorepo/issues/146) [#144](https://github.com/thalesraymond/galaxify-monorepo/issues/144) [#149](https://github.com/thalesraymond/galaxify-monorepo/issues/149) [#147](https://github.com/thalesraymond/galaxify-monorepo/issues/147) [#148](https://github.com/thalesraymond/galaxify-monorepo/issues/148)) ([#167](https://github.com/thalesraymond/galaxify-monorepo/issues/167)) ([2047b68](https://github.com/thalesraymond/galaxify-monorepo/commit/2047b68c7adb3e470e889274baf231c0241df628))
* serve HTTP health endpoint in each Go service (ADR-0002) ([#6](https://github.com/thalesraymond/galaxify-monorepo/issues/6)) ([32ebd2f](https://github.com/thalesraymond/galaxify-monorepo/commit/32ebd2f1dfa6097240cbeb5c8c4a8b38e41f50f0))
* **user-service:** Add user table feature ([#86](https://github.com/thalesraymond/galaxify-monorepo/issues/86)) ([2b0588c](https://github.com/thalesraymond/galaxify-monorepo/commit/2b0588c0bde16ac09c2af5d3af12a127c95f235e))
* **user-service:** implement GET/PATCH/DELETE /users/me handlers ([#92](https://github.com/thalesraymond/galaxify-monorepo/issues/92)) ([398cc06](https://github.com/thalesraymond/galaxify-monorepo/commit/398cc06cb51cb3214ddcaf0b88dde0e3e7baa59b))
* **user-service:** implement POST /auth/refresh with family-based rotation ([#51](https://github.com/thalesraymond/galaxify-monorepo/issues/51)) ([#91](https://github.com/thalesraymond/galaxify-monorepo/issues/91)) ([b4e1716](https://github.com/thalesraymond/galaxify-monorepo/commit/b4e17168b34ab2f2f6bf8dc003a2964c5ab5c41e))
* **user-service:** Implement user signup functionality with JWT key management ([#88](https://github.com/thalesraymond/galaxify-monorepo/issues/88)) ([715286d](https://github.com/thalesraymond/galaxify-monorepo/commit/715286d25945201f138f745b77280e8316717547))
