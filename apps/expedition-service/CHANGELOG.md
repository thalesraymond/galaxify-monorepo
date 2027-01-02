# Changelog

## [1.2.0](https://github.com/thalesraymond/galaxify-monorepo/compare/expedition-service-v1.1.0...expedition-service-v1.2.0) (2027-01-02)


### Features

* **events:** add JSON Schema validation and adversarial delivery tests ([#337](https://github.com/thalesraymond/galaxify-monorepo/issues/337)) ([#409](https://github.com/thalesraymond/galaxify-monorepo/issues/409)) ([3b108e1](https://github.com/thalesraymond/galaxify-monorepo/commit/3b108e168d15187f5bca87266de4d7338f886082))
* **expedition:** implement Fleet membership and contribution accounting ([#346](https://github.com/thalesraymond/galaxify-monorepo/issues/346)) ([#400](https://github.com/thalesraymond/galaxify-monorepo/issues/400)) ([c62da2d](https://github.com/thalesraymond/galaxify-monorepo/commit/c62da2d627452285774a2b0694a145d8601c40cf))
* **expedition:** start Expeditions only after funding is confirmed ([#348](https://github.com/thalesraymond/galaxify-monorepo/issues/348)) ([#407](https://github.com/thalesraymond/galaxify-monorepo/issues/407)) ([4f1994a](https://github.com/thalesraymond/galaxify-monorepo/commit/4f1994a9f8f23e568130b59b1475742aebeffc54))
* **telemetry,events:** expose event-delivery health metrics and trace walkthrough ([#338](https://github.com/thalesraymond/galaxify-monorepo/issues/338)) ([#411](https://github.com/thalesraymond/galaxify-monorepo/issues/411)) ([8bc3f35](https://github.com/thalesraymond/galaxify-monorepo/commit/8bc3f35306f80a6cfad05f9ad4202dfb91ba1df1))

## [1.1.0](https://github.com/thalesraymond/galaxify-monorepo/compare/expedition-service-v1.0.0...expedition-service-v1.1.0) (2026-12-18)


### Features

* **events:** add bounded delayed retries for transient consumer failures ([#325](https://github.com/thalesraymond/galaxify-monorepo/issues/325)) ([#384](https://github.com/thalesraymond/galaxify-monorepo/issues/384)) ([28ace85](https://github.com/thalesraymond/galaxify-monorepo/commit/28ace857c34bfaa4798514b2f8b6fd3a6db78538))
* **ship,expedition:** reject stale ship snapshots using aggregate revisions ([#324](https://github.com/thalesraymond/galaxify-monorepo/issues/324)) ([#387](https://github.com/thalesraymond/galaxify-monorepo/issues/387)) ([14e7466](https://github.com/thalesraymond/galaxify-monorepo/commit/14e74664a09ef7046431659697f038d6f1799ec7))
* **telemetry:** propagate W3C trace context through HTTP, outbox, and RabbitMQ ([#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)) ([#385](https://github.com/thalesraymond/galaxify-monorepo/issues/385)) ([22ca18c](https://github.com/thalesraymond/galaxify-monorepo/commit/22ca18c464dbb90e56233cca0137eeff4fbdd631))
* **user-service:** implement email verification with abuse controls ([#331](https://github.com/thalesraymond/galaxify-monorepo/issues/331)) ([#392](https://github.com/thalesraymond/galaxify-monorepo/issues/392)) ([27a2333](https://github.com/thalesraymond/galaxify-monorepo/commit/27a2333fe04359dc00b14012bfd1e17458dc9718))

## 1.0.0 (2026-09-18)


### Features

* **auth:** implement JWT access token issuance and verification with tests ([#44](https://github.com/thalesraymond/galaxify-monorepo/issues/44)) ([8787704](https://github.com/thalesraymond/galaxify-monorepo/commit/8787704f1b395c659daeda7e71c4c4e6f5b9e7a5))
* **broker:** Implement event publishing and processing with RabbitMQ ([#21](https://github.com/thalesraymond/galaxify-monorepo/issues/21)) ([f674e79](https://github.com/thalesraymond/galaxify-monorepo/commit/f674e798baf351be5b2539c71ccbab6cec5480a3))
* **expedition:** Add expedition schema and enforce active expedition constraint ([#119](https://github.com/thalesraymond/galaxify-monorepo/issues/119)) ([7ef3d82](https://github.com/thalesraymond/galaxify-monorepo/commit/7ef3d82407850eb09fdc092987d5a43fd7ae553e))
* **expedition:** consume ship status updates ([#69](https://github.com/thalesraymond/galaxify-monorepo/issues/69)) ([#120](https://github.com/thalesraymond/galaxify-monorepo/issues/120)) ([6027540](https://github.com/thalesraymond/galaxify-monorepo/commit/60275406baf9d3af862403bbee36d7fb8192a6b2))
* **expedition:** implement launch endpoint ([#70](https://github.com/thalesraymond/galaxify-monorepo/issues/70)) ([#124](https://github.com/thalesraymond/galaxify-monorepo/issues/124)) ([7964f5b](https://github.com/thalesraymond/galaxify-monorepo/commit/7964f5b7fa7da6e0d52b3fa30d773ae8d3f548f6))
* **expedition:** seed ship cache on user creation ([#121](https://github.com/thalesraymond/galaxify-monorepo/issues/121)) ([e56b793](https://github.com/thalesraymond/galaxify-monorepo/commit/e56b793b3399348bd71a5881007cc17e5800df7c))
* implement expedition read endpoints ([#122](https://github.com/thalesraymond/galaxify-monorepo/issues/122)) ([c58d821](https://github.com/thalesraymond/galaxify-monorepo/commit/c58d82133d894153f6f64441a9ca54e6280e485e))
* **middleware:** Refactor health check handling and add request ID middleware ([#22](https://github.com/thalesraymond/galaxify-monorepo/issues/22)) ([db2087c](https://github.com/thalesraymond/galaxify-monorepo/commit/db2087ca0d8219503d3c838307c34304af77beed))
* **openapi:** add service contracts and kin-openapi conformance tests ([#164](https://github.com/thalesraymond/galaxify-monorepo/issues/164)) ([b53f314](https://github.com/thalesraymond/galaxify-monorepo/commit/b53f3141f796edfc75a2c6e2ce9555e9f70dd676))
* **outbox:** Implement transactional outbox for event staging ([#125](https://github.com/thalesraymond/galaxify-monorepo/issues/125)) ([e39bb32](https://github.com/thalesraymond/galaxify-monorepo/commit/e39bb320a3a9102ae49850a63741986add093a21))
* **phase-1:** frontier — deterministic mocks, Daily history cursors, Daily + Expedition contracts ([#143](https://github.com/thalesraymond/galaxify-monorepo/issues/143) [#150](https://github.com/thalesraymond/galaxify-monorepo/issues/150) [#151](https://github.com/thalesraymond/galaxify-monorepo/issues/151) [#152](https://github.com/thalesraymond/galaxify-monorepo/issues/152)) ([#168](https://github.com/thalesraymond/galaxify-monorepo/issues/168)) ([5bef262](https://github.com/thalesraymond/galaxify-monorepo/commit/5bef2621681b3c79c0359e0868cc80fc60364fb9))
* serve HTTP health endpoint in each Go service (ADR-0002) ([#6](https://github.com/thalesraymond/galaxify-monorepo/issues/6)) ([32ebd2f](https://github.com/thalesraymond/galaxify-monorepo/commit/32ebd2f1dfa6097240cbeb5c8c4a8b38e41f50f0))
* **user-service:** Implement user signup functionality with JWT key management ([#88](https://github.com/thalesraymond/galaxify-monorepo/issues/88)) ([715286d](https://github.com/thalesraymond/galaxify-monorepo/commit/715286d25945201f138f745b77280e8316717547))


### Bug Fixes

* ensure UTC timestamps in ship and expedition services ([#179](https://github.com/thalesraymond/galaxify-monorepo/issues/179)) ([43f1877](https://github.com/thalesraymond/galaxify-monorepo/commit/43f1877eff3014a81f0bc374a6715e64bd0dc6f1))
