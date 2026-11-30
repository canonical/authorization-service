# First-Implementation Capture & AGENTS.md Guidance Review

## 1. Immutable First-Implementation Snapshot

Captured after completing tasks 1–8 and running the initial verification suite, before any post-capture corrective edits:

- **Location:** `<scratch>/issue120-first-impl/` (outside worktree, secret-free)
- **Branch:** `refactor/120-standardize-startup`
- **Base / HEAD:** `8b90571d980d17bf1f6940795a1c63ca79362e31`
- **Toolchain:** `go1.26.10 linux/amd64`, `golangci-lint 2.12.2`, `openspec 1.8.0`

### Snapshot Artifacts & SHA-256

| Artifact | SHA-256 | Initial Result |
| --- | --- | --- |
| `first-impl.diff` | `fa0ca6f028e79e45790bcea26db4ba64e0e0251429799c95c0677b5f181705c1` | Full binary diff vs `origin/main` |
| `tracked-source.tar.gz` | `a8f3a28b3ff84cb0f8be05b87a63a179a1282223` | Existing tracked files |
| `new-files.tar.gz` | `9171ea9e8b455072bb02de19bc9f7b963f9ce1f7a43c90269d23635405f58396` | New `.go` and OpenSpec files |
| `openspec-validate.txt` | `9b8c02d1c37136021caad1ade7114f8c76d79b6ac9dcd91bfe15e5b25d489a6e` | Exit 0 (8 passed, 0 failed) |
| `make-mocks.txt` | `1fdbc78884a8b5aeb05a67700dc253b74058daf9f12fc8a747ea588edb19ec11` | Exit 0 |
| `make-build.txt` | `b6ae411a4da4632822fe7ac1bd146d0f29d71842a247af86ba9175a054ad3879` | Exit 0 |
| `go-vet.txt` | `e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855` | Exit 0 |
| `make-test.txt` | `32bc14346b2a60f456dbce3c086edf2fc76e81a371c0583` | Exit 0 (all packages `-short -race`) |
| `make-test-int.txt` | `971a8c9a6044b3adf11bec163cf23df5d70c6f7033afd2f23a6e3a7f4ba9b988` | Exit 0 (all 6 integration packages `-race`) |
| `golangci-lint-new.txt` | `e92606b0bf483111dff0a120c315ea165821348f31365020e2468a0059095c47` | Exit 0 (0 new issues vs `origin/main`) |
| `golangci-lint-full.txt` | `6c7f139f34b558c8d692eacc0b10cb4dc4c0875357a0218b95cff941f6015866` | Exit 1 (9 remaining pre-existing `staticcheck` issues; reduced from 24 on `origin/main`) |

---

## 2. Comparison Against Original PR #109 Review Findings

| Finding | Recurred? | Evidence in Captured Snapshot |
| --- | --- | --- |
| [r4283441885: Terminology distinction (`Component` vs `Integrations`)](https://github.com/canonical/authorization-service/pull/109#discussion_r4283441885) | **Did not recur** | `config/specs.go` keeps `Component` strictly for validation profiles (`ComponentShutdown`, `ComponentServiceRegistry`, `ComponentKafkaAdmin`) and `config/helper.go` keeps `Integrations` for initialized clients. `activeComponents` and `HasComponent` remain the single selection mechanism. |
| [r4283622241: Standard-library membership (`slices.Contains`)](https://github.com/canonical/authorization-service/pull/109#discussion_r4283622241) | **Did not recur** | `config/specs.go` uses `slices.Contains` and `slices.ContainsFunc`; `cmd/runner.go` uses `slices.Clone`, `slices.Sort`, and `slices.Backward`; `internal/service/authz/external.go` uses `http.Request.Cookie` and `strings.Cut`; `internal/model/permissions/work.go` uses `strings.Cut`. |
| [r4283769310: Split regex caches (package-level + struct-owned)](https://github.com/canonical/authorization-service/pull/109#discussion_r4283769310) | **Did not recur** | `internal/service/rules/regex_cache.go` + `resolver.go` own a single `regexCache` on `RuleMatcher`, shared by `Match` and `ExtractMatches` via `RuleMatcherInterface`. Zero package-level caches exist (`grep` verified); `TestRuleMatcher_SingleSharedConcurrentCache` and `TestResourceMapper_Map_ConcurrentSharesMatcherCache` verify one compile per pattern under `-race`. |
| [r4284013533: `serve` omitted `ComponentExtAuthz`](https://github.com/canonical/authorization-service/pull/109#discussion_r4284013533) | **Did not recur** | `cmd/serve.go` requests `ComponentExtAuthz` in `LoadConfigFor`; `config/helper.go` derives `JWKSetURL()` when `ComponentExtAuthz` is active (verified by `TestServe_ScopedConfigIgnoresKafkaAndHonorsCancelledContext`). |
| [r4284029627: `authz check` omitted `ComponentExtAuthz`](https://github.com/canonical/authorization-service/pull/109#discussion_r4284029627) | **Did not recur** | `cmd/authz/check.go` requests `ComponentExtAuthz` and `ComponentShutdown` in `LoadConfigFor`, preserving `JWKSetURL()` derivation. |
| [r4284169509: Duplicated and unescaped `DSN()`](https://github.com/canonical/authorization-service/pull/109#discussion_r4284169509) | **Did not recur** | `config/specs.go` provides `PostgresConfig.ToClientConfig()`; `internal/integration/postgres/client.go` holds the sole `(*Config).DSN()` with libpq single-quote/backslash escaping. Verified by `TestConfig_DSN_RoundTrip`, `TestResolveMigrateDSN`, and `TestPostgresStartup_SpecialCharactersAndTimeout` against testcontainers PostgreSQL. |

---

## 3. New Gaps Observed & Resolved During Implementation

1. **Typed-nil interface panic in `CleanupIntegrations`:** Assigning `integrations.Postgres, err = postgres.NewClient(...)` directly into `postgres.DBClientInterface` stored a typed-nil `*postgres.Client` when `NewClient` returned an error, causing `CleanupIntegrations` to panic on `i.Postgres.Close()`. Caught by `TestInitializeIntegrations_CancelledContextFailsPostgresQuickly` and fixed by assigning to concrete locals before interface assignment and making `(*postgres.Client).Close()` nil-safe.
2. **Duplicate constructor drift (`NewClient` vs `NewClientWithContext`):** Subagent task 1.4 initially added a second `valkey.NewClientWithContext` alongside `valkey.NewClient` to avoid touching callers. Caught during integration audit and unified to a single `valkey.NewClient(ctx, cfg, logger)`.
3. **Weak timing bound in sabotage check:** `TestLifecycle_BlockingStopAndCleanupShareOneBudget` initially asserted `< 500ms` with a `100ms` budget, which passed even when cleanup received a fresh timeout (`~200ms < 500ms`). Tightened to `120ms` budget / `< 200ms` assertion and verified the sabotage mutation fails (`240ms >= 200ms`).
4. **Cobra `cmd.Context() == nil` in direct unit test calls:** Calling `runListen(listenCmd, nil)` directly in tests leaves `cmd.Context()` nil, panicking in `context.WithTimeout`. Fixed across all `cmd/` and `cmd/authz/` handlers via `cmp.Or(cmd.Context(), context.Background())`.
5. **Direct `WriteAuthorizationModel` helper without `ApiKey`:** `ComponentOpenFGAModelWriter` enforces `ApiKey` `validate:"required"`, which broke `TestWriteAuthorizationModel_WithoutApiKey` when `WriteAuthorizationModel` ran full validation. Added `Config.ScopeForModelWriter(storeID)` to isolate `ComponentOpenFGAModelWriter` without breaking no-key helper tests.
6. **Obsolete #109 items confirmed:** Current `main` already used `Config.activeComponents`/`HasComponent` (from #117), a narrow `RuleRepository`, protobuf `PermissionUpdateEnvelope` payloads (no `ToJSON`/`json.Valid`), and had no `Processor.Close`/`Start`/`Stop` or `migrate --source-url`.

---

## 4. Post-Rebase & OpenCode Review Fixes

1. **REST gateway force-close fallback (`server/rest/gateway.go`):** `(*Gateway).Shutdown` now calls `g.server.Close()` when `g.server.Shutdown(ctx)` fails or times out, verified by `TestGateway_Shutdown_ForcesCloseOnExpiredContext`.
2. **Single shutdown budget in `authz check` (`cmd/authz/check.go`):** Consolidated integration cleanup and `tracerShutdown` into one deferred closure sharing a single `cfg.Server.GracefulShutdownTimeout` deadline.
3. **Sub-second `ConnectTimeout` in `migrate` (`cmd/migrate.go`):** Returned `ConnectTimeout` alongside the DSN from `resolveMigrateDSN` so sub-second timeouts are preserved instead of falling back to `10s`.
4. **OpenFGA `http.DefaultClient` isolation (`config/helper.go`):** Copied `*openfgaClient.GetConfig().HTTPClient` before setting `Timeout`, verified by `TestInitializeIntegrations_AppliesOpenFGATimeout` asserting `http.DefaultClient` is untouched.
5. **Interrupted one-shot `reaper` exit status (`cmd/runner.go`, `cmd/reaper.go`):** Added `oneShot` flag on `component` so cancellation of a one-shot run returns `context.Canceled` rather than `nil`, verified by `TestLifecycle_OneShotInterruptedReturnsError`.
6. **Reserved cleanup budget on forced server stop (`cmd/runner.go`):** Bounded server `stop` hooks to `4/5` of `shutdownTimeout` so `cleanups.run(shutdownCtx)` receives a live context after a forced gRPC stop, verified by `TestLifecycle_CleanupRunsWithLiveContextAfterForcedGRPCStop`.
7. **Skip-rollback & error-unwrapping hygiene (`internal/service/rules/seeder.go`, `internal/integration/{postgres,valkey}/client.go`, `cmd/migrate.go`):** Used `context.WithoutCancel(ctx)` for skip-path rollback, preserved `Unwrap()` in `SanitizeError`/`sanitizeError`, and surfaced redacted parse errors in `migrate`.

---

## 5. `AGENTS.md` Guidance Updates

`AGENTS.md` §2.1–2.11 prevented all six original PR #109 review mistakes from recurring. Three small, high-signal additions were identified during implementation, and §2.4/§2.5/§2.8/§2.12 were updated in `AGENTS.md` alongside this PR:

1. **Typed-nil interface cleanup guard (§2.7 / §2.8):** Assign concrete client pointers to local variables before storing them in interface fields on structs with cleanup methods, and make `Close()` nil-receiver safe.
2. **Cobra command context fallback (§2.8):** Always normalize `cmd.Context()` with `cmp.Or(cmd.Context(), context.Background())` so direct `RunE` unit tests cannot pass a nil parent context into `context.WithTimeout`.
3. **Avoid duplicate `WithContext` wrappers (§2.1):** Update existing constructors in place to accept `ctx context.Context` rather than keeping both `NewX` and `NewXWithContext`.
