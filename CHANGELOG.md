# Changelog

## [2.3.0](https://github.com/canonical/authorization-service/compare/v2.2.0...v2.3.0) (2026-12-19)


### Features

* **api:** define AuthorizationCheckService BatchCheck protobuf contract ([e6ef495](https://github.com/canonical/authorization-service/commit/e6ef49513436ab53ac35ed8ef57de71571d94c52))
* **api:** define RebacManagementService protobuf, gateway, and OpenAPI specs ([d00ee1a](https://github.com/canonical/authorization-service/commit/d00ee1a218df2fa7a847498321222720d4a24b44))
* **authz:** add offline authz validate, write-model --dry-run, and model/rules cross-validation ([a1bc429](https://github.com/canonical/authorization-service/commit/a1bc429bb39b76ddd8b925d728748e60113ba144))
* **authz:** add offline authz validate, write-model --dry-run, and model/rules cross-validation ([#133](https://github.com/canonical/authorization-service/issues/133)) ([c4cc41b](https://github.com/canonical/authorization-service/commit/c4cc41b9ec68480d32c8893e8a8db125988e3468))
* **authz:** allow group#member on role.assignee and drop owner ([8b3fbbe](https://github.com/canonical/authorization-service/commit/8b3fbbe547999f9efee9b9fead4fe48ca716f590))
* **authz:** enforce strict UUID validation and lowercase normalization on group IDs ([49c46b3](https://github.com/canonical/authorization-service/commit/49c46b385439c5d1ad8457e1673ee6886adeaab4))
* **authz:** implement BatchCheckService and Prometheus metrics ([14c7d0e](https://github.com/canonical/authorization-service/commit/14c7d0e6c7d8601f3e85c99493e9f9d600cc9235))
* **authz:** inject STS TokenClaims groups as contextual tuples ([85d89e8](https://github.com/canonical/authorization-service/commit/85d89e85350d7b88f293f4613ba398c3beac9a70))
* **authz:** promote group to a manageable resource type ([40da394](https://github.com/canonical/authorization-service/commit/40da394e29e4448cb515fcd61bc047d03bf7c381))
* **cli:** add authz rules apply and get subcommands ([8d4b25d](https://github.com/canonical/authorization-service/commit/8d4b25de83ca06102b7fe8ca3b027dc2ef22742a))
* **cli:** add backfill replay command and wire resource backfill in worker and seed ([e2ef0b3](https://github.com/canonical/authorization-service/commit/e2ef0b3e31a0fe8495b95922ec3c9c53f43a6e4b))
* **client:** vendor sts.v1.TokenClaims proto and Go bindings ([8775798](https://github.com/canonical/authorization-service/commit/87757989953f4d65414fd0ec5684f13e6796edc8))
* **db,model:** add rebac management schema, model inspector, and domain types ([e06b6ea](https://github.com/canonical/authorization-service/commit/e06b6eaf6f494242051ee5624477806e1042aaa2))
* **db:** add 00005 schema for role_types, role_role_types, and authorization_resources ([582d67a](https://github.com/canonical/authorization-service/commit/582d67a0f8c6ac8368c8fb5aaa07cf119e32bb31))
* **db:** add authorization_rule.match column in migration 00006 ([ae88530](https://github.com/canonical/authorization-service/commit/ae8853031815e715be4f1379af3aeda4471366e4))
* **federate:** allow portal users to access tenant-service /me/tenants ([#132](https://github.com/canonical/authorization-service/issues/132)) ([f491161](https://github.com/canonical/authorization-service/commit/f4911610da29ed5db901026168738ae742aa80d9))
* **federate:** federate storage service ([19f525a](https://github.com/canonical/authorization-service/commit/19f525a3b082797efa49570a87d9790592ebce6c))
* **federate:** federate storage service ([#161](https://github.com/canonical/authorization-service/issues/161)) ([d15789f](https://github.com/canonical/authorization-service/commit/d15789fb22e565c068d66f8c4abaadbd74c2f9df))
* **listen,worker:** add ResourceLifecycleEvent validation, ordered folding, and per-chunk OpenFGA mirroring ([5e18f61](https://github.com/canonical/authorization-service/commit/5e18f61533ddd6a87013503af3496eb2ad013370))
* **listen,worker:** reject persisted writes targeting core group type ([6cc45aa](https://github.com/canonical/authorization-service/commit/6cc45aac14e36d564258e8bdde0b711c126371a3))
* **management:** add read-only role-types catalog endpoints and system role guards ([4355a2e](https://github.com/canonical/authorization-service/commit/4355a2e82c9a80a8a7038a9885d206e666873ebf))
* **management:** implement ListRoleGroups RPC handler ([f57a0be](https://github.com/canonical/authorization-service/commit/f57a0be21fa26b7e156e4961eb4aa540156b4dc3))
* **management:** implement RebacManagementService, metrics, authz, and worker cleanup ([24c176c](https://github.com/canonical/authorization-service/commit/24c176c7b5efd8576245927ab0c86135cae54dab))
* **proto:** add ListRoleGroups RPC and OpenAPI definition ([d9a8dcc](https://github.com/canonical/authorization-service/commit/d9a8dcc19f1b54779781e008d527388ea6589f60))
* **proto:** add ResourceLifecycleEvent and read-only role-types catalog RPCs ([b753696](https://github.com/canonical/authorization-service/commit/b753696f5cba1ef4aa4b0aa8a89e11b53d32668c))
* **proto:** define RuleIngestionService gRPC API and generate bindings ([80dff2a](https://github.com/canonical/authorization-service/commit/80dff2a2ea783e64ec5ca91e27bd1681fce94607))
* **repo:** add management repository and permission_work projection updates ([028a80b](https://github.com/canonical/authorization-service/commit/028a80b3078e583738c7d6113a30d9ba8d2aee55))
* **repository:** add ListRoleGroups keyset-paginated query ([41fd087](https://github.com/canonical/authorization-service/commit/41fd087a4d4fbd047694d744bcecb066535d3eaf))
* **repository:** add role_types catalog, system roles, backfill queries, and per-chunk resource mirroring ([3d0839e](https://github.com/canonical/authorization-service/commit/3d0839eae76d1a2ba9080b93e5abb7123af76522))
* **repository:** persist rule match templates and expose active rule reads ([7bb838e](https://github.com/canonical/authorization-service/commit/7bb838e9ebbfe733d510919fdca7b473c122e5d0))
* **rules:** add backfill YAML validation, OpenFGA cross-validation, and role_type_mappings seeding ([da7a798](https://github.com/canonical/authorization-service/commit/da7a7985eef28fcfc79dc4281fb0d348e57d16ac))
* **rules:** implement credential-free RuleIngestionService and metrics ([5e47b88](https://github.com/canonical/authorization-service/commit/5e47b88d52e7c2301cf46369e57a577efb4fa5b6))
* **rules:** share OpenFGA cross-validation and add comparison and overlap helpers ([9d64826](https://github.com/canonical/authorization-service/commit/9d64826933eaa486e027433e14b02f604b5988d4))
* **server,config,cmd:** wire RebacManagementService into gRPC, REST gateway, and serve ([75c2b1e](https://github.com/canonical/authorization-service/commit/75c2b1e9523cf66124aef55852bbdd252bc24b11))
* **server:** enable gRPC server reflection unconditionally ([4b9d085](https://github.com/canonical/authorization-service/commit/4b9d085df3997d2b8c432d65469a4ba8306a4fb8))
* **server:** wire BatchCheckService and enable gRPC reflection unconditionally ([35813ef](https://github.com/canonical/authorization-service/commit/35813efb7fd091da69c3fea22f851a91b3d40163))
* **server:** wire RuleIngestionService into config, gRPC server, and serve ([fd3fcbe](https://github.com/canonical/authorization-service/commit/fd3fcbea9f8882ed98632479ad8f2e5983fc453d))
* **worker:** attach tenant_match per OpenFGA model type restriction ([043c4c5](https://github.com/canonical/authorization-service/commit/043c4c5bc9a6069eb65ed9392370244704620199))


### Bug Fixes

* **api:** rename user to subject, add BatchCheckErrorCode, omit context ([6ebf0fa](https://github.com/canonical/authorization-service/commit/6ebf0fa838838867c7fb7612f1d850134c86f76b))
* **authz:** address PR [#133](https://github.com/canonical/authorization-service/issues/133) review feedback ([526e3c5](https://github.com/canonical/authorization-service/commit/526e3c5d7856293db72edb9bf85c765797ba2a18))
* **authz:** tighten validation, map FgaApiValidationError, refine metrics and tests ([1275063](https://github.com/canonical/authorization-service/commit/12750635eec5c1fbb5a9cf9c2dd2ce5a0b964cf5))
* **deps:** remediate Go stdlib and x/net CVEs across CI, rock, and Docker ([832437b](https://github.com/canonical/authorization-service/commit/832437b3acba38ad4b74cc39d2a40fa7535fc5d6))
* **deps:** update go deps ([63dbaaf](https://github.com/canonical/authorization-service/commit/63dbaafe223a28342c1509c0970fa977d1095d61))
* **federate:** allow operators to run the storage bucket test ([2e6bac9](https://github.com/canonical/authorization-service/commit/2e6bac94480f3a85ffcc195e2a8aba034754f840))
* **federate:** match storage download key as one segment ([5324078](https://github.com/canonical/authorization-service/commit/5324078feb71edb68e145a30c6303be6f4f1e3f6))
* **federate:** match support routes on the /gateway/support prefix ([122e9c9](https://github.com/canonical/authorization-service/commit/122e9c95fc368d7877e5c179a176905a7b9fcf8e))
* **federate:** match support routes on the /gateway/support prefix ([#144](https://github.com/canonical/authorization-service/issues/144)) ([8c93ebe](https://github.com/canonical/authorization-service/commit/8c93ebeab9fdc4b3e5a6c52dbedb337598839be5))
* **federate:** remove storage health rule ([554f5c3](https://github.com/canonical/authorization-service/commit/554f5c3593734842e34c33bd8e5d83b7335829bf))
* **federate:** remove storage token rule ([3bc90fa](https://github.com/canonical/authorization-service/commit/3bc90fac993a2833c46251ac2ead06288262a041))
* **federate:** require can_edit for storage write routes ([811adbe](https://github.com/canonical/authorization-service/commit/811adbe8965b711f84edb2840f1645b4b454a051))
* **federate:** use exact rules for storage bucket routes ([a41d7da](https://github.com/canonical/authorization-service/commit/a41d7dab3a1e1816d7926b4e555550e64695068b))
* **rules:** add deterministic candidate tie-break, validation, timeouts, and CLI --service ([22d028e](https://github.com/canonical/authorization-service/commit/22d028ec77843e4c7635fed59e159c010631b260))
* **rules:** address review feedback, model-driven subject types, and docs ([5f4d605](https://github.com/canonical/authorization-service/commit/5f4d6050af8e1f46a3aee8f1f575d7bf7b03bb83))
* **server:** restore Development guard on gRPC reflection and clean up tests ([faefab1](https://github.com/canonical/authorization-service/commit/faefab12b35f48cc3bed13fcd5eb3d2473f6db86))
* **worker:** sweep stale object mirror rows after drain and reconcile specs ([7e77468](https://github.com/canonical/authorization-service/commit/7e77468b87b93b9c276cddc455b118d25a6dfbd2))

## [2.2.0](https://github.com/canonical/authorization-service/compare/v2.1.0...v2.2.0) (2026-11-25)


### Features

* **federate:** federate support service and add platform core type ([c899bc1](https://github.com/canonical/authorization-service/commit/c899bc17b35ec2fd9ae57b76a5c9847730963e25))
* **federate:** federate support service and add platform core type ([#125](https://github.com/canonical/authorization-service/issues/125)) ([1174dd3](https://github.com/canonical/authorization-service/commit/1174dd3c3a3f0c8c1403ab9dad988d82984b2ca3))


### Bug Fixes

* **authz:** rename platform, add user/role#assignee ([c2d99e4](https://github.com/canonical/authorization-service/commit/c2d99e4b90dbb985cc2961b548a82ee88357deb7))
* **federate:** remove support redundant rules ([76783de](https://github.com/canonical/authorization-service/commit/76783de46627968a42d5173c6c0b417903b9bc5c))
* **federate:** underscore in types, rules hardened ([e7a700d](https://github.com/canonical/authorization-service/commit/e7a700da03a64605b581e101b5e820030b512196))

## [2.1.0](https://github.com/canonical/authorization-service/compare/v2.0.3...v2.1.0) (2026-11-16)


### Features

* **authz:** implement dual authentication with delegated STS token exchange ([4122e74](https://github.com/canonical/authorization-service/commit/4122e747d098232f5f09d45679440f1604ce1afb))
* **build:** support amd64, arm64, and riscv64 Go binary compilation ([cf92787](https://github.com/canonical/authorization-service/commit/cf9278775a32e8e98fa092f0302573a67ee8f415))
* **build:** support multi-arch binaries (amd64, arm64, riscv64) and rocks (amd64, arm64) ([#110](https://github.com/canonical/authorization-service/issues/110)) ([b325867](https://github.com/canonical/authorization-service/commit/b3258678781cd4a311cb08a2dbaa1e6385fa8de3))
* **ci:** shift-left vulnerability check & release quarantine gate ([eda022f](https://github.com/canonical/authorization-service/commit/eda022f953e188a839ef238da4d324164d0cbf53))
* **ci:** shift-left vulnerability check & release quarantine gate ([#92](https://github.com/canonical/authorization-service/issues/92)) ([270971a](https://github.com/canonical/authorization-service/commit/270971aedfbd9cc563129de869122f4d1420671e))
* **cli:** add topics command group with list and ensure subcommands ([b2cf890](https://github.com/canonical/authorization-service/commit/b2cf890e65271885350a76aa2a5b110229b03193))
* **cmd:** execute ensure-topics automatically on listen command ([c8ff1d9](https://github.com/canonical/authorization-service/commit/c8ff1d9695e5ea44c57a3b9b2aec80c644d2ddd6))
* **config:** add listener config section and scope component validation and initialization ([8512c27](https://github.com/canonical/authorization-service/commit/8512c27fdcc002a30f6f1a682801f41af8dffe43))
* expose `/healthz` health check endpoint for `worker` and `listen` components ([#114](https://github.com/canonical/authorization-service/issues/114)) ([732ca69](https://github.com/canonical/authorization-service/commit/732ca699112fef7c1a1fe2a6d3cb7ea6c6a6ce5b))
* **kafka:** add embedded FS strategy for federated services discovery ([107602c](https://github.com/canonical/authorization-service/commit/107602c6de22e37722cd37cf048070f6b2efb860))
* **listen:** support standalone, platform, and hybrid ingestion modes with gRPC endpoint ([d595002](https://github.com/canonical/authorization-service/commit/d595002e4f23de53e72b7aa073b0010975f855e6))
* **listen:** support standalone, platform, and hybrid ingestion modes with gRPC endpoint ([#117](https://github.com/canonical/authorization-service/issues/117)) ([e761187](https://github.com/canonical/authorization-service/commit/e761187f9a619954136eabf3cfa3d23ad1e47aea))
* make worker and listener expose a healthcheck endpoint ([0f2dfc8](https://github.com/canonical/authorization-service/commit/0f2dfc8033813ea5f99b2894485607df342230e3))
* **metrics:** add auth_type and latency histograms for external authz ([35ac420](https://github.com/canonical/authorization-service/commit/35ac420f40991b3502510f227930006788a4a1b4))
* **proto:** add PermissionIngestionService for gRPC permission updates ([66120b1](https://github.com/canonical/authorization-service/commit/66120b149d31aa7e06c6d360660a9a54663b7246))
* **rock:** support amd64 and arm64 in rockcraft and container build configs ([4a21ad0](https://github.com/canonical/authorization-service/commit/4a21ad0d466a9e8c12aba8e8945884b19f806efa))
* support M2M client credentials dual authentication ([#102](https://github.com/canonical/authorization-service/issues/102)) ([18021ab](https://github.com/canonical/authorization-service/commit/18021ab91a8dad421d404604ea4a662dfacb0084))


### Bug Fixes

* **build:** configure local Go toolchain for rockcraft build environment ([0ab1a31](https://github.com/canonical/authorization-service/commit/0ab1a31c9f7597fffd6a8ebb29a4e941503918be))
* **ci:** bump canonical/identity-team workflows to v1.18.0 ([ee6d363](https://github.com/canonical/authorization-service/commit/ee6d36359face538e53cdb9c161aa8fac48720bb))
* **deps:** bump github.com/klauspost/compress to v1.20.2 ([4b3b44a](https://github.com/canonical/authorization-service/commit/4b3b44aeb253a6e2827101d06ade5d8c5244ff85))
* **deps:** bump go-jose/v4, golang.org/x/*, and Go toolchain to address CVEs ([5c0fcc3](https://github.com/canonical/authorization-service/commit/5c0fcc300356e86885f72855904a4b9f6d99037e))
* **deps:** bump go-jose/v4, golang.org/x/*, and Go toolchain to address CVEs ([#123](https://github.com/canonical/authorization-service/issues/123)) ([5980e2f](https://github.com/canonical/authorization-service/commit/5980e2f993fb8a96dc962ced9101071fc565be80))
* **deps:** update Go toolchain version and dependencies to resolve security vulnerabilities ([e886e66](https://github.com/canonical/authorization-service/commit/e886e667654155e9ae5cbd6a57ae407a01ac0cce))
* **deps:** update module github.com/getkin/kin-openapi to v0.149.0 [security] ([d77f91d](https://github.com/canonical/authorization-service/commit/d77f91d3b3233cad9eac99657cc57f5cc8b30036))
* federate hook service ([0925aa9](https://github.com/canonical/authorization-service/commit/0925aa92f17d6b692471a166acd8a4baf0db6d60))
* invert kafka topic naming convention from suffix to prefix ([ca4b8b4](https://github.com/canonical/authorization-service/commit/ca4b8b4f74ad59a27a1e2181bea1b115fb35febc))
* invert kafka topic naming convention from suffix to prefix ([#96](https://github.com/canonical/authorization-service/issues/96)) ([2e746ad](https://github.com/canonical/authorization-service/commit/2e746ad1d65349d5e4ce9d83b1d27f968468e9c0))

## [2.0.3](https://github.com/canonical/authorization-service/compare/v2.0.2...v2.0.3) (2026-09-24)


### Bug Fixes

* only initialize kafka on the listener ([e0d0a7e](https://github.com/canonical/authorization-service/commit/e0d0a7e5a07be808efd5e7553202321ba5fcb1f5))
* only initialize kafka on the listener ([#82](https://github.com/canonical/authorization-service/issues/82)) ([fc844e3](https://github.com/canonical/authorization-service/commit/fc844e36d3a87e9e749567c53c2ab75ddf0ba75d))

## [2.0.2](https://github.com/canonical/authorization-service/compare/v2.0.1...v2.0.2) (2026-09-14)


### Bug Fixes

* make `openfga_authorization_model_id` optional ([#80](https://github.com/canonical/authorization-service/issues/80)) ([d734df6](https://github.com/canonical/authorization-service/commit/d734df681e54366c92a480da6ac47e102c908c21))
* make openfga_authorization_model_id optional ([60cb304](https://github.com/canonical/authorization-service/commit/60cb304e8b270de2b6e78bf27752140241e75f2a))

## [2.0.1](https://github.com/canonical/authorization-service/compare/v2.0.0...v2.0.1) (2026-09-02)


### Bug Fixes

* **deps:** update module github.com/getkin/kin-openapi to v0.144.0 [security] ([f6b628e](https://github.com/canonical/authorization-service/commit/f6b628e29c31d60846cceee2c29e801594bbd70d))
* **deps:** update module github.com/getkin/kin-openapi to v0.144.0 [security] ([#48](https://github.com/canonical/authorization-service/issues/48)) ([e8f28ec](https://github.com/canonical/authorization-service/commit/e8f28ec90784148355f2e43455540165cfcff651))
* passing of OpenFGA credentials to HTTPClient for the SDK ([46a9300](https://github.com/canonical/authorization-service/commit/46a930061b30d0b6ac7351120e82222ac3d491f1))

## [2.0.0](https://github.com/canonical/authorization-service/compare/v1.0.0...v2.0.0) (2026-09-01)


### ⚠ BREAKING CHANGES

* conform openfga env var names

### Features

* **authz:** log a single structured decision line per Check() call ([bfc8a4d](https://github.com/canonical/authorization-service/commit/bfc8a4decd665ac8a707f6ccb40d6e89314e36e0))
* **cli:** add persistent --fga-api-key flag to root command ([032e17f](https://github.com/canonical/authorization-service/commit/032e17f25f9ccf9e624f62e42c84f39d09b916ed))
* **config:** correlate SetupLogger output with service identity and traces ([de4f085](https://github.com/canonical/authorization-service/commit/de4f0859eb70674fed5ef470138b52127f4f7c85))
* **logging:** add trace-correlated log handler and capturing test helper ([ea44afe](https://github.com/canonical/authorization-service/commit/ea44afe411713f970fc60944c45c65f088a6231d))
* **logging:** propagate correlation ID through the Kafka ingest and worker pipeline ([07e29e6](https://github.com/canonical/authorization-service/commit/07e29e60ffdcaf1593e229a1a4bfb0a58a2d8bf9))
* **metrics:** add core Prometheus metrics package ([7d46cdf](https://github.com/canonical/authorization-service/commit/7d46cdfb2cbdc36b338ba894758f713cadf9810f))
* **metrics:** expose dedicated /metrics endpoint on each long-running binary ([5a16602](https://github.com/canonical/authorization-service/commit/5a166029bb572782fd8716b8a04d830d9c426111))
* **metrics:** instrument gRPC and REST transport layers ([2bc2b5c](https://github.com/canonical/authorization-service/commit/2bc2b5c4cff38c91e4450de442d3a572bb4fc495))
* **metrics:** instrument repository, authz check, and permissions services ([5736577](https://github.com/canonical/authorization-service/commit/57365777470b4c3bc6949a8436d89c717daaf3d5))
* **metrics:** instrument worker, reaper, and Kafka ingestion pipeline ([8ba8ae5](https://github.com/canonical/authorization-service/commit/8ba8ae566d6ee82709b7d5f639c561c1a299fdc4))
* **server:** correlate gRPC and REST requests with a request ID ([c5b12ce](https://github.com/canonical/authorization-service/commit/c5b12ce3b45c87ad64a5df454424e969766eb1c8))
* **terraform:** integrate Kafka pipeline, split deployments, and sequence bootstrapping ([29ac97e](https://github.com/canonical/authorization-service/commit/29ac97e219d215d0250ea27ddcb0bb96ace161d3))


### Bug Fixes

* add viper default for logging.add_source ([65ec149](https://github.com/canonical/authorization-service/commit/65ec1498ddbc0150941493fcf2338e45a245b24d))
* **cmd:** emit valid JSON fallback log when config fails to load ([317e5c6](https://github.com/canonical/authorization-service/commit/317e5c636fc34a227462f6700357622c71bb4f0d))
* **config:** bind environment variables and CLI flag for OpenFGA API key ([d8309ce](https://github.com/canonical/authorization-service/commit/d8309cee31d5939904a7c5e671a94926757417aa))
* conform openfga env var names ([ac7ca06](https://github.com/canonical/authorization-service/commit/ac7ca06dc72eadbee69e328bb747e17875e959cb))
* **postgres:** drop raw SQL text from query and exec logs ([92f560d](https://github.com/canonical/authorization-service/commit/92f560d5fea48743b47c25d911b67ae0679f3964))
* properly quote db init script ([d2abbf8](https://github.com/canonical/authorization-service/commit/d2abbf8449fe774ae96eb66a1a1deff92dd27450))
* update the default ports ([066f19f](https://github.com/canonical/authorization-service/commit/066f19f1e0383888042fa2f87413035194826a2c))

## [1.0.0](https://github.com/canonical/authorization-service/compare/v0.2.0...v1.0.0) (2026-08-27)


### ⚠ BREAKING CHANGES

* conform openfga env var names

### Features

* add dry-run and embedded ModelFS scanning to seed command ([e00e744](https://github.com/canonical/authorization-service/commit/e00e744764ec21b27305b199b1eed2d5162d7e8b))
* add Username config for valkey/redis connection ([8bd57eb](https://github.com/canonical/authorization-service/commit/8bd57eb6050dc13b98d39bd68592e65fb9b21776))
* **authz:** add dummy federated service and relocate fga.mod ([9362f5d](https://github.com/canonical/authorization-service/commit/9362f5d2e35b97fc95a9a58ff7c48882a466ac01))
* **authz:** enforce tenant validation in external check when multitenancy is enabled ([6521411](https://github.com/canonical/authorization-service/commit/65214117c46e261f2a6f4b32de6e8acb445d2553))
* **authz:** introduce modular OpenFGA core schema and folder structure ([6c76d2d](https://github.com/canonical/authorization-service/commit/6c76d2d065f2366c5082f0f603fef8fd51685513))
* **authz:** log a single structured decision line per Check() call ([bfc8a4d](https://github.com/canonical/authorization-service/commit/bfc8a4decd665ac8a707f6ccb40d6e89314e36e0))
* **authz:** refactor write-model command to compile modular schemas programmatically ([cdac6eb](https://github.com/canonical/authorization-service/commit/cdac6eb1e1391a279212a9eb4bad7929ff6132f5))
* **authz:** support toggling multitenancy with tenant_enabled flag in tenant_match condition ([3fac769](https://github.com/canonical/authorization-service/commit/3fac7692925d0e2804570ba2fe475c025759ecc3))
* **cli:** add seed validate subcommand and decouple from config ([b7df075](https://github.com/canonical/authorization-service/commit/b7df075706f2091d4c55a5870e7dc09d8c769f4d))
* **cli:** introduce top-level reaper command and --no-reaper flag ([8c83840](https://github.com/canonical/authorization-service/commit/8c83840a2822026205b4509249b7fa78d7dd04af))
* **config:** correlate SetupLogger output with service identity and traces ([de4f085](https://github.com/canonical/authorization-service/commit/de4f0859eb70674fed5ef470138b52127f4f7c85))
* **config:** integrate viper and mapstructure for unified configuration loading ([8269949](https://github.com/canonical/authorization-service/commit/82699498e79e98a10a04b35e73d217036bcbf0d0))
* **config:** wire multi-service listener and ensure-topics command ([2c7ddef](https://github.com/canonical/authorization-service/commit/2c7ddefc0dbf19ddad6ed3d5e11ce4cd7d1ad17f))
* **core:** add userset subject parsing, validation, and storage mirroring ([ea26815](https://github.com/canonical/authorization-service/commit/ea268158d73b4bb82b8fe276a69954b7461fcd4b))
* **db:** add user_set_subject_relation to authorization_tuples in migration 0003 ([778717e](https://github.com/canonical/authorization-service/commit/778717e39cc72f5fb19cc1972c933624a766cc77))
* **db:** introduce federated_service table and add index on service_id ([0d205e2](https://github.com/canonical/authorization-service/commit/0d205e261ac249ac6cdb88b8a8c63b463ae3a4ef))
* **deploy:** add Terraform infrastructure configurations for Canonical Kubernetes ([86fd2cd](https://github.com/canonical/authorization-service/commit/86fd2cdd3e42080be9b0080552198a60c84dee2f))
* **docker:** add Kafka broker to development dependencies ([7b06438](https://github.com/canonical/authorization-service/commit/7b064386818d5c6435a2ff671b677ff429eb13b9))
* **fga:** add multitenancy support to worker ingestion and external authz runtime ([987f558](https://github.com/canonical/authorization-service/commit/987f55896f79000e81276f86d1b5c11221b772e8))
* implement CLI command for seeding versioned route rules ([25acd95](https://github.com/canonical/authorization-service/commit/25acd954427bb103e12f4a9850dbf1b883feeac2))
* introduce real message structures for Permission updates and errors ([0657beb](https://github.com/canonical/authorization-service/commit/0657beb98e4d7c8c0301ca51a01ea5f6b635471f))
* introduce real message structures for Permission updates and errors ([#36](https://github.com/canonical/authorization-service/issues/36)) ([31e9f97](https://github.com/canonical/authorization-service/commit/31e9f971ea3a06807f9f3bb63292f327a1854c94))
* **kafka:** add Kafka consumer and publisher integration ([40b2b76](https://github.com/canonical/authorization-service/commit/40b2b765502363d1d2e5598eee573ec141ffe2be))
* **kafka:** consumer-group multi-topic consumption with in-order commits ([c985957](https://github.com/canonical/authorization-service/commit/c985957ada75a585cad103d1425f4a441175c469))
* **listen:** add listener service, config, and listen CLI command ([d457265](https://github.com/canonical/authorization-service/commit/d4572659b3f84650f3bcfd21ad77e23975bd3a40))
* **listen:** durable ingestion service, decoupled from OpenFGA ([babcbac](https://github.com/canonical/authorization-service/commit/babcbacecfb870e9ece83670c8e872df409d33ac))
* **logging:** add trace-correlated log handler and capturing test helper ([ea44afe](https://github.com/canonical/authorization-service/commit/ea44afe411713f970fc60944c45c65f088a6231d))
* **logging:** propagate correlation ID through the Kafka ingest and worker pipeline ([07e29e6](https://github.com/canonical/authorization-service/commit/07e29e60ffdcaf1593e229a1a4bfb0a58a2d8bf9))
* **metrics:** add core Prometheus metrics package ([7d46cdf](https://github.com/canonical/authorization-service/commit/7d46cdfb2cbdc36b338ba894758f713cadf9810f))
* **metrics:** expose dedicated /metrics endpoint on each long-running binary ([5a16602](https://github.com/canonical/authorization-service/commit/5a166029bb572782fd8716b8a04d830d9c426111))
* **metrics:** instrument gRPC and REST transport layers ([2bc2b5c](https://github.com/canonical/authorization-service/commit/2bc2b5c4cff38c91e4450de442d3a572bb4fc495))
* **metrics:** instrument repository, authz check, and permissions services ([5736577](https://github.com/canonical/authorization-service/commit/57365777470b4c3bc6949a8436d89c717daaf3d5))
* **metrics:** instrument worker, reaper, and Kafka ingestion pipeline ([8ba8ae5](https://github.com/canonical/authorization-service/commit/8ba8ae566d6ee82709b7d5f639c561c1a299fdc4))
* **model:** add ServiceSlug and Tenant to RuleWithTuples ([2f2f1fd](https://github.com/canonical/authorization-service/commit/2f2f1fd55cfee039cdabc4d72062afbf042fc999))
* **proto:** add WriteRequest and WriteRequestError messages ([d8da16e](https://github.com/canonical/authorization-service/commit/d8da16e93301cd742e73bc3428cf3e959cb10bfd))
* **proto:** align permission-update envelope with ID057 spec ([181cd62](https://github.com/canonical/authorization-service/commit/181cd62bc418aa7e0c0485bfe3fed5e25daba779))
* **repo:** join federated_service table on candidate rule query and scan service slug and tenant ([d73138f](https://github.com/canonical/authorization-service/commit/d73138f2f8c55d448465d7436336784f72ca6cc9))
* **repository:** add permission_update_work table and repository ([fff1415](https://github.com/canonical/authorization-service/commit/fff141599a5d7a5e92a830ab1951a2401e11bd70))
* **repo:** use transactional postgres advisory lock in ReclaimStale ([c4124aa](https://github.com/canonical/authorization-service/commit/c4124aa1f39aedc7e1c64cbaa8bbccebcecf36c6))
* **rules:** add required revision column to authorization_rule table ([2d475d4](https://github.com/canonical/authorization-service/commit/2d475d47ee5aef461707a96b5703c68788521199))
* **rules:** return matched rule on ResourceMapper Map ([6a101e1](https://github.com/canonical/authorization-service/commit/6a101e15b4a7928aa99aa2d8f4632c8744262d50))
* **server:** correlate gRPC and REST requests with a request ID ([c5b12ce](https://github.com/canonical/authorization-service/commit/c5b12ce3b45c87ad64a5df454424e969766eb1c8))
* **terraform:** integrate Kafka pipeline, split deployments, and sequence bootstrapping ([29ac97e](https://github.com/canonical/authorization-service/commit/29ac97e219d215d0250ea27ddcb0bb96ace161d3))
* **worker:** implement async permission-update worker processing stage ([9e493a8](https://github.com/canonical/authorization-service/commit/9e493a8ea45fb4ad7aca2190b58be966b655fd29))
* **worker:** implement periodic background reaper service ([3bb1ebf](https://github.com/canonical/authorization-service/commit/3bb1ebf2b08b49d497ba291eccf10639d78e7469))
* **worker:** implement retry and failure classification ([8af06bc](https://github.com/canonical/authorization-service/commit/8af06bcba2ea42e9090a8a6d7b37e55e765c6280))
* **worker:** sort claimed batch rows by EventTime for best-effort local ordering ([f8c1079](https://github.com/canonical/authorization-service/commit/f8c1079690436b480e2e2ce62da3c13f2b4e0136))


### Bug Fixes

* add contents:read pemission ([77adc43](https://github.com/canonical/authorization-service/commit/77adc4393a7c6ce8458fe461365b39b87511bc51))
* add missing actions permission for scan job ([9371828](https://github.com/canonical/authorization-service/commit/9371828431b522e82890a2cc618087f41e3c2193))
* add missing actions permission for scan job ([#27](https://github.com/canonical/authorization-service/issues/27)) ([748deab](https://github.com/canonical/authorization-service/commit/748deab6cb3da49cf87e05741ae74b2b2b6bb9d9))
* add viper default for logging.add_source ([65ec149](https://github.com/canonical/authorization-service/commit/65ec1498ddbc0150941493fcf2338e45a245b24d))
* ci publish action ([79f14fd](https://github.com/canonical/authorization-service/commit/79f14fd10adfce37dd09faec282c51f398007f46))
* ci publish action ([#16](https://github.com/canonical/authorization-service/issues/16)) ([b6fc818](https://github.com/canonical/authorization-service/commit/b6fc818a4c68a28c9504dbaf28ce5484456dc2ad))
* **ci:** add packages write permission to ci workflow ([5e568dc](https://github.com/canonical/authorization-service/commit/5e568dc9545ca30930636f8eb7df17c61bfde830))
* **ci:** add packages write permission to ci workflow ([9777350](https://github.com/canonical/authorization-service/commit/9777350f34342ce2d85efb83174cc3e750b0721d))
* **cmd:** emit valid JSON fallback log when config fails to load ([317e5c6](https://github.com/canonical/authorization-service/commit/317e5c636fc34a227462f6700357622c71bb4f0d))
* conform openfga env var names ([ac7ca06](https://github.com/canonical/authorization-service/commit/ac7ca06dc72eadbee69e328bb747e17875e959cb))
* **postgres:** drop raw SQL text from query and exec logs ([92f560d](https://github.com/canonical/authorization-service/commit/92f560d5fea48743b47c25d911b67ae0679f3964))
* properly quote db init script ([d2abbf8](https://github.com/canonical/authorization-service/commit/d2abbf8449fe774ae96eb66a1a1deff92dd27450))
* reorder codeql go setup and generate mocks before autobuild ([2528593](https://github.com/canonical/authorization-service/commit/25285930599c61569e09deea23634af820f8c13b))
* replace Chisel slices with full apt packages in rockcraft.yaml ([33447bf](https://github.com/canonical/authorization-service/commit/33447bf9f413e66278dee714421ed569b89aafef))
* replace Chisel slices with full apt packages in rockcraft.yaml ([#21](https://github.com/canonical/authorization-service/issues/21)) ([c6997c3](https://github.com/canonical/authorization-service/commit/c6997c37228c5a1d355a5158cf9d59c203b387c8))
* scope down additional permission for gh-publish job ([0d2fbed](https://github.com/canonical/authorization-service/commit/0d2fbed14baedbf01396594a56d36f3fcc6aab79))
* update the default ports ([066f19f](https://github.com/canonical/authorization-service/commit/066f19f1e0383888042fa2f87413035194826a2c))

## [0.2.0](https://github.com/canonical/authorization-service/compare/v0.1.0...v0.2.0) (2026-04-24)


### Features

* add `authz` command and `write-model` subcommand + dependecies added ([58152a8](https://github.com/canonical/authorization-service/commit/58152a81ebeb589223e2b656c03890de0c11af15))
* add ADRs ([e3aa511](https://github.com/canonical/authorization-service/commit/e3aa511792106c2857a0a31afbf15f3ea35b6415))
* add dev-setup for local development and istio mesh configuration for external authz ([b5bc4d9](https://github.com/canonical/authorization-service/commit/b5bc4d9aba372b69c8368d9d471e6de6a90ab9ce))
* add empty goose migrations ([f38c922](https://github.com/canonical/authorization-service/commit/f38c922ed91661d09f9a31832d3c9cf0d5fd7265))
* add envoy v3 interface for Istio external authorization ([56cfdad](https://github.com/canonical/authorization-service/commit/56cfdadffdada2ab3ec3b600494f4ba832e934f4))
* add exchangeSession invocation + tests ([e3b2346](https://github.com/canonical/authorization-service/commit/e3b234615828180eeeb936d4b6dc6a1da7fd67d6))
* add infrastructure for local deployment ([7115e0e](https://github.com/canonical/authorization-service/commit/7115e0e5bdc4e4264b462d86e3800cc09a4573b6))
* add initial migration for external authz implementation ([2da3046](https://github.com/canonical/authorization-service/commit/2da30469780b9a4931d56f3bc19e2af8bf256bc4))
* add JWK set URL config for External Authz Service ([a78a7f1](https://github.com/canonical/authorization-service/commit/a78a7f10c79cc2c81f3e719a8540ec637154ce3f))
* add migrate CLI + test ([474faeb](https://github.com/canonical/authorization-service/commit/474faebe5a623c5406997c0e4cd8c973e039189d))
* add new targets for sts client generation ([a1dc9d8](https://github.com/canonical/authorization-service/commit/a1dc9d8f83ba3da73e43f4660c7e2b65f27b5940))
* add OpenFGA client + new Resolver related interfaces ([ee134e5](https://github.com/canonical/authorization-service/commit/ee134e5d0a87a2fe9ec85ffd9d68693add81437a))
* add possibility of eager check for gRPC STS connection ([66a2e15](https://github.com/canonical/authorization-service/commit/66a2e15ed6a4442fec6ba637918a051fa9c2244d))
* add postgres DB client + noop + test ([55e1649](https://github.com/canonical/authorization-service/commit/55e164938bf5db2c5ba9a3698f8a08423030b67e))
* add Postgres integration in config and helper ([51f1601](https://github.com/canonical/authorization-service/commit/51f16010a58d033a684523e9e8ec8dab2c41ac51))
* add profiles to skaffold development + add local image tagging and pushing + add reference to dev-setup docs in DEVELOPMENT.md ([d66c877](https://github.com/canonical/authorization-service/commit/d66c87795d523cb90f41e2fedc8d19eb811f4551))
* add resolver related objects and rule repository ([1795ae5](https://github.com/canonical/authorization-service/commit/1795ae5429d4ed01cd3da82a1382496ed6ce0c67))
* add sts wrapper client ([440f92a](https://github.com/canonical/authorization-service/commit/440f92ae28a95949911d2aedb7284bb4dd750d00))
* add support for multiple capture group identifiers ([fa766b0](https://github.com/canonical/authorization-service/commit/fa766b0d13c4dab73fbba0c12829a7f979e81861))
* choose underlying implementation based on enabled status ([041ce74](https://github.com/canonical/authorization-service/commit/041ce747e294792b38fd85b1f7cca8fb25a3a7dc))
* implement external authz Check with OIDC verification of STS access token + tests ([babbcf8](https://github.com/canonical/authorization-service/commit/babbcf82997a5e984bbc3f7ead08095afd491d73))
* initial project structure and configuration ([d3196cf](https://github.com/canonical/authorization-service/commit/d3196cfc2c96fb6a7edab335114889dad6da28aa))
* specify algos used by STS for it's jwt verifier ([b9ec2a5](https://github.com/canonical/authorization-service/commit/b9ec2a5a55f5607a48f26289af396c4f0347da1f))


### Bug Fixes

* adapt tests ([5727ea6](https://github.com/canonical/authorization-service/commit/5727ea64fa88090dc1545d761d8be2b202b2b9de))
* add check cmd to test grpc behaviour in place of istio ([a46ac63](https://github.com/canonical/authorization-service/commit/a46ac6399f793c826aeec90ef1f8cc090f167c88))
* adjust version cmd ([ed0b746](https://github.com/canonical/authorization-service/commit/ed0b74688df0053a80986efecaa9c1671db06596))
* cve action when no issues are found while scheduled task runs ([48a6f98](https://github.com/canonical/authorization-service/commit/48a6f988537f2dce298ea9614459c03f62cf45ee))
* force header in check response ([ff92dda](https://github.com/canonical/authorization-service/commit/ff92dda4913d77a01abad911aab2270197f9f75a))
* mock generation ([2228498](https://github.com/canonical/authorization-service/commit/22284985a4edfa3571159dd3cdc0b44a4c9b4045))
* rockcraft build for CI ([de94794](https://github.com/canonical/authorization-service/commit/de947941746f8d31113b1e513e701b9772efe5dc))
* test data ([74af697](https://github.com/canonical/authorization-service/commit/74af6971a77294237f808273464507f229dbd8da))
* tests ([b245b19](https://github.com/canonical/authorization-service/commit/b245b19d1bb9b23548fc1ec28eaa9a72029855e5))
* typo ([b1b846f](https://github.com/canonical/authorization-service/commit/b1b846fab93e6e4a014c21d15625fb2927e3ede5))
* use proper context for graceful shutdown ([f187fe4](https://github.com/canonical/authorization-service/commit/f187fe4e53871a82e29bc4134fa0c6733cad04d4))
* wording + replace tabs with spaces ([75c3757](https://github.com/canonical/authorization-service/commit/75c37577f93f5e1ffc462f89d09c1b7f743b0d7c))
* workflows and temporarily prevent TIOBE checks from running until project is registered ([92f79ac](https://github.com/canonical/authorization-service/commit/92f79ace6583b6f53b7547e958c2b386849fcc2c))
