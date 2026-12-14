# Tasks

## 1. Protobuf Schema & Code Generation (`api/proto/v1`, `api/v1`)

- [x] 1.1 Create `api/proto/v1/check.proto` defining `AuthorizationCheckService/BatchCheck`, `TupleKey`, `BatchCheckItem` (`user`, `relation`, `object`, `repeated TupleKey contextual_tuples`, `google.protobuf.Struct context`), `BatchCheckRequest`, `BatchCheckSingleResult` (`allowed`, `error`), and `BatchCheckResponse` (`repeated BatchCheckSingleResult results`), with no `google.api.http` annotations; run `make protogen` to generate `api/v1/check.pb.go`, `api/v1/check_grpc.pb.go` (and `api/v1/check.pb.gw.go`), and verify `go build ./api/v1/...`.

## 2. Prometheus Metrics (`internal/metrics`)

- [x] 2.1 Create `internal/metrics/batch_check.go` implementing `BatchCheckRecorder` (`authz_batch_check_requests_total{result}`, `authz_batch_check_duration_seconds`, `authz_batch_check_items`) and unit tests in `internal/metrics/batch_check_test.go` verifying bounded label cardinality and metric recording (`go test -short -race ./internal/metrics/...`).

## 3. BatchCheck Service & Validation (`internal/service/authz`)

- [x] 3.1 Create `internal/service/authz/batch_check.go` implementing `BatchCheckService`, narrow consumer interfaces (`BatchCheckFGAClient`, `BatchCheckMetrics`), batch validation (`1..50` checks, `user`/`relation`/`object` syntax, per-check contextual tuple deduplication and `<= 100` cap), optional `Struct -> *map[string]any` conversion, explicit `context.WithTimeout`, OpenTelemetry span + `*Context` logging, and positional result reassembly with per-item error isolation.
- [x] 3.2 Add unit tests in `internal/service/authz/batch_check_test.go` (with `mockgen` directives for mocks) covering happy path (1 and 50 checks), contextual tuple forwarding/deduplication, `context` forwarding, partial per-item OpenFGA errors, empty/`>50` batch rejection, malformed tuples, `>100` contextual tuples, OpenFGA transport error/timeout fail-closed behavior, and verifying `BatchCheck` request bodies sent to OpenFGA (`go test -short -race ./internal/service/authz/...`).

## 4. gRPC Server Reflection & Wiring (`server/grpc`, `config`, `cmd`)

- [x] 4.1 Update `server/grpc/server.go` to register `reflection.Register(grpcServer)` unconditionally (removing the `if cfg.Development` guard) and add `WithBatchCheckService(svc *authz.BatchCheckService) ServerOption` without modifying `ExternalAuthzService` registration; add unit tests in `server/grpc/server_test.go` verifying gRPC reflection lists `AuthorizationCheckService` and `envoy.service.auth.v3.Authorization` when `Development: false` (`go test -short -race ./server/grpc/...`).
- [x] 4.2 Update `config/helper.go` (`Services.BatchCheck`, `InitializeServices` passing `cfg.OpenFGA.Timeout` and `metrics.NewBatchCheckRecorder(reg)`) and `cmd/serve.go` (`grpc.WithBatchCheckService(services.BatchCheck)`); verify `server/rest/gateway.go` does not register `AuthorizationCheckService` and add a REST 404 test in `server/rest/gateway_test.go` plus wiring checks in `config/helper_test.go` (`go test -short -race ./config/... ./server/rest/... ./cmd/...`).

## 5. Integration Tests (`tests/integration/check`)

- [x] 5.1 Add `tests/integration/check/batch_check_test.go` (behind `//go:build integration`) using a real OpenFGA testcontainer to verify end-to-end gRPC `AuthorizationCheckService/BatchCheck`: mixed allow/deny positional results, per-check contextual tuple resolution (`user -> group#member -> role#assignee -> resource`), condition `context` evaluation, per-item OpenFGA error isolation alongside allowed items, 50-check boundary and 51-check `InvalidArgument`, and gRPC server reflection discovery with `Development: false`.

## 6. Documentation & Rollout (`README.md`)

- [x] 6.1 Document `AuthorizationCheckService/BatchCheck` (gRPC-only contract, 50-check / 100-contextual-tuple limits, private-network Phase 1 access boundary, and unconditional gRPC reflection) in `README.md`, noting no database or OpenFGA model migration is required for rollout.

## 7. Verification Suite

- [x] 7.1 Run `openspec validate grpc-batch-check --strict`, `make mocks`, `make build`, `go vet ./...`, `make lint` (or `--new-from-rev=origin/main`), `make test` (`go test -short -race ./...`), and `make test-int` (with Docker/Podman), confirming zero failures.

## Implementation Notes

- `API.md` does not exist on `main`, so endpoint documentation for `AuthorizationCheckService/BatchCheck` was added to `README.md` (`### gRPC Service Endpoints`).
- `internal/service/authz/batch_check_test.go` uses `-package=authz` for its `//go:generate mockgen` directive into `mocks/` to match `external_test.go` in the same package directory.
