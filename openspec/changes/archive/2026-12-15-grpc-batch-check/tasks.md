# Tasks

## 1. Protobuf Schema & Code Generation (`api/proto/v1`, `api/v1`)

- [x] 1.1 Create `api/proto/v1/check.proto` defining `AuthorizationCheckService/BatchCheck`, `BatchCheckErrorCode`, `TupleKey` (`subject`, `relation`, `object`), `BatchCheckItem`, `BatchCheckRequest`, `BatchCheckSingleResult` (`allowed`, `error`, `error_code`), and `BatchCheckResponse` without `google.api.http` annotations or `context`, and regenerate `api/v1/check*.go` and `openapi/api.swagger.json`.

## 2. Prometheus Metrics (`internal/metrics`)

- [x] 2.1 Implement `BatchCheckRecorder` in `internal/metrics/batch_check.go` (`authz_batch_check_openfga_duration_seconds`, `authz_batch_check_items`, `authz_batch_check_items_total{outcome}`, `authz_batch_check_backend_errors_total{reason}`) and unit tests in `internal/metrics/batch_check_test.go`.

## 3. BatchCheck Service & Validation (`internal/service/authz`)

- [x] 3.1 Implement `BatchCheckService` in `internal/service/authz/batch_check.go` and `BatchCheckMetrics` in `internal/service/authz/metrics.go` enforcing 1..50 items, OpenFGA field length/character rules, contextual tuple dedup (`<= 100`), explicit `context.WithTimeout`, `FgaApiValidationError` → `InvalidArgument`, `Canceled` → `canceled` metric, `WarnContext` logging for item errors, and `BatchCheckErrorCode` classification.
- [x] 3.2 Add table-driven `TestBatchCheckService_BatchCheck` in `internal/service/authz/batch_check_test.go` reusing `MockOpenFGAClientInterface` and `MockBatchCheckMetrics`, covering configured deadline bounds, post-timeout opaque errors, cancel, nil response, missing decision, `FgaApiValidationError`, partial errors, and validation bounds.

## 4. gRPC Server Wiring & Test Cleanup (`server/grpc`, `server/rest`, `config`, `cmd`)

- [x] 4.1 Keep `if cfg.Development` around `reflection.Register` in `server/grpc/server.go`, add `WithBatchCheckService`, and wire `Services.BatchCheck` through `config/helper.go` and `cmd/serve.go`.
- [x] 4.2 Probe `POST /authorization.service.api.v1.AuthorizationCheckService/BatchCheck` in `server/rest/gateway_test.go`.

## 5. Integration Tests (`tests/integration/check`)

- [x] 5.1 Add `tests/integration/check/batch_check_test.go` (`//go:build integration`) verifying mixed allow/deny positional results, contextual tuples (`user -> group#member -> role#assignee -> generic-asset`), per-item `INPUT_ERROR` isolation, literal 50/51 boundaries, and real-SDK OpenFGA unreachable (`Unavailable`) and timeout (`DeadlineExceeded`) handling.

## 6. Documentation & Follow-up Tracking (`README.md`)

- [x] 6.1 Document `AuthorizationCheckService/BatchCheck` in `README.md` with links to follow-up issues `#171`, `#172`, and `#173`.

- [x] 7.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./...`, `golangci-lint run --new-from-rev=origin/main`, `make test` (`go test -short -race ./...`), and OpenFGA integration tests (`./tests/integration/check`), confirming zero new failures.

## Implementation Notes

- `API.md` does not exist on `main`; endpoint documentation lives in `README.md`.
- `BatchCheckMetrics` lives in `internal/service/authz/metrics.go` so `external_test.go`'s `mockgen -source=./metrics.go` generates `MockBatchCheckMetrics` without generating duplicate service mocks.
- Full `make lint` (`golangci-lint v2.16.0`) reports 18 pre-existing issues on `origin/main` in untouched files; `golangci-lint run --new-from-rev=origin/main` reports 0 issues.
