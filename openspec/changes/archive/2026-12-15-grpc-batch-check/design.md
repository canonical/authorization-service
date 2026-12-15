# Design

## Context

`cmd/serve.go` exposes `RebacManagementService` and `envoy.service.auth.v3.Authorization` (`ExternalAuthzService`) on `:9091`. Internal services building filtered lists need to evaluate up to 50 OpenFGA tuples in one call without passing through Envoy HTTP rule mapping ([#145](https://github.com/canonical/authorization-service/issues/145)). `internal/integration/openfga/interfaces.go` already exposes `OpenFGAClientInterface.BatchCheck`.

## Goals / Non-Goals

**Goals:**
- Provide a gRPC-only `AuthorizationCheckService/BatchCheck` RPC backed by OpenFGA `BatchCheck`.
- Enforce a 50-check per-request cap, OpenFGA field length/character rules, and `<= 100` unique contextual tuples per check before calling OpenFGA.
- Return positional `results[i]` matching `checks[i]` with structured `BatchCheckErrorCode` isolation for per-item backend errors.
- Keep `envoy.service.auth.v3.Authorization` and gRPC reflection configuration unchanged.

**Non-Goals:**
- REST gateway exposure for `BatchCheck`.
- Application-level caller authentication or object-type scoping ([#171](https://github.com/canonical/authorization-service/issues/171)).
- Rejecting `group` or wildcard contextual tuples ([#172](https://github.com/canonical/authorization-service/issues/172)).
- OpenFGA condition `context` forwarding ([#173](https://github.com/canonical/authorization-service/issues/173)).
- Rate limiting or concurrency bulkheads.
- Database schema changes (`migrations/`).

## Architecture & Data Flow

```mermaid
flowchart LR
    CALLER["Internal Backend Service"] -->|"gRPC :9091 (BatchCheck, 1..50 items)"| SVC["BatchCheckService (internal/service/authz)"]
    SVC -->|"1. Validate syntax, lengths, bounds, dedup contextuals"| VAL["Request Validator"]
    VAL -->|"2. Map index -> correlation_id '0'..'N-1'"| FGA["OpenFGA BatchCheck (with timeout)"]
    FGA -->|"3. Unordered map[correlation_id]Result"| SVC
    SVC -->|"4. Reassemble positional results[0..N-1] + error_code"| CALLER
```

## Decisions

### 1. New Service `AuthorizationCheckService` in `api/proto/v1/check.proto`
- **Choice:** Define `service AuthorizationCheckService { rpc BatchCheck(BatchCheckRequest) returns (BatchCheckResponse); }` in `api/proto/v1/check.proto` (`package authorization.service.api.v1`, `option go_package = "github.com/canonical/authorization-service/api/proto/v1";`, rewritten by `buf.gen.yaml` managed mode to `api/v1`) without `google.api.http` annotations.
- **Naming:** Use `subject` (rather than `user`) on `TupleKey` and `BatchCheckItem` to match `PermissionOperation.subject` in `api/proto/v1/messages.proto`.
- **Rationale:** Keeps the Envoy contract untouched, separates raw OpenFGA checks from `RebacManagementService` (RBAC/ReBAC authoring), and keeps `BatchCheck` gRPC-only. Without `google.api.http` annotations or `generate_unbound_methods`, `buf` generates no grpc-gateway handler and `server/rest/gateway.go` returns `404`.

### 2. Positional Response with Internal Correlation IDs and `BatchCheckErrorCode`
- **Choice:** `BatchCheckRequest` carries `repeated BatchCheckItem checks = 1` (`subject`, `relation`, `object`, `repeated TupleKey contextual_tuples`). `BatchCheckResponse` returns `repeated BatchCheckSingleResult results = 1` (`bool allowed`, `string error`, `BatchCheckErrorCode error_code`) in the exact order of `request.checks`. Internally, `BatchCheckService` sets OpenFGA `CorrelationId` to `"0"`, `"1"`, ..., `strconv.Itoa(i)` and maps `openfga.CheckError` to `INPUT_ERROR`, `INTERNAL_ERROR`, or `UNKNOWN`.
- **Rationale:** Callers zip `checks[i]` with `results[i]` directly, avoid OpenFGA's 36-character `correlation_id` constraint, and inspect `error_code` without parsing error strings.

### 3. Input Validation, Contextual Tuple Deduplication, and Error Mapping
- **Choice:**
  - Cap `checks` at `1..50` items (`MaxBatchCheckItems = 50`). This is our per-request bound; OpenFGA's server-side `OPENFGA_MAX_CHECKS_PER_BATCH_CHECK` is configurable and the Go SDK already chunks larger batches.
  - Validate `subject` (`type:id` or `type:id#relation`, `<= 512` bytes), `relation` (`<= 50` characters, non-empty, no `:`, `#`, `@`, whitespace, or control chars), and `object` (`type:id`, `<= 256` bytes, no `#`) on every check and contextual tuple.
  - Deduplicate identical `(subject, relation, object)` entries per check in first-seen order before enforcing the `100`-tuple cap.
  - Map `openfga.FgaApiValidationError` (`errors.As`) to `codes.InvalidArgument`, `context.DeadlineExceeded` to `codes.DeadlineExceeded`, `context.Canceled` to `codes.Canceled`, transport failures to `codes.Unavailable`, and missing/nil response maps to `codes.Internal`.
  - Isolate per-item backend errors inside `results[i]` (`allowed = false`, non-empty `error`, classified `error_code`) while returning `codes.OK`.

### 4. Omit Condition `context` in Initial Release
- **Choice:** Omit `google.protobuf.Struct context` from `BatchCheckItem` because no OpenFGA model on `main` uses conditions.
- **Rationale:** Adding an optional field in proto3 is backwards-compatible, whereas removing one is breaking. Bounded `context` support is tracked in [#173](https://github.com/canonical/authorization-service/issues/173).

### 5. Service Placement, Timeouts, and Dependency Wiring
- **Choice:** Implement `BatchCheckService` in `internal/service/authz/batch_check.go` using `BatchCheckFGAClient` and `BatchCheckMetrics` (in `internal/service/authz/metrics.go`). Wrap OpenFGA calls in `context.WithTimeout(ctx, s.fgaTimeout)` from `cfg.OpenFGA.Timeout`. Register via `WithBatchCheckService` in `cmd/serve.go`.

## Database Schema Modifications

None. `BatchCheckService` queries OpenFGA directly and does not access PostgreSQL.

## Security, Performance, Observability & Scalability Considerations

- **Security:** `BatchCheck` relies on private-network isolation of `:9091` and trusts internal callers for subjects and `contextual_tuples`. Follow-up issues track caller authentication and object-type scoping ([#171](https://github.com/canonical/authorization-service/issues/171)) and `contextual_tuples` restrictions ([#172](https://github.com/canonical/authorization-service/issues/172)).
- **Performance & Scalability:** `MaxBatchCheckItems = 50`, `<= 100` contextual tuples, `OpenFGA.Timeout`, and single-pass slice allocation bound per-call work on the shared OpenFGA cluster.
- **Observability:** `GRPCMetrics` (`internal/metrics/grpc.go`) records RPC request counts and latency (`authz_grpc_requests_total`, `authz_grpc_request_duration_seconds`). `internal/metrics/batch_check.go` records OpenFGA-specific metrics:
  - `authz_batch_check_openfga_duration_seconds` (histogram)
  - `authz_batch_check_items` (histogram of batch sizes `1..50`)
  - `authz_batch_check_items_total{outcome}` (`allowed`, `denied`, `error`)
  - `authz_batch_check_backend_errors_total{reason}` (`timeout`, `canceled`, `invalid_argument`, `openfga_error`)
  Per-item OpenFGA errors are logged at `WarnContext` with item index, `error_code`, and message.
- **Migration & Rollout:** No database or OpenFGA model migration required.
