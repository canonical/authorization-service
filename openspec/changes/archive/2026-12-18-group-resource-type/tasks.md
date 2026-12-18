# Tasks

## 1. Authorization Model & Hook-Service Rules (`authz/model/`)

- [x] 1.1 Create `authz/model/services/hook-service/hook-service.fga` with `extend type group` (`can_delete`, `can_edit`, `can_view ... or member`) and register it in `authz/model/fga.mod`.
- [x] 1.2 Add the `group` `backfill` block (`admin: [can_delete]`, `editor: [can_edit]`, `viewer: [can_view]`) and bump `revision` in `authz/model/services/hook-service/rules.yaml`, keeping `/api/v0/authz/groups*` route rules unchanged.

## 2. Persisted Guard & ModelInspector (`internal/model/permissions/`)

- [x] 2.1 Replace `ValidatePersistedObject` with relation-aware `ValidatePersistedTuple(relation, object)` in `internal/model/permissions/work.go` (calling `isEphemeralRelation` to block `(group:*, member)` and enforcing `ValidateGroupUUID`), enforce `ValidateGroupUUID` in `ValidateObject`, and update unit tests in `work_test.go` and `management_test.go`.
- [x] 2.2 Remove `"group"` from `isReservedCoreType` and exclude contextual-only `("group", "member")` in `internal/model/permissions/model_inspector.go`, adding unit tests in `model_inspector_test.go` covering catalog discovery, grant checks, and concentric expansion for `group`.

## 3. Seeder & Ingestion Validation (`internal/service/rules/`, `internal/service/listen/`)

- [x] 3.1 Remove `"group"` from `disallowedBackfillTypes` and reject `member` for `group` in `internal/service/rules/seeder.go`, updating unit tests in `seeder_test.go` and `internal/service/authz/model_validator_test.go`.
- [x] 3.2 Update `internal/service/listen/validator.go` to call `permissions.ValidatePersistedTuple` and update unit tests in `validator_test.go` covering `(group:*, member)` rejection, non-UUID rejection, and `(group:<uuid>, can_view|can_edit|can_delete)` acceptance.

## 4. Repository Cleanup (`internal/repository/`)

- [x] 4.1 Add `DeleteGroupSubjectTuples(ctx, groupID)` to `ResourceWorkRepository` and `PostgresPermissionWorkRepository` in `internal/repository/permission_work.go` deleting `group_roles` and subject-side `authorization_tuples` rows in one transaction, with unit tests in `permission_work_test.go`.

## 5. Worker Cleanup & Tuple Planning (`internal/service/worker/`)

- [x] 5.1 Update `internal/service/worker/applier.go` to cache `ReadAuthorizationModel` once, include `group` in role cleanup (`ReadRoleTuples`), add `ReadGroupSubjectTuples(ctx, groupID)` over shared helpers, and add unit tests in `applier_test.go`.
- [x] 5.2 Update `internal/service/worker/processor.go` (`TupleApplier`, `buildTuplePlan`, `drainObjectTuples`) to use `permissions.ValidatePersistedTuple`, drain both object-side and subject-side tuples on `DELETED group:<id>` under the shared `remainingBatches` budget, and call `DeleteGroupSubjectTuples` after subject drain completes, with unit tests in `processor_test.go`.

## 6. Management API Group Gates (`internal/service/management/`)

- [x] 6.1 Update `internal/service/management/grpc.go` and `internal/service/management/service.go` to add `authStrictTenant`, replace interim `requireGroupRead`/`requireAdmin` checks on `ListGroupRoles`, `AssignGroupRole`, `RemoveGroupRole`, and `ListGroupPermissions` with OpenFGA `can_view`/`can_edit` checks on `group:{group_id}`, remove obsolete helpers/fields, and add unit tests in `grpc_test.go` and `service_test.go`.

## 7. Integration Tests (`tests/integration/`)

- [x] 7.1 Add PostgreSQL integration coverage in `tests/integration/seeding/seeding_test.go` for seeding `hook-service` `group` backfill mappings and rejecting conflicting `group` ownership.
- [x] 7.2 Add PostgreSQL + OpenFGA integration coverage in `tests/integration/worker/backfill_test.go` for `CREATED group:<uuid>` backfill, `DELETED group:<uuid>` full object+subject+`group_roles` cleanup, and soft-deleting a role with `role -> group` grants.
- [x] 7.3 Update `tests/integration/management/management_test.go` for `/api/v1/permissions` (`group` without `member`), `can_view`/`can_edit` authorization on `/api/v1/groups/{id}/{roles,permissions}` (including contextual `member`), and strict `jwt.tenant_id` rejection.

## 8. Documentation

- [x] 8.1 Update `authz/model/services/README.md`, `README.md`, and `LOCAL_DEVELOPMENT.md` to document `hook-service.fga` extending `type group`, the `group` backfill mapping, subject-side cleanup, and the staged rollout before flipping `/api/v0/authz/groups*` route rules.

## 9. Verification Suite

- [x] 9.1 Run `openspec validate --all --strict` with zero failures.
- [x] 9.2 Run `make mocks` and `make build` with zero errors.
- [x] 9.3 Run `go vet ./...` and `golangci-lint run --new-from-rev=origin/main` with zero new issues.
- [x] 9.4 Run `make test` (`go test -short -race ./...`) with zero failures or race diagnostics.
- [x] 9.5 Run integration tests (`tests/integration/seeding`, `tests/integration/worker`, `tests/integration/management`) with zero failures.
