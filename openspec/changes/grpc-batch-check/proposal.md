# Proposal

## Why

Portal applications and internal backend services need to evaluate many permissions in a single call for navigation menus and paginated lists, as requested in issue `#145` (`IAM-2498`). Today `authorization-service` only evaluates one Envoy `ext_authz` request at a time, forcing callers into repeated round-trips or expensive `ListObjects` queries.

## What Changes

- Add an internal gRPC-only `AuthorizationCheckService` with a `BatchCheck` RPC (`api/proto/v1/check.proto`).
- Evaluate up to 50 permission checks per request against OpenFGA, where each check carries `user`, `relation`, `object`, optional `contextual_tuples`, and an optional condition `context`.
- Return positional results (`repeated BatchCheckSingleResult`) in request order so one denied or errored check does not fail sibling checks.
- Enable gRPC server reflection unconditionally on the gRPC server so internal callers and diagnostic tools can discover services without enabling development mode.
- Keep the Envoy external authorization service (`envoy.service.auth.v3.Authorization`) unchanged.

## Capabilities

### New Capabilities
- `grpc-batch-check`: Internal gRPC batch permission check endpoint backed by OpenFGA `BatchCheck` with unconditional gRPC server reflection.

### Modified Capabilities
- None.

## Non-goals

- REST (`grpc-gateway`) exposure or public internet access for `BatchCheck`.
- Application-level authentication, STS token subject binding, or per-user caller restrictions (Phase 1 relies on private deployment network reachability).
- Rate limiting or concurrency throttling (in-process or Valkey-backed); deferred to a follow-up change.
- Renaming or modifying `envoy.service.auth.v3.Authorization` (`ExternalAuthzService`).

## Impact

- `api/proto/v1`, `api/v1`: New `check.proto` schema and generated Go bindings.
- `internal/service/authz`, `internal/metrics`: New batch check service handler, validation, OpenFGA delegation, and Prometheus metrics.
- `config`, `cmd`, `server/grpc`: Service wiring, `WithBatchCheckService` server option, and unconditional `reflection.Register`.
- `tests/integration/check`: Integration tests against a real OpenFGA container.
- `README.md`, `API.md`: Endpoint and reflection documentation.

## Success Metrics

- Callers evaluate 1 to 50 checks in a single gRPC round-trip with positional allow, deny, or per-item error results.
- Requests with 0 checks, more than 50 checks, malformed tuples, or more than 100 unique contextual tuples per check fail with `InvalidArgument` before calling OpenFGA.
- `grpcurl` or any reflection client discovers `AuthorizationCheckService` and `envoy.service.auth.v3.Authorization` when `DEVELOPMENT=false`.
- All unit and integration tests pass with `go test -race`.
