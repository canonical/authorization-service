# Tasks

## 1. Opaque Pagination Cursors (`internal/service/management`)

- [x] 1.1 Add `encodeCursor` and `decodeCursor` (`base64.RawURLEncoding` over `v1:<scope>:<seq_id>`) in `internal/service/management/cursor.go`, and verify unit tests in `cursor_test.go` cover round-trip, raw integer rejection, and cross-scope rejection.
- [x] 1.2 Wire `encodeCursor` and `decodeCursor` into all 8 list handlers in `internal/service/management/grpc.go`, and verify `go test -race ./internal/service/management/...` passes with updated cursor assertions in `grpc_test.go`.

## 2. Authorization Service OpenFGA Module and Rules (`authz/model/services/authorization-service`)

- [x] 2.1 Create `authz/model/services/authorization-service/authorization-service.fga` extending `type role` with `can_delete`, `can_edit`, and `can_view` (`or assignee`), and verify `authz/model/fga.mod` compiles via `go test ./authz/model/...`.
- [x] 2.2 Create `authz/model/services/authorization-service/rules.yaml` with `role` backfill mappings and rules for the 12 URI-scoped role and group endpoints, and verify `authorization-service authz validate` passes.
- [x] 2.3 Add a route-coverage test in `authz/model/services/authorization-service/` (or `internal/service/rules/`) checking all 12 URI-scoped routes against `api/proto/v1/management.proto`, and verify `go test -race ./internal/service/rules/...` passes.

## 3. Manageable Role Type Alignment (`internal/service/rules`, `internal/service/management`)

- [x] 3.1 Update `internal/service/rules/seeder.go` (and `seeder_test.go`) to allow `role` in `backfill` while blocking `role#assignee`, and verify `go test -race ./internal/service/rules/...` passes.
- [x] 3.2 Update `ModelInspector` and permission validation in `internal/service/management/` (`inspector.go`, `grpc.go`, `grpc_test.go`) to expose manageable `role` relations, block `role#assignee`, and enforce canonical UUIDs on `resource_type="role"`, and verify `go test -race ./internal/service/management/...` passes.

## 4. Integration Tests and Documentation

- [x] 4.1 Update `tests/integration/management/management_test.go` (using `testcontainers` PostgreSQL and OpenFGA) to verify opaque cursor pagination, cross-endpoint cursor rejection, and `role` permission grants, and verify `go test -v -race -tags integration ./tests/integration/management/...` passes.
- [x] 4.2 Document the opaque cursor contract and `authorization-service` rollout order (`authz write-model`, `seed`, `backfill --service authorization-service`) in `README.md` and `authz/model/services/README.md`, and verify links resolve cleanly.

## 5. Verification Suite

- [x] 5.1 Run `openspec validate --all --strict`, `make mocks`, `make build`, `go vet ./...`, `make lint`, and `make test` (`go test -short -race ./...`), and verify zero failures.

## Implementation Notes

_(Record deviations from this plan during implementation.)_
