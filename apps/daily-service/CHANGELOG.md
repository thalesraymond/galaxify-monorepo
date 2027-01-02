# Changelog

## [1.2.0](https://github.com/thalesraymond/galaxify-monorepo/compare/daily-service-v1.1.0...daily-service-v1.2.0) (2027-01-02)


### Features

* **dailies:** expose consistency summaries and accessible history visualizations ([#350](https://github.com/thalesraymond/galaxify-monorepo/issues/350)) ([#413](https://github.com/thalesraymond/galaxify-monorepo/issues/413)) ([4998efb](https://github.com/thalesraymond/galaxify-monorepo/commit/4998efb2bb71f17635e7aeb9158b69e7be88507b))
* **dailies:** track and display per-Daily streaks without altering economy ([#351](https://github.com/thalesraymond/galaxify-monorepo/issues/351)) ([#412](https://github.com/thalesraymond/galaxify-monorepo/issues/412)) ([3b8885e](https://github.com/thalesraymond/galaxify-monorepo/commit/3b8885e3c38eca23f333be7ac5af9f71639637bd))
* **daily:** suspend missed-Daily penalties during Safe Orbit ([#341](https://github.com/thalesraymond/galaxify-monorepo/issues/341)) ([#399](https://github.com/thalesraymond/galaxify-monorepo/issues/399)) ([24d0fe0](https://github.com/thalesraymond/galaxify-monorepo/commit/24d0fe03fc727b9d8cfbbfbdeb6f3fd35c5b29e0))
* **events:** add JSON Schema validation and adversarial delivery tests ([#337](https://github.com/thalesraymond/galaxify-monorepo/issues/337)) ([#409](https://github.com/thalesraymond/galaxify-monorepo/issues/409)) ([3b108e1](https://github.com/thalesraymond/galaxify-monorepo/commit/3b108e168d15187f5bca87266de4d7338f886082))
* **telemetry,events:** expose event-delivery health metrics and trace walkthrough ([#338](https://github.com/thalesraymond/galaxify-monorepo/issues/338)) ([#411](https://github.com/thalesraymond/galaxify-monorepo/issues/411)) ([8bc3f35](https://github.com/thalesraymond/galaxify-monorepo/commit/8bc3f35306f80a6cfad05f9ad4202dfb91ba1df1))

## [1.1.0](https://github.com/thalesraymond/galaxify-monorepo/compare/daily-service-v1.0.1...daily-service-v1.1.0) (2026-12-18)


### Features

* **events:** add bounded delayed retries for transient consumer failures ([#325](https://github.com/thalesraymond/galaxify-monorepo/issues/325)) ([#384](https://github.com/thalesraymond/galaxify-monorepo/issues/384)) ([28ace85](https://github.com/thalesraymond/galaxify-monorepo/commit/28ace857c34bfaa4798514b2f8b6fd3a6db78538))
* **telemetry:** propagate W3C trace context through HTTP, outbox, and RabbitMQ ([#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)) ([#385](https://github.com/thalesraymond/galaxify-monorepo/issues/385)) ([22ca18c](https://github.com/thalesraymond/galaxify-monorepo/commit/22ca18c464dbb90e56233cca0137eeff4fbdd631))
* **user-service:** implement email verification with abuse controls ([#331](https://github.com/thalesraymond/galaxify-monorepo/issues/331)) ([#392](https://github.com/thalesraymond/galaxify-monorepo/issues/392)) ([27a2333](https://github.com/thalesraymond/galaxify-monorepo/commit/27a2333fe04359dc00b14012bfd1e17458dc9718))

## [1.0.1](https://github.com/thalesraymond/galaxify-monorepo/compare/daily-service-v1.0.0...daily-service-v1.0.1) (2026-11-01)


### Bug Fixes

* **dailies:** derive recurring deadline on the backend ([#207](https://github.com/thalesraymond/galaxify-monorepo/issues/207)) ([19741be](https://github.com/thalesraymond/galaxify-monorepo/commit/19741befb1ca745823aaec9b82eef6015eb7d484))

## 1.0.0 (2026-09-18)


### Features

* **auth:** implement JWT access token issuance and verification with tests ([#44](https://github.com/thalesraymond/galaxify-monorepo/issues/44)) ([8787704](https://github.com/thalesraymond/galaxify-monorepo/commit/8787704f1b395c659daeda7e71c4c4e6f5b9e7a5))
* **auth:** refactor JWKS cache interface and update key retrieval logic ([#104](https://github.com/thalesraymond/galaxify-monorepo/issues/104)) ([aba3f9e](https://github.com/thalesraymond/galaxify-monorepo/commit/aba3f9ee1b00d208cd127b6791946d3890bcd225))
* **broker:** Implement event publishing and processing with RabbitMQ ([#21](https://github.com/thalesraymond/galaxify-monorepo/issues/21)) ([f674e79](https://github.com/thalesraymond/galaxify-monorepo/commit/f674e798baf351be5b2539c71ccbab6cec5480a3))
* **daily-service:** daily crud operations ([#101](https://github.com/thalesraymond/galaxify-monorepo/issues/101)) ([9a7ab2b](https://github.com/thalesraymond/galaxify-monorepo/commit/9a7ab2b095cf6e3659d7cf27c1346450ef8bb2cd))
* **daily-service:** Implement Daily Service schema ([#93](https://github.com/thalesraymond/galaxify-monorepo/issues/93)) ([f0db628](https://github.com/thalesraymond/galaxify-monorepo/commit/f0db628166737b47366e3d1443fe78ae45ef2b95))
* **daily-service:** implement POST /dailies/{id}/complete endpoint ([#102](https://github.com/thalesraymond/galaxify-monorepo/issues/102)) ([7379f00](https://github.com/thalesraymond/galaxify-monorepo/commit/7379f00e5e8719e164e73ad0251a6dec77d19c59))
* **events:** implement generic Idempotent Consumer Pipeline and migrate daily-service consumers ([#105](https://github.com/thalesraymond/galaxify-monorepo/issues/105)) ([#106](https://github.com/thalesraymond/galaxify-monorepo/issues/106)) ([ba0e379](https://github.com/thalesraymond/galaxify-monorepo/commit/ba0e37956bb05e6f6e1760d8c0b58698844e66ba))
* **expedition:** implement launch endpoint ([#70](https://github.com/thalesraymond/galaxify-monorepo/issues/70)) ([#124](https://github.com/thalesraymond/galaxify-monorepo/issues/124)) ([7964f5b](https://github.com/thalesraymond/galaxify-monorepo/commit/7964f5b7fa7da6e0d52b3fa30d773ae8d3f548f6))
* **middleware:** Refactor health check handling and add request ID middleware ([#22](https://github.com/thalesraymond/galaxify-monorepo/issues/22)) ([db2087c](https://github.com/thalesraymond/galaxify-monorepo/commit/db2087ca0d8219503d3c838307c34304af77beed))
* **missed-daily:** Implement missed dailies cron worker and outbox setup ([#103](https://github.com/thalesraymond/galaxify-monorepo/issues/103)) ([0a859ff](https://github.com/thalesraymond/galaxify-monorepo/commit/0a859ff7d4c9e2fb10a5b468f22971974bd5854d))
* **openapi:** add service contracts and kin-openapi conformance tests ([#164](https://github.com/thalesraymond/galaxify-monorepo/issues/164)) ([b53f314](https://github.com/thalesraymond/galaxify-monorepo/commit/b53f3141f796edfc75a2c6e2ce9555e9f70dd676))
* **outbox:** Implement transactional outbox for event staging ([#125](https://github.com/thalesraymond/galaxify-monorepo/issues/125)) ([e39bb32](https://github.com/thalesraymond/galaxify-monorepo/commit/e39bb320a3a9102ae49850a63741986add093a21))
* **phase-1:** frontier — deterministic mocks, Daily history cursors, Daily + Expedition contracts ([#143](https://github.com/thalesraymond/galaxify-monorepo/issues/143) [#150](https://github.com/thalesraymond/galaxify-monorepo/issues/150) [#151](https://github.com/thalesraymond/galaxify-monorepo/issues/151) [#152](https://github.com/thalesraymond/galaxify-monorepo/issues/152)) ([#168](https://github.com/thalesraymond/galaxify-monorepo/issues/168)) ([5bef262](https://github.com/thalesraymond/galaxify-monorepo/commit/5bef2621681b3c79c0359e0868cc80fc60364fb9))
* **phase-1:** land frontend foundations and Daily/User capabilities ([#146](https://github.com/thalesraymond/galaxify-monorepo/issues/146) [#144](https://github.com/thalesraymond/galaxify-monorepo/issues/144) [#149](https://github.com/thalesraymond/galaxify-monorepo/issues/149) [#147](https://github.com/thalesraymond/galaxify-monorepo/issues/147) [#148](https://github.com/thalesraymond/galaxify-monorepo/issues/148)) ([#167](https://github.com/thalesraymond/galaxify-monorepo/issues/167)) ([2047b68](https://github.com/thalesraymond/galaxify-monorepo/commit/2047b68c7adb3e470e889274baf231c0241df628))
* serve HTTP health endpoint in each Go service (ADR-0002) ([#6](https://github.com/thalesraymond/galaxify-monorepo/issues/6)) ([32ebd2f](https://github.com/thalesraymond/galaxify-monorepo/commit/32ebd2f1dfa6097240cbeb5c8c4a8b38e41f50f0))
* **user-deleted:** implement user.deleted event handling and cache deletion ([#100](https://github.com/thalesraymond/galaxify-monorepo/issues/100)) ([0bd42d3](https://github.com/thalesraymond/galaxify-monorepo/commit/0bd42d3046a61274cf5ed9c9fb3327ff8561ef00))
* **user-service:** Implement user signup functionality with JWT key management ([#88](https://github.com/thalesraymond/galaxify-monorepo/issues/88)) ([715286d](https://github.com/thalesraymond/galaxify-monorepo/commit/715286d25945201f138f745b77280e8316717547))


### Bug Fixes

* **daily-service:** implement recurring daily lifecycle, archival, and cron rollover ([#110](https://github.com/thalesraymond/galaxify-monorepo/issues/110)) ([5fd0df9](https://github.com/thalesraymond/galaxify-monorepo/commit/5fd0df94d76bf1d0fd50ffbb0d0a7733b4c5558d))
