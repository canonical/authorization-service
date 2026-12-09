# Tasks

## 1. Protobuf and OpenAPI Definitions (`api/proto/v1`, `api/v1`, `openapi`)

- [ ] 1.1 Add `optional string tenant = 9` in `api/proto/v1/messages.proto` and verify `make protogen` succeeds.
- [ ] 1.2 Create `api/proto/v1/management.proto` (including `groups/{group_id}/roles` CRUD and read-only `groups/{group_id}/permissions`, with direct-only permission listing responses), enable `allow_delete_body=true` in `buf.gen.yaml`, and verify `make protogen && make openapi-v3` generates `api/v1/management*.go` and `openapi/api.yaml`.

## 2. Authorization Model and Route Rules (`authz/model`, `internal/model/rules`, `internal/service/rules`)

- [ ] 2.1 Building on PR #149's `core.fga` (`group.member: [user]`, `role.assignee: [user with tenant_match, group#member with tenant_match]`, no `owner`), add `with tenant_match` on `generic-asset` direct `[user]` relations in `authz/model/core/core.fga`, add computed `can_grant` aliases in `core.fga`, `authz/model/services/tenant-service/tenant-service.fga`, and `authz/model/services/support/support.fga`, and verify compilation in `tests/integration/writemodel/writemodel_test.go`.
- [ ] 2.2 Add optional `TenantMatch bool` (`tenant_match` / `tenantMatch`, default `false`) to `SeedRule`, `CompiledRuleWithTuples`, and `RuleWithTuples` in `internal/model/rules/` and `internal/service/rules/seeder.go`, create `authz/model/services/authorization-service/rules.yaml`, and verify unit tests in `internal/service/rules/seeder_test.go` and `go run . authz validate` pass.

## 3. Database Migration (`migrations`)

- [ ] 3.1 Create `migrations/00004_rebac_management_schema.sql` adding `authorization_rule.tenant_match`, `roles`, `user_roles (user_id, role_id)`, `group_roles (group_id, role_id)`, and `authorization_tuples` `seq_id`, `tenant`, generated columns, `CHECK` constraint, and `INCLUDE` keyset indexes (leaving `permission_update_work` untouched), and verify up/down migrations pass in `tests/integration/migrations/`.

## 4. Domain Models and Model Inspector (`internal/model/permissions`)

- [ ] 4.1 Add role, user-role, group-role, direct grant, and operation domain structs in `internal/model/permissions/management.go` and `internal/model/permissions/work.go`, and verify unit tests in `internal/model/permissions/work_test.go` pass.
- [ ] 4.2 Create `ModelInspector` in `internal/model/permissions/model_inspector.go` with unit tests in `internal/model/permissions/model_inspector_test.go` verifying catalog extraction, concentric implied relation and `can_grant` expansion, and `tenant_match` condition detection.

## 5. PostgreSQL Repositories (`internal/repository`)

- [ ] 5.1 Update `internal/repository/rules_seed.go` and `internal/repository/rules.go` to persist and load `authorization_rule.tenant_match`, and update `internal/repository/permission_work.go` to return `operation_id`, look up operations by ID, persist `authorization_tuples.tenant` (scoping deletes by `tenant`), and sync both `user_roles (user_id, role_id)` and `group_roles (group_id, role_id)` in `RecordProcessed`, verified by `internal/repository/permission_work_test.go` and `internal/repository/rules_test.go`.
- [ ] 5.2 Create `internal/repository/management.go` for `roles`, `user_roles`, `group_roles` (joined to `roles.tenant`), role soft-delete cleanup reads across `user_roles` + `group_roles` + `authorization_tuples`, and direct-only `seq_id` cursor queries on `authorization_tuples` for `users`, `roles`, and `groups` (excluding `object_type = 'role'` on user and group direct permission queries), and verify unit tests in `internal/repository/management_test.go` pass.

## 6. Per-Decision `ext_authz` and Model-Aware Worker Processing (`internal/service/authz`, `internal/service/worker`)

- [ ] 6.1 Update `internal/service/authz/external.go` to remove `multitenancyEnabled` and the `matchedRule.Tenant` error path, passing `tenant_enabled: matchedRule.TenantMatch` and `user_tenant: claims.GetTenantId()` per matched rule while preserving PR #149's contextual `groups` injection, verified by `internal/service/authz/external_test.go`.
- [ ] 6.2 Update `internal/service/worker/processor.go` to remove `multitenancyEnabled` and `getTenantID`, decode `envelope.GetTenant()`, and attach `tenant_match` whenever `ModelInspector` (loaded from `ReadAuthorizationModel`) reports `tenant_match` on the target relation, verified by `internal/service/worker/processor_test.go`.

## 7. Management Service and Metrics (`internal/metrics`, `internal/service/management`)

- [ ] 7.1 Add Prometheus counters and latency histograms in `internal/metrics/management.go` and verify registration in `internal/metrics/management_test.go`.
- [ ] 7.2 Create `internal/service/management/service.go` and `grpc.go` implementing STS `TokenClaims` auth + contextual `groups` injection (fail-closed validation), optional `tenant` scope resolution, per-decision `BatchCheck` payload inspection (`tenant:{tenant}` vs global `role:admin`), interim group read gate (`member` on `group:{group_id}` or admin), `<tenant>:<key>` idempotency namespacing, role CRUD + soft-delete cleanup of user and group assignments, user-role and group-role assignments, direct-only filtered permission reads (`users`, `roles`, `groups`), and operation polling, verified by `go test -race ./internal/service/management/...`.

## 8. Server, Config, and CLI Wiring (`server/grpc`, `server/rest`, `config`, `cmd`)

- [ ] 8.1 Add `WithRebacManagementService` in `server/grpc/server.go` and register `RegisterRebacManagementServiceHandler` with `202 Accepted` status and `Location: /api/v1/operations/{operation_id}` header mapping in `server/rest/gateway.go`, verified by unit tests in `server/grpc/middleware_test.go` and `server/rest/gateway_test.go`.
- [ ] 8.2 Remove `MultitenancyEnabled` from `config/` and `cmd/worker.go`, and wire `ModelInspector`, repositories, and `RebacManagementService` in `config/helper.go`, `cmd/serve.go`, and `cmd/worker.go`, verified by `config/viper_test.go`, `cmd/serve_test.go`, and `cmd/worker_test.go`.

## 9. Documentation and Rollout (`README.md`, `LOCAL_DEVELOPMENT.md`, `authz/model/services/README.md`)

- [ ] 9.1 Document the `/api/v1/*` endpoints (including `groups/{group_id}/roles`, read-only `groups/{group_id}/permissions`, and direct-only permission listing semantics), `202 Accepted` + `Location` operation polling, `can_grant` and per-rule `tenant_match` federation rules, and migration rollout steps (referencing #153 and #154) in `README.md`, `LOCAL_DEVELOPMENT.md`, and `authz/model/services/README.md`, confirming examples match `openapi/api.yaml`.

## 10. End-to-End Integration Testing (`tests/integration`)

- [ ] 10.1 Update `tests/integration/check/tenant_match_test.go`, `tests/integration/check/check_integration_test.go`, and `tests/integration/worker/multitenancy_test.go` to verify default-off vs per-rule `tenant_match: true` evaluation, `owner`-free model compilation, model-aware worker `tenant_match` writes, and `user_roles` + `group_roles` synchronization.
- [ ] 10.2 Create `tests/integration/management/management_test.go` using testcontainers (PostgreSQL + OpenFGA + local STS JWKS) covering gRPC and REST role CRUD, global (`tenant = ""`) vs tenant-scoped (`tenant != ""`) gates, contextual group-backed admin authorization, user-role and group-role assignments, interim group read gate (`member` vs admin vs non-member `403`), direct-only cursor queries with `permission_type`/`can_grant`/`exact` filtering across `users`/`roles`/`groups`, `403` payload inspection denials, soft-delete cleanup of both `user_roles` and `group_roles`, and `GET /api/v1/operations/{operation_id}`.

## 11. Verification Suite

- [ ] 11.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./... && make lint`, `go test -short -race ./...`, and `go test -v -race -tags integration ./tests/integration/...`, confirming zero failures.

## Implementation Notes

- Record any deviations discovered during implementation here.
