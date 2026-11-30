## Context

See [proposal.md](proposal.md) for motivation and the [configuration](specs/command-config-validation/spec.md) and [health/lifecycle](specs/component-health-checks/spec.md) deltas for observable behavior.

Implementation starts on `refactor/120-standardize-startup` from freshly fetched `origin/main`, containing both prerequisite merges: [PR #119: AGENTS.md conventions](https://github.com/canonical/authorization-service/pull/119) and [PR #117: listener ingestion modes](https://github.com/canonical/authorization-service/pull/117). No #109 code is copied or cherry-picked.

Current-code findings:

- `config/specs.go` already records `activeComponents` in `ValidateComponents`; `config/helper.go` uses `HasComponent`. Recreating #109's separate runtime component list would reintroduce two sources of truth.
- `HasComponent` treats an unvalidated configuration as selecting every non-nil section. Command entrypoints use `LoadConfigFor`, but direct helpers must not accidentally initialize a full unvalidated configuration.
- `ComponentListener` validates Kafka in platform/hybrid and JWKS in standalone/hybrid. `topics list` and `topics ensure` currently reuse this profile even though they do not ingest requests.
- `worker` and `listen` own independent health and metrics servers. Listener also owns a gRPC ingestion server in standalone/hybrid mode. `reaper` is one-shot, not a daemon.
- Runtime-error returns in `serve`, `worker`, `listen`, and `reaper` skip telemetry cleanup. `authz check` discards its shutdown hook, uses a background execution context, logs its Cookie header, and uses an unsafe response type assertion.
- PostgreSQL uses raw keyword/value interpolation and an inverted custom-timeout condition. STS connection creation and readiness polling are in `config/specs.go`. OpenFGA runtime wiring does not apply the configured HTTP timeout that model writing already applies.
- `RuleMatcher.Match` and `extractRegexMatches` independently compile route patterns. `RuleSeeder` depends on a concrete repository. The current `RuleRepository` already contains only `FindCandidates`.
- No permission-work `ToJSON` or `json.Valid` exists in current `internal/`; work payloads are protobuf bytes. No processor lifecycle method from #109 remains. These issue items require evidence, not invented replacements.

## Goals / Non-Goals

**Goals:** explicit dependency and cleanup ownership, one validated configuration selection, one shared pattern cache per rule pipeline, bounded process supervision, unchanged authorization decisions and ingestion behavior, and a reproducible first-implementation guidance evaluation.

**Non-Goals:** no new external dependency, schema, index, migration, SQL policy, protobuf, authorization model, or metric-name changes. Do not turn one-shot reaper into a loop, expose new short-lived health endpoints, remove supported flags, or broaden Valkey SDK cleanup beyond verified task needs.

## Decisions

### 1. Retain one configuration selection and distinguish integrations

Retain `Config.activeComponents` and `HasComponent` rather than adding another variadic selection to `InitializeIntegrations`. `Component` names a validation profile/configuration concern; `Integrations` owns initialized external clients. Use a single command selection for validation, runtime wiring, and derived settings.

Add focused validation profiles for shared concerns: a proposed `ComponentServiceRegistry` validates only existing `ListenerConfig` registry strategy/slugs, and a proposed `ComponentShutdown` validates only `Server.GracefulShutdownTimeout`. These are internal profiles, not new configuration keys. Listener continues to validate its complete mode-dependent contract; topic commands must not validate unrelated listener mode, JWKS, or consumer-group settings merely to list registry names. Kafka administration uses a proposed `ComponentKafkaAdmin` profile validating brokers and topic creation settings, without requiring the consumer group; `ComponentKafka` retains consumer validation.

Require positive timeouts for the requested shutdown and backend settings. Preserve the existing ten-second PostgreSQL client fallback for direct client-layer zero-value callers; reject non-positive values supplied through validated command configuration. An explicit migration DSN without a positive timeout uses that same ten-second fallback. Retain all Viper keys, bindings, defaults, and precedence. Remove unused `envconfig` and `default` tags; do not remove live `ValkeyConfig.Password` or invent absent migration fields.

Treat unvalidated/full-config behavior as an explicit compatibility path, not a scoped command API: retain it only for existing callers that need it, and ensure direct model-writing helpers scope a copied configuration before initialization. A successfully validated empty selection must not silently mean all integrations. Failed validation must not publish a partially validated selection. Add tests distinguishing scoped empty, full, failed, and direct-helper paths.

| Command | Validation concerns | External dependencies and derived settings | Process surfaces |
| --- | --- | --- | --- |
| `serve` | Server, ExtAuthz, OpenFGA runtime, Valkey, STS, Postgres, Logging, Telemetry, Metrics | Postgres, OpenFGA, STS, optional Valkey/no-op, JWKS and multitenancy | Existing gRPC, REST health, optional metrics |
| `listen platform` | Server, Listener, Postgres, Logging, Telemetry, Metrics; Listener validates Kafka | Postgres, registry, Kafka administration unless `--no-topics`, Kafka consumer; no STS/OpenFGA/Valkey | Health, optional metrics, Kafka loop and statistics |
| `listen standalone` | Server, Listener, Postgres, Logging, Telemetry, Metrics; Listener validates JWKS | Postgres, registry, JWKS verifier; no Kafka/STS/OpenFGA/Valkey | Health, optional metrics, gRPC ingestion |
| `listen hybrid` | Server, Listener, Postgres, Logging, Telemetry, Metrics; Listener validates Kafka and JWKS | Union of platform and standalone dependencies | Health, optional metrics, both ingestion paths |
| `worker` | Server, Worker, OpenFGA runtime, Postgres, Logging, Telemetry, Metrics | Postgres and OpenFGA only | Health, optional metrics, worker and optional reaper loop |
| `reaper` | Postgres, Worker, Logging, Telemetry, Shutdown | Postgres only | One reclamation operation; no HTTP servers |
| Database-writing `seed` | Postgres, Logging, Telemetry, Shutdown | Postgres only | One-shot; no HTTP servers |
| `seed validate` / `seed --dry-run` | Existing offline rule validation | None | Existing output only |
| `migrate`, explicit DSN | DSN syntax and effective connection timeout | One PostgreSQL pool for Goose | Existing migration output |
| `migrate`, fallback | Postgres only | One PostgreSQL pool for Goose | Existing migration output |
| `topics ensure` / `ensure-topics` | Registry, Kafka administration, Logging, Telemetry | Kafka administration only; no consumer group join | Existing output; no telemetry exporter currently initialized |
| `topics list` / `list-topics` | Registry only | None | Existing topic list |
| `authz check` | Postgres, OpenFGA runtime, Valkey, STS, ExtAuthz, Logging, Telemetry, Shutdown | Same authorization clients/derived settings as today; no Kafka | One-shot diagnostic; no HTTP servers |
| `authz write-model` | OpenFGA model writer, Logging, Telemetry | OpenFGA model writer only | Existing model-writing output |
| `version`, help, completion | None | None | Existing output |

Alternative: separate component arguments to validation and initialization. Rejected because #109 missed ExtAuthz in two runtime lists. Alternative: remove global defaults. Rejected because defaults are configuration policy, not runtime permission to dial.

### 2. Client construction, timeouts, and ownership

Add `PostgresConfig.ToClientConfig()` and keep the sole `DSN()` implementation on `internal/integration/postgres.Config`. Use properly quoted/escaped keyword values to preserve Unix-socket host support as well as spaces, quotes, and backslashes. Test by round-tripping through the actual pgx parser, not comparing string formatting only. Apply exact duration precision to `ConnConfig.ConnectTimeout` after parsing; avoid truncating subsecond timeouts to zero. Use one startup timeout covering pool construction and the initial ping, derived from the parent context.

Migration uses the same client-layer connection construction for fallback but keeps its own single pool and `database/sql` adapter for Goose; do not initialize a second integration pool. Explicit DSN handling honors pgx parsing and a positive parsed timeout, otherwise the ten-second default. Preserve operation arguments and context propagation beyond startup.

Move STS dialing, TLS credentials, and readiness handling into `internal/integration/sts`, with a plain proposed client-layer `Config` and config conversion. Preserve eager/lazy connection behavior; readiness checks use the parent context and configured timeout, and failure closes the connection. Do not retain config-layer readiness polling merely to avoid updating tests.

Set the OpenFGA HTTP client's configured timeout in the canonical wiring path for both runtime and model-writing clients. Keep SDK interface/disabled-backend behavior; there is no custom OpenFGA implementation to replace the live SDK. Audit Valkey initialization and Kafka administration network calls for bounded contexts and parent cancellation while keeping existing request and retry policies.

`Integrations` owns the STS connection, Postgres pool, Valkey client, and optional Kafka consumer. On partial initialization failure, clean up acquired resources and preserve the originating error. Callers transfer successful ownership to command cleanup exactly once. Consumer initialization stays separate to prevent non-listening commands joining Kafka groups; mode and validated selection must both authorize it, and duplicate initialization must not leak a replaced consumer. Registry/JWKS settings are initialized consistently with the validated listener mode or ExtAuthz profile.

Alternative: duplicate DSN helpers in config and integrations. Rejected: the review identified both repetition and broken escaping. Alternative: logging raw configuration on failures. Rejected: DSNs and client errors can contain credentials; errors and logs must be checked with secret sentinel tests.

### 3. Share supervision, not command behavior

Create a proposed `cmd/runner.go` with named run functions, optional graceful/force-stop hooks, and explicit support for one-shot completion. It supervises parent cancellation and `signal.NotifyContext` for SIGINT/SIGTERM, using buffered result reporting so an exiting routine cannot block after the supervisor returns. Call the signal cleanup function. `worker`, `listen`, and `reaper` use it; `serve` uses the same supervision primitives to fix sibling-failure cleanup without replacing REST health with a second health server.

Separate health and metrics remain explicit command-owned servers. Health is enabled only for worker/listener; metrics only where already supported and enabled. Preserve `--no-reaper`, `--no-topics`, ingestion mode selection, Kafka stats cancellation, and gRPC registration. Reaper's first successful completion ends the process; daemon routine completion cancels sibling routines rather than leaving an idle process.

```mermaid
flowchart TD
    Parent[Parent context or termination signal] --> Cancel[Cancel runtime context]
    Failure[Named component exit] --> Cancel
    Cancel --> Deadline[Create one shutdown deadline]
    Deadline --> Servers[Graceful server hooks in parallel]
    Deadline --> Drain[Wait for component completion]
    Servers --> Force[Force stop HTTP or gRPC at deadline]
    Drain --> Clients[Close clients after cooperative users exit]
    Clients --> Telemetry[Attempt telemetry shutdown once]
    Force --> Result[Return component and shutdown errors]
    Telemetry --> Result
```

One positive `Server.GracefulShutdownTimeout` budget covers the entire stop path, not one full timeout per resource. Use a cancellation-independent context carrying the same remaining deadline for all cleanup hooks. Graceful gRPC shutdown needs a force-stop fallback; HTTP shutdown needs a close fallback. Preserve originating failures with `errors.Join` or equivalent wrapping. Expected server-closed errors during intentional shutdown are not component failures.

Install telemetry cleanup immediately after successful telemetry setup, including before client construction, seed-file discovery, and other early returns. Coordinate ownership with the runner so hooks run once, not in both a defer and the runner. `authz check` and other short-lived commands can use bounded cleanup directly without importing `cmd` from `cmd/authz` or starting servers. Cleanup must still be attempted with the remaining deadline after draining failures; expiration is an explicit failure, not permission to create a fresh timeout.

Go cannot forcibly kill an arbitrary goroutine or a context-free `Close`. Cooperative routines must be tested to drain fully. For a non-cooperative routine or cleanup hook, stop waiting at the deadline, report its identity, force-stop resources that support it, and return a shutdown error; do not claim that routine was drained. Test harnesses release deliberately blocked routines afterwards to avoid leaking test goroutines.

Alternative: one blanket daemon helper enabling health/metrics for every command. Rejected: reaper is one-shot and short-lived commands have no health endpoints. Alternative: unbounded channel draining or `GracefulStop`. Rejected: stalled work can hang termination. Standard-library supervision avoids a new dependency.

### 4. CLI input and response behavior

Dan confirmed the following choices during planning:

- `authz check --token` takes a raw non-empty token, sets `Authorization: Bearer <token>`, and retains `--cookie` as a raw Cookie-header value. Require at least one non-whitespace credential before loading clients; preserve the supplied non-empty header value rather than rewriting cookies. Allow both headers with no precedence so a session cookie plus token exercises the existing HTTP 400 denial. Document raw-token input rather than silently interpreting a preformatted Authorization header.
- Explicit `migrate --dsn`, including an explicitly empty value, wins selection. Use flag presence, not merely a non-empty string. Empty/whitespace or syntactically invalid explicit DSNs fail without configuration fallback. Only omission loads PostgreSQL configuration, preserving existing Viper precedence. Do not add a DSN environment variable or remove another flag.

Use type switches/checked assertions for check responses, preserving normal allow/deny presentation and safely handling nil/unexpected responses. Never log input cookies/tokens or returned Authorization credentials. Redact credential-bearing response headers in human diagnostic output while retaining non-sensitive headers and status information; document this security correction.

`--source-url` is absent on current main. There is no obsolete migration flag to remove. No other removals are justified by the old proposal's claim of unchanged CLI names while adding/removing flags.

Alternative: token wins when both are present. Rejected by Dan and inconsistent with testing the existing conflict flow. Alternative: invalid explicit DSN silently falls back. Rejected by Dan because it can target an unintended database.

### 5. One struct-owned route-pattern cache

`RuleMatcher` owns one proposed `RegexCache` instance created by `NewRuleMatcher`. `ResourceMapper` receives that same matcher through its existing constructor and delegates named capture extraction to a new matcher method. Add that method to the consumer-owned `RuleMatcherInterface` while retaining its existing `Match` signature and all external authorization interfaces. Matching and extraction therefore share the identical cache through constructor-owned state, without a second `ResourceMapper` or package-global cache. Update and regenerate affected mocks.

A mutex-protected map holds compiled patterns and compilation errors. Guard first compilation under an exclusive lock with a second lookup, so simultaneous cold callers compile a pattern exactly once. A plain `sync.Map.LoadOrStore` after compilation would retain one result but still compile several times. Wrap cached errors at each existing call site to preserve matcher and extraction error context. Invalid patterns remain errors rather than becoming silent non-matches.

Keep candidates in their existing repository order and return the first matching rule; preserve tuple order, named captures, static/dynamic IDs, no-match/nil-group behavior, and tenant checks. Concurrent tests must exercise matching and extraction in the same pipeline with an instrumented compile count and assert separate service pipelines are isolated. Benchmark repeated mapping without turning timing thresholds into acceptance gates.

Only repository-returned route patterns enter this cache. Its lifetime is the service instance; revised rules may leave old entries until restart. No unbounded cache keyed by raw request paths and no package-level default cache. Avoid speculative eviction policy or unrelated fixed-placeholder regex optimization.

Alternative: separate matcher and extraction caches. Rejected explicitly in Dan's review. Alternative: return captures from `Match`. Viable internally but rejected for this plan because delegating extraction to the same matcher preserves existing match and error boundaries. The additive extraction method requires mock regeneration but no new state owner.

### 6. Domain helpers, seeding, metrics, and verified cleanup

Put `CountSegments` in `internal/model/rules` and use it from path compilation and candidate lookup; preserve repeated/trailing slash semantics. Reuse `permissions.ParseSubject` from ingestion validation and repository bookkeeping using `strings.Cut`, retaining the distinction between no relation and an explicitly empty relation. Do not make parsing silently perform validation or change existing validator errors.

Define proposed `RuleSeedRepository` in `internal/service/rules/interfaces.go` with only `GetCurrentRevision`, `UpsertFederatedService`, and `ReplaceServiceRules`, preserving current `pgx.Tx` ownership in `RuleSeeder`. Put the concrete compile-time assertion at the consumer layer to avoid a repository-to-service import. Do not add seeding methods to the already-narrow `RuleRepository`.

Use UUIDv7 for newly inserted seeding service/rule/tuple IDs, handling generator errors. Do not rewrite existing IDs. Observe query duration/error through existing repository `Metrics.ObserveQuery` and existing metric names, using bounded operation labels `get_current_revision`, `upsert_federated_service`, and `replace_service_rules`. No-row revision lookups remain successful misses; wrapped errors must be observed correctly on every early return. Keep SQL, atomic transactions, revision comparisons, and route ordering unchanged.

Remove only verified-unused OpenFGA `client.go` stubs, permission `NoopService`, Postgres pagination helpers and their implementation-only tests, unused `Processor.now`, and unused `FormatSubject` if the implementation-time usage sweep still confirms no caller. Retain active OpenFGA interfaces, Valkey/Kafka no-ops, repository/service metric no-ops, and live lifecycle methods. Do not narrow every Valkey SDK method or change permission registration UUIDs merely because an audit suggests further cleanup.

Permission-work JSON validation removal is already obsolete on current main: record the no-op finding and run protobuf serialization/ingestion/worker regressions instead of adding a new JSON serializer. If implementation-time history or usage inspection finds an actual redundant check, preserve its error/serialization behavior and document that deviation before removal.

Alternative: define seeding interfaces in repositories. Rejected: consumers own the dependency and repositories must not import services. Alternative: broad cleanup of adjacent SDK APIs. Rejected as unrelated risk.

### 7. Context logging and duplicate-safe correlation

Enhance `internal/logging/trace_handler.go` so a non-empty contextual request ID is added only when no corresponding explicitly supplied attribute exists. Track immutable attributes from `WithAttrs` and group scope as well as record attributes; `WithGroup("")`, nested groups, and bound attributes must not lose suppression state or suppress an unrelated key in another group. Retain existing trace/span correlation and forward the original context to the underlying handler.

Convert logging calls throughout the touched commands, config, integrations, services, and REST wiring to `*Context` when a context is in scope; thread context through helpers when necessary without introducing arbitrary background contexts. Remove credential logging from check/STS wrappers, and validate sentinel tokens/cookies/passwords are absent from logs and error output. Keep `correlation_id` for ingested messages distinct from `request_id`; do not replace it with an empty request identifier or add IDs as metric labels.

Replace manual cookie splitting with `http.Request.Cookie` or equivalent standard-library tolerant cookie parsing. Characterize spaces, quoting, embedded equals signs, repeated cookie names, malformed unrelated cookies, absent session cookies, and conflicting credentials before replacement. Preserve first-valid-session selection and existing allow/deny semantics. Centralize query stripping once using `strings.Cut`, retaining encoded slashes, malformed query values, trailing slashes, and the raw path; `url.Parse` decoding is deliberately avoided because it changes rule inputs.

Alternative: inspect only record attributes for request IDs. Rejected: `logger.With` binds attributes outside the record. Alternative: strict parsing that rejects an otherwise valid session when an unrelated cookie is malformed. Rejected as an authorization regression.

### 8. Capture first implementation, then evaluate the guidance

After all implementation tasks and initial verification attempts, but before corrective review edits, create an immutable first-implementation snapshot outside the worktree: a tracked-source archive, full binary-capable diff from the recorded base, relevant new files, and verification outputs with SHA-256 hashes. Do not include `.env`, credential files, generated ignored mocks, binaries, or coverage output. Record exact base/HEAD, branch, and tool versions. No commit or push is authorized merely to obtain the snapshot.

Then compare against every original Dan review request in [#109](https://github.com/canonical/authorization-service/pull/109), including replies and review bodies. Record recurrence, non-recurrence, or not-applicable with source/test evidence in a proposed `review-comparison.md` in this change. A failing review finding does not alter the captured version. Correct defects afterwards, link the correction to the first-version finding, and propose targeted instruction changes where evidence shows a gap. Do not edit `AGENTS.md` before this experiment or claim guidance success from planning alone.

| Original review finding | Evidence to inspect in the first implementation |
| --- | --- |
| [Terminology distinction, r4283441885](https://github.com/canonical/authorization-service/pull/109#discussion_r4283441885) | Component/config concerns remain distinct from integrations; include Barco's clarification |
| [Standard-library membership, r4283622241](https://github.com/canonical/authorization-service/pull/109#discussion_r4283622241) | No recreated nested membership loops; single config selection retained |
| [Split regex caches, r4283769310](https://github.com/canonical/authorization-service/pull/109#discussion_r4283769310) | One explicitly shared instance, cold concurrent compile-count and mapping tests |
| [Serve ExtAuthz omission, r4284013533](https://github.com/canonical/authorization-service/pull/109#discussion_r4284013533) | Serve selection and derived JWKS tests; reconcile #117 validation reply |
| [Check ExtAuthz omission, r4284029627](https://github.com/canonical/authorization-service/pull/109#discussion_r4284029627) | Check selection and derived JWKS tests |
| [Duplicated/unsafe DSN, r4284169509](https://github.com/canonical/authorization-service/pull/109#discussion_r4284169509) | One client-layer builder, conversion, pgx round-trip and migration tests; include Barco's scope clarification |

Review also checks new gaps: mode-dependent topic validation, preservation of worker/listener health, one-shot reaper, total shutdown budget, bound/grouped log attributes, secret output, and obsolete issue assumptions. These are not retroactively counted as original review mistakes.

## Risks / Trade-offs

- **[Shutdown routines ignore cancellation]** → deadline-limited supervision reports blocked work; force-stop supported servers and never claim universal goroutine termination.
- **[Client cleanup can block]** → bounded waiting and explicit cleanup failure reporting; cooperative completion tests and no fresh per-client timeout.
- **[Scope already changed on main]** → preserve #117's single selection and modes; prove command matrices with defaults populated and instrumented constructors/local endpoints.
- **[Accidental authorization drift]** → retain raw paths, order, captures, credential conflicts, tenant decisions, and cookie behavior using existing unit and Envoy/OpenFGA integration suites.
- **[Registry validation split widens topic behavior]** → explicitly document that listing/administration no longer require ingestion-only credentials; preserve actual topic naming and aliases.
- **[Cache memory tracks historical patterns]** → service-instance lifetime, repository-only keys, no dynamic-path keys; document restart resets.
- **[Full lint already fails]** → keep failures visible and require zero new issues against fresh main per `AGENTS.md`; this does not waive vet/tests.

## Migration Plan

No database or model migration. Complete regression testing, snapshot/review/corrections, documentation, and the repository's full verification suite. Archive this change with the OpenSpec CLI only after implementation tasks are complete. The checked workflow enforces no active changes or unchecked tasks before merge; do not archive planning-only artifacts to bypass it. Delta Purpose sections are required by repo rules but ignored for existing capabilities by the archive CLI; preserve or reconcile the main Purpose text after archive and revalidate.

Roll out the same binary/entrypoints with existing configuration. Operators may opt into `authz check --token` and omitted-DSN migrations. No flag/environment removal is planned. Rollback restores the prior binary without schema rollback.

## Baseline Verification

On unchanged production code after branching, `openspec validate --all` passed all six existing specs. `make mocks`, `make build`, `go vet ./...`, `make test`, and Docker-backed `make test-int` passed. Unit results may use Go's cache; rerun modified regressions uncached during implementation. The integration suite emitted testcontainers reaper-handshake warnings but exited successfully.

Full `golangci-lint run` reported 24 existing diagnostics: six errcheck, one ineffassign, and seventeen staticcheck. `golangci-lint run --new-from-rev=origin/main` reported zero issues. This is baseline evidence, not evidence that the future implementation passes. Go 1.26.10 is available via `/usr/local/go/bin`; the initial shell did not include that location on PATH.
