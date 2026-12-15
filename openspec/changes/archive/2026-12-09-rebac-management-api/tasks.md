# Tasks

## 1. Protobuf and OpenAPI Definitions (`api/proto/v1`, `api/v1`, `openapi`)

- [x] 1.1 Add `optional string tenant = 9` in `api/proto/v1/messages.proto` and verify `make protogen` succeeds.
- [x] 1.2 Create `api/proto/v1/management.proto` (including `groups/{group_id}/roles` CRUD and read-only `groups/{group_id}/permissions`, with direct-only permission listing responses), enable `allow_delete_body=true` in `buf.gen.yaml`, and verify `make protogen && make openapi-v3` generates `api/v1/management*.go` and `openapi/api.yaml`.

## 2. Authorization Model and Route Rules (`authz/model`, `internal/model/rules`, `internal/service/rules`)

- [x] 2.1 Building on PR #149's `core.fga` (`group.member: [user]`, `role.assignee: [user, group#member]`, no `owner`, no `tenant_match`), standardize `generic-asset` in `authz/model/core/core.fga` on `can_delete`/`can_edit`/`can_view` (keeping `tenant-service.fga` and `support.fga` free of synthetic `can_grant` aliases), and verify compilation in `tests/integration/writemodel/writemodel_test.go`.
- [x] 2.2 Defer `authz/model/services/authorization-service/rules.yaml` route setup to #159 (with portal bootstrap onboarding in #158) and verify `go run . authz validate` passes against the embedded model and rules.

## 3. Database Migration (`migrations`)

- [x] 3.1 Create `migrations/00004_rebac_management_schema.sql` adding `roles`, `user_roles (user_id, role_id)`, `group_roles (group_id, role_id)`, `authorization_tuples` `seq_id`, `tenant`, generated columns, `CHECK` constraint, `INCLUDE` keyset indexes, and `permission_update_work` `request_hash` + `cleanup_role_id`, and verify up/down migrations pass in `tests/integration/migrations/`.

## 4. Domain Models and Model Inspector (`internal/model/permissions`)

- [x] 4.1 Add role, user-role, group-role, direct grant, and operation domain structs in `internal/model/permissions/management.go` and `internal/model/permissions/work.go`, and verify unit tests in `internal/model/permissions/work_test.go` pass.
- [x] 4.2 Create `ModelInspector` in `internal/model/permissions/model_inspector.go` (blocking core `user`/`group`/`role`/`service`, admitting `can_edit`-bearing types plus temporary `*/group` types, and resolving concentric `permission_type` implications) with unit tests in `internal/model/permissions/model_inspector_test.go`.

## 5. PostgreSQL Repositories (`internal/repository`)

- [x] 5.1 Update `internal/repository/permission_work.go` to return `operation_id`, look up operations by ID, persist `authorization_tuples.tenant` (deleting by tenant-less natural key), sync both `user_roles (user_id, role_id)` and `group_roles (group_id, role_id)` in `RecordProcessed`, and implement `DeleteRoleProjection`, verified by `internal/repository/permission_work_test.go`.
- [x] 5.2 Create `internal/repository/management.go` for `roles`, `user_roles`, `group_roles` (joined to `roles.tenant`), `ListRoleUsers`, and direct-only `seq_id` cursor queries on `authorization_tuples` for `users`, `roles`, and `groups` (excluding `object_type = 'role'` on user and group direct permission queries), and verify unit tests in `internal/repository/management_test.go` pass.

## 6. Ext-Authz and Worker Processing (`internal/service/authz`, `internal/service/worker`)

- [x] 6.1 Update `internal/service/authz/external.go` to remove `multitenancyEnabled` and the `matchedRule.Tenant` error path while preserving PR #149's `TokenClaims` contextual `groups` injection, verified by `internal/service/authz/external_test.go`.
- [x] 6.2 Decode `envelope.GetTenant()` from the stored `permission_update_work` payload during worker bookkeeping (`RecordProcessed` in `internal/repository/permission_work.go`) so `worker.Processor` keeps tuple mapping tenant-agnostic while persisting tenant-scoped tuples, verified by `internal/repository/permission_work_test.go` and `internal/service/worker/processor_test.go`.

## 7. Management Service and Metrics (`internal/metrics`, `internal/service/management`)

- [x] 7.1 Add Prometheus counters and latency histograms in `internal/metrics/management.go` and verify registration in `internal/metrics/management_test.go`.
- [x] 7.2 Create `internal/service/management/service.go` and `grpc.go` implementing STS `TokenClaims` auth + contextual `groups` injection (fail-closed validation), optional `tenant` scope resolution, `BatchCheck` payload inspection (`can_edit` baseline floor + `permission_type` attenuation ceiling, `*/group` as-is, and `tenant:{tenant}` vs global `role:admin`), interim group read gate (`member` on `group:{group_id}` with tenant read access, or tenant/global admin), caller/RPC/tenant idempotency, role CRUD + soft-delete cleanup, user-role and group-role assignments, direct-only filtered permission reads, and operation polling, verified by `go test -race ./internal/service/management/...`.

## 8. Server, Config, and CLI Wiring (`server/grpc`, `server/rest`, `config`, `cmd`)

- [x] 8.1 Add `WithRebacManagementService` in `server/grpc/server.go` and register `RegisterRebacManagementServiceHandler` with `202 Accepted` status and `Location: /api/v1/operations/{operation_id}` header mapping in `server/rest/gateway.go`, verified by unit tests in `server/grpc/middleware_test.go` and `server/rest/gateway_test.go`.
- [x] 8.2 Remove `MultitenancyEnabled` from `config/` and wire `ModelInspector`, repositories, and `RebacManagementService` in `config/helper.go` and `cmd/serve.go` (`Management: true`; disabled in `cmd/authz/check.go`), verified by `config/helper_test.go` and `go test ./cmd/...`.

## 9. Documentation and Rollout (`README.md`, `LOCAL_DEVELOPMENT.md`, `authz/model/services/README.md`)

- [x] 9.1 Document the `/api/v1/*` endpoints (including `groups/{group_id}/roles`, read-only `groups/{group_id}/permissions`, direct-only permission listing semantics, `can_edit` baseline + attenuation, reserved core types, and temporary `*/group` allowance), `202 Accepted` + `Location` operation polling, and migration rollout steps in `README.md`, `LOCAL_DEVELOPMENT.md`, and `authz/model/services/README.md`, confirming examples match `openapi/api.yaml`.

## 10. End-to-End Integration Testing (`tests/integration`)

- [x] 10.1 Update `tests/integration/check/check_integration_test.go` and move role-link integration testing to `tests/integration/worker/role_links_test.go` to verify contextual group evaluation (PR #149) and `user_roles` + `group_roles` synchronization.
- [x] 10.2 Create `tests/integration/management/management_test.go` using testcontainers (PostgreSQL + OpenFGA) covering gRPC management flows, global (`tenant = ""`) vs tenant-scoped (`tenant != ""`) gates, contextual group-backed admin authorization, user-role and group-role assignments, interim group read gate (`member` vs admin vs non-member `403`), direct-only permission listing (`users`/`roles`/`groups`, concentric `permission_type`/`exact` filters, and cursor pagination), `RevokeRolePermissions`, `403` `can_edit` floor and attenuation denials, soft-delete cleanup of both `user_roles` and `group_roles`, and `GET /api/v1/operations/{operation_id}` (REST gateway `202`/`Location` covered in `server/rest/gateway_test.go`).

## 11. Verification Suite

- [x] 11.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./...`, `go test -short -race ./...`, and `go test -v -race -tags integration ./tests/integration/...` (with `make lint` noted below as blocked locally by the pre-existing `golangci-lint` toolchain mismatch).

## Implementation Notes

- Record any deviations discovered during implementation here.
- **2026-12-09**: PR #149's tip removed `condition tenant_match` and the worker `ConditionPolicy`. This change was rebased onto #149 and stripped of all `tenant_match` (model, per-rule flag, migration column, `ModelInspector.RequiresTenantMatch`, check context), resolving #154. Tasks 2.2/6.1/6.2/8.2 were re-scoped accordingly; the `external-authorization` and `authz-model-and-rules-validation` spec deltas were dropped (no behavioral change beyond PR #149), leaving `rebac-management-api` and `permission-update-ingestion` deltas.
- **2026-12-09 (Verification)**: `make lint` hits the pre-existing `golangci-lint` (`v1.64.8` built for `go1.26` vs `go1.27.1` export data) typecheck mismatch reported on PR #149; `go vet ./...`, `make build`, `openspec validate --all`, `go test -short -race ./...`, and all 7 integration test packages pass.
- **2026-12-09 (Task 10.2)**: `tests/integration/management/management_test.go` drives the gRPC service against real PostgreSQL and OpenFGA testcontainers using an in-memory stub `TokenClaimsCarrier` verifier; REST gateway 202/`Location` modifier and `Server`/`Gateway` behavior are verified by `server/rest/gateway_test.go` and `server/grpc/middleware_test.go`.
- **2026-12-12 (PR #137 review consolidation)**: Folded all PR #137 review fixes into this change and the main `rebac-management-api` and `permission-update-ingestion` specs: added `ListRoleUsers` (`GET /api/v1/roles/{role_id}/users`), optional `tenant` field-presence resolution, offboarded-user revocation without target-membership gate, tenant-read-before-role-lookup on `ListRolePermissions`, caller/RPC/tenant-scoped idempotency with `permission_update_work.request_hash`, centralized max `page_size` (100), canonical lowercase role UUID parsing and Unicode whitespace rejection, lazy/conservative `ModelInspector`, `serve`-only management initialization + cloned OpenFGA HTTP client, `RebacManagementService`-scoped metrics interceptor, deduplicated REST `Authorization` header pass-through, OpenAPI bearer/`202`/`Location` contract normalization + tests, tenant-less natural-key mirror deletes, bounded resumable OpenFGA role cleanup + late-write compensating deletes + cleanup/compensation metrics, and expanded unit and testcontainers integration suites (2-tenant isolation, `ListRoleUsers`, direct grant/revoke OpenFGA controls, role cleanup, metrics, and `can_grant` metadata assertions). Route-level `can_access` bootstrap onboarding stays tracked in #158; resource tenancy for direct user grants stays tracked in #160; Phase 2 design items stay tracked in #159.
- **2026-12-12 (Verification)**: `gofmt -l`, `openspec validate --all`, `make mocks`, `make build`, `go vet ./...`, `go test -short -race -count=1 ./...`, `(cd openapi && go test ./...)`, and all 7 integration test packages (`check`, `listener`, `management`, `migrations`, `seeding`, `worker`, `writemodel`) pass. `make lint` remains blocked locally by the pre-existing `golangci-lint` (`go1.26`) vs `go1.27.5` toolchain mismatch.
- **2026-12-12 (rules.yaml offloaded to #159)**: Removed `authz/model/services/authorization-service/rules.yaml` and `authz/model/routes_test.go` from PR #137 and offloaded the management API `rules.yaml` route setup to #159 (alongside #158 portal `can_access` onboarding). Handler-level STS JWT verification and OpenFGA `BatchCheck` checks protect `/api/v1/*` directly in Phase 1.
- **2026-12-14 (`can_grant` replaced by `can_edit` baseline + attenuation)**: Updated OpenSpec artifacts (`proposal.md`, `design.md`, `tasks.md`, and `rebac-management-api` specs) to drop synthetic `can_grant` relations, standardize `core.fga` `generic-asset` on `can_delete`/`can_edit`/`can_view`, enforce `can_edit` as the baseline grantable floor with caller `permission_type` attenuation, exclude core `user`/`group`/`role`/`service` primitives from `/permissions`, allow scoped `*/group` types temporarily as-is until #153, and track `.fga` model standardization in #162 and #163.
