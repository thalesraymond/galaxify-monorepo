# Changelog

## [1.2.0](https://github.com/thalesraymond/galaxify-monorepo/compare/ship-service-v1.1.0...ship-service-v1.2.0) (2027-01-02)


### Features

* **events:** add JSON Schema validation and adversarial delivery tests ([#337](https://github.com/thalesraymond/galaxify-monorepo/issues/337)) ([#409](https://github.com/thalesraymond/galaxify-monorepo/issues/409)) ([3b108e1](https://github.com/thalesraymond/galaxify-monorepo/commit/3b108e168d15187f5bca87266de4d7338f886082))
* **ship:** serialize spending and add idempotent expedition funding ([#335](https://github.com/thalesraymond/galaxify-monorepo/issues/335)) ([#398](https://github.com/thalesraymond/galaxify-monorepo/issues/398)) ([455b941](https://github.com/thalesraymond/galaxify-monorepo/commit/455b941c47c9a27679990480afc68fddbf3e5a01))
* **telemetry,events:** expose event-delivery health metrics and trace walkthrough ([#338](https://github.com/thalesraymond/galaxify-monorepo/issues/338)) ([#411](https://github.com/thalesraymond/galaxify-monorepo/issues/411)) ([8bc3f35](https://github.com/thalesraymond/galaxify-monorepo/commit/8bc3f35306f80a6cfad05f9ad4202dfb91ba1df1))

## [1.1.0](https://github.com/thalesraymond/galaxify-monorepo/compare/ship-service-v1.0.0...ship-service-v1.1.0) (2026-12-18)


### Features

* **events:** add bounded delayed retries for transient consumer failures ([#325](https://github.com/thalesraymond/galaxify-monorepo/issues/325)) ([#384](https://github.com/thalesraymond/galaxify-monorepo/issues/384)) ([28ace85](https://github.com/thalesraymond/galaxify-monorepo/commit/28ace857c34bfaa4798514b2f8b6fd3a6db78538))
* **ship,expedition:** reject stale ship snapshots using aggregate revisions ([#324](https://github.com/thalesraymond/galaxify-monorepo/issues/324)) ([#387](https://github.com/thalesraymond/galaxify-monorepo/issues/387)) ([14e7466](https://github.com/thalesraymond/galaxify-monorepo/commit/14e74664a09ef7046431659697f038d6f1799ec7))
* **telemetry:** propagate W3C trace context through HTTP, outbox, and RabbitMQ ([#326](https://github.com/thalesraymond/galaxify-monorepo/issues/326)) ([#385](https://github.com/thalesraymond/galaxify-monorepo/issues/385)) ([22ca18c](https://github.com/thalesraymond/galaxify-monorepo/commit/22ca18c464dbb90e56233cca0137eeff4fbdd631))
* **user-service:** implement email verification with abuse controls ([#331](https://github.com/thalesraymond/galaxify-monorepo/issues/331)) ([#392](https://github.com/thalesraymond/galaxify-monorepo/issues/392)) ([27a2333](https://github.com/thalesraymond/galaxify-monorepo/commit/27a2333fe04359dc00b14012bfd1e17458dc9718))

## 1.0.0 (2026-09-18)


### Features

* **auth:** implement JWT access token issuance and verification with tests ([#44](https://github.com/thalesraymond/galaxify-monorepo/issues/44)) ([8787704](https://github.com/thalesraymond/galaxify-monorepo/commit/8787704f1b395c659daeda7e71c4c4e6f5b9e7a5))
* **broker:** Implement event publishing and processing with RabbitMQ ([#21](https://github.com/thalesraymond/galaxify-monorepo/issues/21)) ([f674e79](https://github.com/thalesraymond/galaxify-monorepo/commit/f674e798baf351be5b2539c71ccbab6cec5480a3))
* **expedition:** implement launch endpoint ([#70](https://github.com/thalesraymond/galaxify-monorepo/issues/70)) ([#124](https://github.com/thalesraymond/galaxify-monorepo/issues/124)) ([7964f5b](https://github.com/thalesraymond/galaxify-monorepo/commit/7964f5b7fa7da6e0d52b3fa30d773ae8d3f548f6))
* implement expedition read endpoints ([#122](https://github.com/thalesraymond/galaxify-monorepo/issues/122)) ([c58d821](https://github.com/thalesraymond/galaxify-monorepo/commit/c58d82133d894153f6f64441a9ca54e6280e485e))
* **middleware:** Refactor health check handling and add request ID middleware ([#22](https://github.com/thalesraymond/galaxify-monorepo/issues/22)) ([db2087c](https://github.com/thalesraymond/galaxify-monorepo/commit/db2087ca0d8219503d3c838307c34304af77beed))
* **openapi:** add service contracts and kin-openapi conformance tests ([#164](https://github.com/thalesraymond/galaxify-monorepo/issues/164)) ([b53f314](https://github.com/thalesraymond/galaxify-monorepo/commit/b53f3141f796edfc75a2c6e2ce9555e9f70dd676))
* **outbox:** Implement transactional outbox for event staging ([#125](https://github.com/thalesraymond/galaxify-monorepo/issues/125)) ([e39bb32](https://github.com/thalesraymond/galaxify-monorepo/commit/e39bb320a3a9102ae49850a63741986add093a21))
* serve HTTP health endpoint in each Go service (ADR-0002) ([#6](https://github.com/thalesraymond/galaxify-monorepo/issues/6)) ([32ebd2f](https://github.com/thalesraymond/galaxify-monorepo/commit/32ebd2f1dfa6097240cbeb5c8c4a8b38e41f50f0))
* **ship-service:** consume daily outcome events ([#64](https://github.com/thalesraymond/galaxify-monorepo/issues/64)) ([#116](https://github.com/thalesraymond/galaxify-monorepo/issues/116)) ([6966af3](https://github.com/thalesraymond/galaxify-monorepo/commit/6966af3145cbc68a02e6597348a559893b25c993))
* **ship-service:** define ships table schema and sqlc queries ([#62](https://github.com/thalesraymond/galaxify-monorepo/issues/62)) ([#108](https://github.com/thalesraymond/galaxify-monorepo/issues/108)) ([4f953a2](https://github.com/thalesraymond/galaxify-monorepo/commit/4f953a26d919b8fac7de5c61ac81818318b8a708))
* **ship-service:** Implement expedition lifecycle event consumers ([#123](https://github.com/thalesraymond/galaxify-monorepo/issues/123)) ([e1cee84](https://github.com/thalesraymond/galaxify-monorepo/commit/e1cee84e0b3fab173cb69260bdd866215abfc888))
* **ship-service:** implement GET /ships/me handler ([#67](https://github.com/thalesraymond/galaxify-monorepo/issues/67)) ([#118](https://github.com/thalesraymond/galaxify-monorepo/issues/118)) ([15d99fe](https://github.com/thalesraymond/galaxify-monorepo/commit/15d99fe92b1c99e47a7dc8541aa171de166f381d))
* **ship-service:** implement user.created consumer ([#63](https://github.com/thalesraymond/galaxify-monorepo/issues/63)) ([#112](https://github.com/thalesraymond/galaxify-monorepo/issues/112)) ([6275bbb](https://github.com/thalesraymond/galaxify-monorepo/commit/6275bbb936a0ad0a5595008ae26cea2551cda5e9))
* **ship:** add repair endpoint ([#117](https://github.com/thalesraymond/galaxify-monorepo/issues/117)) ([8cc152f](https://github.com/thalesraymond/galaxify-monorepo/commit/8cc152f53fdc9c622721a76531806fe1fa100987))
* **user-service:** Implement user signup functionality with JWT key management ([#88](https://github.com/thalesraymond/galaxify-monorepo/issues/88)) ([715286d](https://github.com/thalesraymond/galaxify-monorepo/commit/715286d25945201f138f745b77280e8316717547))


### Bug Fixes

* ensure UTC timestamps in ship and expedition services ([#179](https://github.com/thalesraymond/galaxify-monorepo/issues/179)) ([43f1877](https://github.com/thalesraymond/galaxify-monorepo/commit/43f1877eff3014a81f0bc374a6715e64bd0dc6f1))
