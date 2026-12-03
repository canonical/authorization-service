# Tasks

## 1. Protobuf and OpenAPI Definitions (`api/proto/v1`, `api/v1`, `openapi`)

- [ ] 1.1 Add `optional string tenant = 9` in `api/proto/v1/messages.proto` and verify `make protogen` succeeds.
- [ ] 1.2 Create `api/proto/v1/management.proto`, enable `allow_delete_body=true` in `buf.gen.yaml`, and verify `make protogen && make openapi-v3` generates `api/v1/management*.go` and `openapi/api.yaml`.

## 2. Authorization Model and Federation Rules (`authz/model`)

- [ ] 2.1 Add computed `can_grant` aliases in `authz/model/core/core.fga`, `authz/model/services/tenant-service/tenant-service.fga`, and `authz/model/services/support/support.fga`, and verify compilation in `tests/integration/writemodel/writemodel_test.go`.
- [ ] 2.2 Create `authz/model/services/authorization-service/rules.yaml` for `/api/v1/*` routes and verify `go run . seed validate` passes.

## 3. Database Migration (`migrations`)

- [ ] 3.1 Create `migrations/00004_rebac_management_schema.sql` with `roles`, `user_roles`, `tenant`, and generated `authorization_tuples` columns, and verify up/down migrations pass in `tests/integration/migrations/`.

## 4. Domain Models and Model Inspector (`internal/model/permissions`)

- [ ] 4.1 Add `Tenant` to `WorkRow`/`ClaimedRow` and role/grant domain structs in `internal/model/permissions/work.go` and `internal/model/permissions/management.go`, and verify unit tests in `internal/model/permissions/work_test.go` pass.
- [ ] 4.2 Create `ModelInspector` in `internal/model/permissions/model_inspector.go` with unit tests in `internal/model/permissions/model_inspector_test.go` verifying catalog extraction, concentric implied relation and `can_grant` expansion, and `tenant_match` detection.

## 5. PostgreSQL Repositories (`internal/repository`)

- [ ] 5.1 Update `internal/repository/permission_work.go` to persist `tenant`, return `operation_id`, query operation status by `(id, tenant)`, and sync `user_roles` in `RecordProcessed`, verified by `internal/repository/permission_work_test.go`.
- [ ] 5.2 Create `internal/repository/management.go` for `roles`, `user_roles`, and `seq_id` cursor queries on `authorization_tuples`, and verify unit tests in `internal/repository/management_test.go` pass.

## 6. Worker Model-Aware Tenant Processing (`internal/service/worker`)

- [ ] 6.1 Update `internal/service/worker/processor.go` to read `row.Tenant` and attach `tenant_match` via `ModelInspector`, and verify unit tests in `internal/service/worker/processor_test.go` pass.

## 7. Management Service and Metrics (`internal/metrics`, `internal/service/management`)

- [ ] 7.1 Add Prometheus counters and latency histograms in `internal/metrics/management.go` and verify registration in `internal/metrics/management_test.go`.
- [ ] 7.2 Create `internal/service/management/service.go` and `grpc.go` implementing STS JWT auth, `BatchCheck` payload inspection, role CRUD, grants, search, and operation polling, verified by `go test -race ./internal/service/management/...`.

## 8. Server, Config, and CLI Wiring (`server/grpc`, `server/rest`, `config`, `cmd`)

- [ ] 8.1 Add `WithRebacManagementService` in `server/grpc/server.go` and register `RegisterRebacManagementServiceHandler` with `202 Accepted` status mapping in `server/rest/gateway.go`, verified by unit tests in `server/grpc/middleware_test.go` and `server/rest/gateway_test.go`.
- [ ] 8.2 Wire `ModelInspector`, repositories, and `RebacManagementService` in `config/helper.go`, `cmd/serve.go`, and `cmd/worker.go`, and verify `cmd/serve_test.go` and `cmd/worker_test.go` pass.

## 9. Documentation and Rollout (`README.md`, `LOCAL_DEVELOPMENT.md`)

- [ ] 9.1 Document the `/api/v1/*` endpoints, `202 Accepted` operation polling, `can_grant` federation rule, and migration rollout steps in `README.md`, `LOCAL_DEVELOPMENT.md`, and `authz/model/services/README.md`, and verify links and examples match `openapi/api.yaml`.

## 10. End-to-End Integration Testing (`tests/integration`)

- [ ] 10.1 Update `tests/integration/worker/multitenancy_test.go` to verify real OpenFGA writes with model-aware `tenant_match` conditions and `user_roles` synchronization.
- [ ] 10.2 Create `tests/integration/management/management_test.go` using testcontainers (PostgreSQL + OpenFGA + local STS JWKS) covering gRPC and REST role CRUD, direct and role-inherited user permission cursor queries, `?permission_type=can_grant` authorized search, `403` payload inspection denials, soft-delete cleanup, and `GET /api/v1/operations/{operation_id}`.

## 11. Verification Suite

- [ ] 11.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./... && make lint`, `go test -short -race ./...`, and `go test -v -race -tags integration ./tests/integration/...`, confirming zero failures.

## Implementation Notes

- Record any deviations discovered during implementation here.
