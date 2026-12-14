# Design

## Context

See `proposal.md` for motivation (`#145` / `IAM-2498`). Today `cmd/serve.go` exposes `PermissionsService` and `envoy.service.auth.v3.Authorization` (`ExternalAuthzService`) on the gRPC server (`:9091`), and `server/grpc/server.go:92-94` only registers gRPC server reflection when `cfg.Development` is `true`. `internal/integration/openfga/interfaces.go` already exposes `OpenFGAClientInterface.BatchCheck`, which accepts `[]client.ClientBatchCheckItem` with `User`, `Relation`, `Object`, `CorrelationId`, `ContextualTuples`, and `Context`.

## Goals / Non-Goals

**Goals:**
- Provide a raw gRPC-only `AuthorizationCheckService/BatchCheck` RPC backed by OpenFGA's server-side `BatchCheck`.
- Enforce OpenFGA's hard batch size cap (`50`) and per-check contextual tuple cap (`100`) before issuing any backend call.
- Return ordered positional results (`results[i]` corresponds to `checks[i]`) with per-item error isolation.
- Enable gRPC server reflection unconditionally in `server/grpc/server.go`.
- Keep `envoy.service.auth.v3.Authorization` completely untouched.

**Non-Goals:**
- REST gateway transcoding for `BatchCheck`.
- STS JWT verification, caller-subject binding, or M2M allow-lists (Phase 1 relies on private-network isolation).
- Rate limiting or concurrency bulkheads (in-process or Valkey-backed); deferred to a subsequent change.
- Database schema changes (`migrations/`).

## Architecture & Data Flow

```mermaid
flowchart LR
    CALLER["Internal Backend / Portal BFF"] -->|"gRPC :9091 (BatchCheck, 1..50 items)"| SVC["BatchCheckService (internal/service/authz)"]
    SVC -->|"1. Validate syntax, bounds, dedup contextuals"| VAL["Request Validator"]
    VAL -->|"2. Map index -> correlation_id '0'..'N-1' + Struct -> map"| FGA["OpenFGA BatchCheck (with timeout)"]
    FGA -->|"3. Unordered map[correlation_id]Result"| SVC
    SVC -->|"4. Reassemble positional results[0..N-1]"| CALLER
```

## Decisions

### 1. New Service `AuthorizationCheckService` in `api/proto/v1/check.proto`
- **Choice:** Define `service AuthorizationCheckService { rpc BatchCheck(BatchCheckRequest) returns (BatchCheckResponse); }` in `api/proto/v1/check.proto` (`package authorization.service.api.v1`, `option go_package = "github.com/canonical/authorization-service/api/v1;messagesv1";`) with no `google.api.http` annotations.
- **Rationale:** Keeps the Envoy `envoy.service.auth.v3.Authorization` contract untouched, avoids overloading `PermissionsService` (which manages cached permission metadata), and keeps `BatchCheck` strictly gRPC-only.
- **Alternatives considered:**
  - *Adding `BatchCheck` to `PermissionsService`*: Rejected because `PermissionsService` is backed by Valkey metadata caching and has different dependencies and semantics.
  - *Exposing over `grpc-gateway` REST*: Rejected for Phase 1 because this raw endpoint has no user-token subject binding and must stay on the private network. Note: `buf.gen.yaml` sets `generate_unbound_methods=true`, so `make protogen` will emit `check.pb.gw.go`, but `server/rest/gateway.go` does not register it so REST returns `404`.

### 2. Positional Response with Internal Correlation IDs (Option 1B)
- **Choice:** `BatchCheckRequest` carries `repeated BatchCheckItem checks = 1` (each with `user`, `relation`, `object`, `repeated TupleKey contextual_tuples`, and `google.protobuf.Struct context`). `BatchCheckResponse` returns `repeated BatchCheckSingleResult results = 1` (`bool allowed`, `string error`) in the exact order of `request.checks`. Internally, the service assigns `"0"`, `"1"`, ..., `strconv.Itoa(i)` as OpenFGA `CorrelationId`s and reassembles `results[i]` from the response map.
- **Rationale:** Callers filtering paginated lists zip `items[i]` with `results[i]` directly, and callers never hit OpenFGA's `^[a-zA-Z0-9_-]{1,36}$` or duplicate `correlation_id` validation errors.
- **Alternatives considered:**
  - *Caller-supplied `correlation_id` + `map<string, BatchCheckSingleResult>`*: Rejected for v1 to keep the wire contract minimal; an optional `correlation_id` field can be added additively later if needed.

### 3. Input Validation, Contextual Tuple Deduplication, and Partial Errors
- **Choice:**
  - Reject the entire RPC with `codes.InvalidArgument` when `len(checks) == 0`, `len(checks) > 50`, any check or contextual tuple has empty `relation` or malformed `user` (`type:id` or `type:id#relation`) / `object` (`type:id`), or any check has more than `100` unique contextual tuples.
  - Deduplicate identical `(user, relation, object)` entries within each check's `contextual_tuples` in first-seen order before enforcing the 100-tuple cap, because OpenFGA rejects duplicate contextual tuples with HTTP 400.
  - Convert non-nil `google.protobuf.Struct` `context` via `AsMap()` (`*map[string]any`); leave `Context` `nil` when absent or empty.
  - For OpenFGA per-item errors (`result.HasError()` or missing `correlation_id` in response), set `results[i] = {Allowed: false, Error: msg}` and return `codes.OK`. For OpenFGA RPC transport errors or timeouts, map `context.DeadlineExceeded` → `codes.DeadlineExceeded` and other transport failures → `codes.Unavailable` / `codes.Internal`.
- **Rationale:** Matches OpenFGA's server-side batch semantics while preventing malformed batches from wasting OpenFGA capacity.

### 4. Unconditional gRPC Server Reflection
- **Choice:** Remove the `if cfg.Development` guard around `reflection.Register(grpcServer)` in `server/grpc/server.go:92-94` so reflection is always enabled on `server/grpc.Server`.
- **Rationale:** Internal services, operators, and `grpcurl` need runtime schema discovery on the private mesh without toggling `DEVELOPMENT=true`.
- **Alternatives considered:**
  - *Separate `SERVER_GRPC_REFLECTION_ENABLED` config flag*: Rejected as unnecessary configuration surface for an internal-only gRPC port.

### 5. Service Placement, Timeouts, and Dependency Wiring
- **Choice:** Place `BatchCheckService` in `internal/service/authz/batch_check.go` (using a narrow consumer-scoped `BatchCheckFGAClient` interface satisfied by `openfga.OpenFGAClientInterface`, plus a dedicated `BatchCheckMetrics` interface). Wrap every OpenFGA `BatchCheck` call in `context.WithTimeout(ctx, s.fgaTimeout)` using `cfg.OpenFGA.Timeout` (`AGENTS.md §2.8`). Register on `server/grpc` via `WithBatchCheckService` in `cmd/serve.go`.
- **Rationale:** Respects `cmd -> server -> config -> internal/service -> internal/integration` dependency direction and keeps OpenFGA mockable without Viper.

## Database Schema Modifications

None. `BatchCheckService` queries OpenFGA directly and does not read or write PostgreSQL.

## Security, Performance, Observability & Scalability Considerations

- **Security:** Phase 1 exposes raw OpenFGA checks with no application-level authentication or subject restriction on `:9091` (shared with Envoy `ext_authz` and `PermissionsService`). Deployment network policies must restrict `:9091` to trusted internal mesh callers; a dedicated internal listener or Phase 2 M2M/STS authentication can narrow access later. Never log raw `context` values or sensitive claim payloads (`AGENTS.md §2.8`).
- **Performance & Scalability:** `BatchCheck` targets the same OpenFGA instance as Envoy `ext_authz`. Bounded batch size (`<= 50`), bounded contextual tuples (`<= 100`), explicit `OpenFGA.Timeout`, and single-pass slice preallocation limit per-call cost. Rate limiting / concurrency bulkheads are explicitly deferred to a follow-up change once production traffic profiles are observed.
- **Observability:** Add bounded-cardinality Prometheus metrics in `internal/metrics/batch_check.go`:
  - `authz_batch_check_requests_total{result}` (`ok`, `invalid_argument`, `openfga_error`, `timeout`)
  - `authz_batch_check_duration_seconds` (histogram)
  - `authz_batch_check_items` (histogram of batch sizes `1..50`)
  Use `DebugContext` / `WarnContext` / `ErrorContext` and OpenTelemetry spans (`authz.BatchCheckService.BatchCheck`) so `trace_id`, `span_id`, and `request_id` propagate on every call.
- **Migration & Rollout:** No database or OpenFGA model migration required. Deploy updated `serve` binary; existing Envoy `ext_authz` and REST clients are unaffected.

## Risks / Trade-offs

- **[Risk] Heavy `BatchCheck` traffic contends with Envoy `ext_authz` on OpenFGA** -> **Mitigation**: Hard cap of 50 checks/request and explicit OpenFGA timeout in v1; add cost-weighted rate limiting and an in-flight bulkhead in a follow-up change if contention appears in `authz_batch_check_*` and `authz_check_openfga_duration_seconds` metrics.
- **[Risk] Shared `:9091` gRPC port limits network-only isolation** -> **Mitigation**: Document that any caller able to reach `:9091` can invoke `BatchCheck`; track Phase 2 caller auth / dedicated internal listener separately.
- **[Trade-off] Unconditional gRPC reflection exposes service descriptors on `:9091`** -> **Mitigation**: `:9091` is private-network-only and never exposed to the public internet.
