# Tasks

## 1. Core OpenFGA Model Update (`authz/model/core`)

- [ ] 1.1 Update `authz/model/core/core.fga` to remove `owner` from `type group` and `type role`, add `manage: [user with tenant_match, role#assignee]` on `type group`, `type role`, and `type generic-asset`, expand `role#assignee` to `[user with tenant_match, group#member]`, and add `can_view` (`[user with tenant_match, role#assignee] or assignee or manage`), `can_edit` (`[user with tenant_match, role#assignee] or manage` — without `or assignee`), and `can_delete` (`[user with tenant_match, role#assignee] or manage`) on `type role` (preserving `type service` and `tenant_match`); verify offline `authz validate` passes and add/update tests in `cmd/authz/validate_test.go` and `tests/integration/writemodel/writemodel_test.go` (including a negative check that `assignee` does NOT grant `can_edit`).

## 2. Protobuf, `grpc-gateway`, and OpenAPI Generation (`api/proto/v1`, `api/v1`, `openapi`)

- [ ] 2.1 Add `optional string tenant = 9;` to `PermissionUpdateEnvelope` in `api/proto/v1/messages.proto` (so `tenant` travels inside `permission_update_work.payload` with zero column additions on `permission_update_work`), and define `RebacManagementService` in `api/proto/v1/rebac.proto` with `google.api.http` annotations for `GET /roles`, `GET /roles/{id}`, `GET /permissions`, `GET /roles/{role_id}/permissions`, `POST /roles/{role_id}/permissions`, `DELETE /roles/{role_id}/permissions/{ent_id}`, `GET /users/{user_id}/roles`, `POST /users/{user_id}/roles`, `DELETE /users/{user_id}/roles/{role_id}`, and `GET /tasks/{task_id}`; run `make protogen` and `make openapi-v3` to generate `api/v1/*` and update `openapi/api.swagger.json` and `openapi/api.yaml` (verified by `go build ./api/v1/...`).

## 3. Database Migration & Repository Extensions (`migrations`, `internal/model/permissions`, `internal/repository`, `internal/service/worker`)

- [ ] 3.1 Add `migrations/00004_add_rebac_tuple_indexes_and_tenant.sql` adding nullable `tenant TEXT` and indexes (`idx_authorization_tuples_subject_userset_relation_id`, `idx_authorization_tuples_object_id`, `idx_authorization_tuples_tenant_id`, `idx_authorization_tuples_service_id`) on `authorization_tuples` only, leaving `permission_update_work` completely unmodified; verify up/down migration cleanly in integration tests.
- [ ] 3.2 Add `WorkTask` read model and shared tuple validation helpers in `internal/model/permissions/`, add `InsertReturningID` and `GetByID` (reading existing `id`, `service`, `status`, `created_at`, `processing_started_at`, `processed_at`, `last_error_code`, `last_error_message`, `payload` columns) to `PostgresPermissionWorkRepository` (`internal/repository/permission_work.go`), and update `worker.Processor` (`internal/service/worker/processor.go`) to read `env.GetTenant()` for OpenFGA `tenant_match` and `authorization_tuples.tenant`; update unit tests in `internal/model/permissions/`, `internal/repository/permission_work_test.go`, and `internal/service/worker/processor_test.go`.
- [ ] 3.3 Implement `RebacTupleRepository` in `internal/repository/rebac_tuples.go` supporting paginated/filtered/searchable queries for `GET /permissions` (scoped to `user:<sub>` + visible `role:<r>#assignee` / `role:<r>` and `tenant`), `GET /roles/{role_id}/permissions`, lookup by `{ent_id}` + `role_id` for `DELETE /roles/{role_id}/permissions/{ent_id}`, and `GET /users/{user_id}/roles`; add `pgxmock` unit tests in `internal/repository/rebac_tuples_test.go`.

## 4. ReBAC Domain Service & In-Process Gateway Server (`internal/service/rebac`, `internal/metrics`)

- [ ] 4.1 Implement STS Bearer JWT authentication helper (`authz.OidcVerifier` extracting `sub` and `org`), `rebac.Service`, and `rebac.Server` (`api/v1.RebacManagementServiceServer`) in `internal/service/rebac/` (plus Prometheus metrics in `internal/metrics/rebac.go`), enforcing OpenFGA `ListObjects(can_view, role)` and `Check(can_view / can_edit, role:<id>)`, transactional queueing via `InsertReturningID` returning `task_id` (`202 Accepted` + `Location: /tasks/{task_id}`), and `GET /tasks/{task_id}` status polling authorized against the `role` in `payload`; add unit tests with `mockgen` mocks in `internal/service/rebac/`.

## 5. `serve` HTTP-Only REST Gateway Wiring (`config`, `server/rest`, `cmd`)

- [ ] 5.1 Construct `rebac.Server` in `config/helper.go` (`InitializeServices`, reusing the existing OIDC verifier from `jwkSetUrl`, `OpenFGA`, and `Postgres`), register it in-process on `server/rest/gateway.go` via `RegisterRebacManagementServiceHandlerServer` (plus `runtime.WithForwardResponseOption` for `202 Accepted` and `Location` header) without registering it on `server/grpc/server.go`, and wire it in `cmd/serve.go` (leaving `cmd/worker.go` untouched); add/update unit tests in `config/helper_test.go` and `server/rest/gateway_test.go`.

## 6. Integration Testing (`tests/integration`)

- [ ] 6.1 Add testcontainers integration tests (PostgreSQL + OpenFGA with updated `core.fga` + `worker` + `serve` + local STS JWKS HTTP server) in `tests/integration/rebac/rebac_test.go` covering:
  - Seeded roles in OpenFGA (`manage` via direct `user` and via `role#assignee`, plus `assignee` via `user` and `group#member`).
  - Visibility on `GET /roles`, `GET /roles/{id}`, `GET /permissions`, `GET /roles/{role_id}/permissions`, and `GET /users/{user_id}/roles` (self vs other user).
  - User with `manage` succeeding (`202 Accepted` with `task_id` and `Location: /tasks/{task_id}`) on `POST`/`DELETE /roles/{role_id}/permissions` and `POST`/`DELETE /users/{user_id}/roles`, polling `GET /tasks/{task_id}` through `processed` (`403` for unauthorized user, `404` for unknown `task_id`), and verifying async `worker` application to OpenFGA and `authorization_tuples`.
  - User who is only `assignee` receiving `403 Forbidden` on `POST`/`DELETE` mutations (confirming no `or assignee` escalation).
  - Invalid/missing JWT returning `401`, and gRPC client call to `RebacManagementService` on `:9091` returning `codes.Unimplemented`.

## 7. Verification Suite

- [ ] 7.1 Run the full verification suite and confirm zero failures:
  - `openspec validate --all`
  - `./bin/app authz validate`
  - `make mocks`
  - `make build`
  - `go vet ./... && make lint` (or `golangci-lint run --new-from-rev=origin/main` if only pre-existing debt fails full lint)
  - `go test -short -race ./...`
  - `go test -v -race -tags integration ./tests/integration/...`

## 8. Documentation & Rollout

- [ ] 8.1 Update `README.md` and `LOCAL_DEVELOPMENT.md` with the HTTP ReBAC management endpoints on `serve`, the `202 Accepted` + `GET /tasks/{task_id}` async task pattern, and the `manage`-based `core.fga` model update.

## Implementation Notes

- Recorded during implementation as needed.
