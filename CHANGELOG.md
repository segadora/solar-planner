# Changelog

## [1.2.0](https://github.com/segadora/solar-planner/compare/v1.1.0...v1.2.0) (2027-01-02)


### Features

* **car:** charge with surplus solar power ([a0d2347](https://github.com/segadora/solar-planner/commit/a0d2347e405b04b81d1c7d0e812b0f4821dfcc19))
* **car:** let surplus charging buy a set amount, and make its stops certain ([39ecf12](https://github.com/segadora/solar-planner/commit/39ecf12630196ce8aa5c84e463ffac3b9667c89a))
* **car:** make the surplus mode's grid power a general car setting ([f8713a4](https://github.com/segadora/solar-planner/commit/f8713a48e580aed805d11660ffc085d9518fcfb8))
* **car:** read a Skoda with the official MyŠkoda API ([9c2c6a6](https://github.com/segadora/solar-planner/commit/9c2c6a6c5c0c1d33d94cc73377ce87c2b489e611))
* **car:** set the charge speed, and start and stop without a car or an inverter ([e450e98](https://github.com/segadora/solar-planner/commit/e450e984433a5b8fc525ab832e544a4f3b103778))
* **charger:** let a bridge offer a charge speed limit ([903a2a5](https://github.com/segadora/solar-planner/commit/903a2a58eedb891f1b90c9bd93f48a8fb97dec18))
* **foxess:** add a bridge for Fox ESS chargers over OCPP 1.6J ([61c4b14](https://github.com/segadora/solar-planner/commit/61c4b14ed79fc3bc54a89d801be7d5661a7dfe68))
* **growatt:** show the time-period firmware's modes and weekdays ([aba5b60](https://github.com/segadora/solar-planner/commit/aba5b609ec726c1ccbbd53c0c8ab45cae3b25fb3))
* **growatt:** write time-of-use periods on the time-period firmware ([3604e31](https://github.com/segadora/solar-planner/commit/3604e3175d4007889d940513112a60d9290030b9))
* **modbus-proxy:** forward writes with MODBUS_PROXY_WRITES ([b0a5550](https://github.com/segadora/solar-planner/commit/b0a5550b1b11922006ba482174a6c16c79905aa3))
* **planner:** plan to the midnight after 48 hours ([2040db3](https://github.com/segadora/solar-planner/commit/2040db3ed59c0acd3e12b475b24cb27210409a75))


### Bug Fixes

* **car:** stop surplus charges without the database, and per charger ([870c85a](https://github.com/segadora/solar-planner/commit/870c85a5f4861ce7084e23f281a0f0d2cd5255d4))
* **foxess:** compare the charger's password without hashing it ([2cbbf72](https://github.com/segadora/solar-planner/commit/2cbbf72102462ed65d8e96a924ecbb765cf9d7f7))
* **ocpp:** keep a charger's limit when it drops during a write ([35d3595](https://github.com/segadora/solar-planner/commit/35d359530dd5b2d216328dc4d4bb880d2e158a80))
* **web:** refresh the recorder status on an open page ([839de35](https://github.com/segadora/solar-planner/commit/839de35b8f92627d839384b705870e0eab6eaba5))

## [1.1.0](https://github.com/segadora/solar-planner/compare/v1.0.0...v1.1.0) (2026-12-27)


### Features

* plan the battery with evcc's optimizer ([78b889a](https://github.com/segadora/solar-planner/commit/78b889a3120e8779e5df6df4e7e026136a1201af))
* **web:** show the whole plan in the Overview chart ([bcef08a](https://github.com/segadora/solar-planner/commit/bcef08a059541830678acffd59797900aa9943d7))

## [1.0.0](https://github.com/segadora/solar-planner/compare/v6.4.1...v1.0.0) (2026-12-16)


### Miscellaneous Chores

* release 1.0.0 ([e570b71](https://github.com/segadora/solar-planner/commit/e570b71b91dfec3701bf433442d5f74b52fbda07))
