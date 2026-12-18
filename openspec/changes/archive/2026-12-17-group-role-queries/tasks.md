# Tasks

## 1. Protobuf & OpenAPI (`api/`, `openapi/`)

- [x] 1.1 Add `ListRoleGroups` RPC (`GET /api/v1/roles/{role_id}/groups`), `ListRoleGroupsRequest`, and `ListRoleGroupsResponse` to `api/proto/v1/management.proto`.
- [x] 1.2 Regenerate Go protobuf/gateway stubs (`make protogen`) and OpenAPI YAML (`cd openapi && go run .`), and verify `/api/v1/roles/{role_id}/groups` in `openapi/convert_test.go`.

## 2. Repository (`internal/repository/`)

- [x] 2.1 Add `ListRoleGroups` to `ManagementRepository` and `PostgresManagementRepository` in `internal/repository/management.go`, sharing keyset pagination with `ListRoleUsers`.
- [x] 2.2 Add unit tests for `ListRoleGroups` in `internal/repository/management_test.go`.

## 3. Management Service (`internal/service/management/`)

- [x] 3.1 Implement `GRPCServer.ListRoleGroups` in `internal/service/management/grpc.go` sharing `prepareRoleSubjectList` with `ListRoleUsers`.
- [x] 3.2 Add unit tests in `internal/service/management/grpc_test.go` covering tenant read denial, invalid UUID, 404 on missing/deleted role, non-zero `next_cursor`, and repository error mapping.

## 4. REST Gateway, Integration Tests & Docs

- [x] 4.1 Add HTTP routing test for `GET /api/v1/roles/{role_id}/groups` in `server/rest/gateway_test.go`.
- [x] 4.2 Add end-to-end `ListRoleGroups` coverage (active role + 404 after soft delete) in `tests/integration/management/management_test.go`.
- [x] 4.3 Document `ListRoleGroups` in `README.md`.

## 5. Verification

- [x] 5.1 Run `openspec validate --all --strict`, `make mocks`, `make build`, `go vet ./...`, `golangci-lint`, `make test`, and `make test-int` (management integration suite).
