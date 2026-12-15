# Proposal

## Why

Internal backend services need to evaluate up to 50 OpenFGA permission checks in one RPC for search filtering and navigation menus ([#145](https://github.com/canonical/authorization-service/issues/145)). Today `authorization-service` exposes only single-request Envoy `ext_authz` checks, forcing callers to issue sequential round-trips.

## What Changes

- Add `api/proto/v1/check.proto` defining `authorization.service.api.v1.AuthorizationCheckService/BatchCheck` over gRPC without REST gateway exposure.
- Use `subject` (matching `messages.proto`), `relation`, `object`, and optional `contextual_tuples` on each `BatchCheckItem`, returning positional `BatchCheckSingleResult` entries with `allowed`, `error`, and `error_code` (`BatchCheckErrorCode`).
- Enforce a per-request limit of 50 checks, OpenFGA tuple syntax and length bounds (`subject` <= 512 bytes, `object` <= 256 bytes, `relation` <= 50 characters without `@`), and `<= 100` unique `contextual_tuples` per check before calling OpenFGA.
- Map `FgaApiValidationError` to `InvalidArgument`, `context.Canceled` to `Canceled`, `context.DeadlineExceeded` to `DeadlineExceeded`, and other backend failures to `Unavailable` or `Internal`.
- Record OpenFGA latency (`authz_batch_check_openfga_duration_seconds`), batch sizes (`authz_batch_check_items`), per-item outcomes (`authz_batch_check_items_total{outcome}`), and backend error counts (`authz_batch_check_backend_errors_total{reason}`).
- Keep `envoy.service.auth.v3.Authorization` and `server/grpc` reflection behavior unchanged.

## Capabilities

### New Capabilities

- `grpc-batch-check`: Raw internal gRPC `BatchCheck` permission evaluation backed by OpenFGA.

### Modified Capabilities

- None.

## Impact

- **Proto & Codegen**: New `api/proto/v1/check.proto` and generated `api/v1/check*.go` files.
- **Services & Wiring**: New `BatchCheckService` in `internal/service/authz/batch_check.go`, metrics in `internal/metrics/batch_check.go`, and wiring in `config/helper.go` and `cmd/serve.go`.
- **Follow-ups**: Caller authentication and object-type scoping ([#171](https://github.com/canonical/authorization-service/issues/171)), caller `contextual_tuples` restrictions ([#172](https://github.com/canonical/authorization-service/issues/172)), and bounded condition `context` support ([#173](https://github.com/canonical/authorization-service/issues/173)).
- **Dependencies & Rollout**: No database migration or OpenFGA model change required.
