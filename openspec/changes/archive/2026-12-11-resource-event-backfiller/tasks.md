# Tasks

## 1. Protobuf Schema Updates (`api/proto/v1`, `api/v1`, `openapi`)

- [x] 1.1 Add `ResourceEventOp` (`CREATED`, `DELETED`), `ResourceLifecycleEvent` (`op`, `object` — no `actor`), and `repeated ResourceLifecycleEvent resource_events = 10` in `api/proto/v1/messages.proto`, and verify `make protogen && make protogen-client` succeed.
- [x] 1.2 Add `ListRoleTypes` (`GET /api/v1/role-types`), `GetRoleType` (`GET /api/v1/role-types/{slug}`), and `is_system` + `repeated string role_types` on `Role` in `api/proto/v1/management.proto`, regenerate stubs/OpenAPI, and verify `go build ./api/v1/...` passes.

## 2. Database Migration (`migrations`)

- [x] 2.1 Create `migrations/00005_resource_event_backfiller.sql` adding `role_types` (seeded `admin`, `editor`, `viewer`), `roles.is_system`, `role_role_types`, `role_type_mappings`, and `authorization_resources` (`PK (service, object_type, object_id, tenant)`, no `actor`), and verify up/down migrations pass in `tests/integration/migrations/`.

## 3. Seed Models and Offline Validation (`internal/model/rules`, `internal/service/rules`, `internal/service/authz`)

- [x] 3.1 Add `SeedBackfill` structs (`object_resource_type`, `role_types` relation lists; no `actor_permission`) and YAML unmarshaling (`snake_case` and `camelCase`) in `internal/model/rules/seed.go`, verified by `internal/model/rules/rule_test.go`.
- [x] 3.2 Update `ValidateSeedFile` (`internal/service/rules/seeder.go`) and cross-validation (`internal/service/authz/model_validator.go`) to enforce namespace alignment, `{"admin", "editor", "viewer"}` keys, non-empty unique relation lists, `role#assignee` OpenFGA assignability, and single-service `objectResourceType` ownership across `rules.yaml` files, verified by unit tests.

## 4. Repositories (`internal/repository`)

- [x] 4.1 Extend `internal/repository/rules_seed.go` to replace `role_type_mappings` atomically during `RuleSeeder` runs (preserving `uq_role_type_mappings_owner_rule`), verified by `internal/repository/rules_seed_test.go`.
- [x] 4.2 Add `EnsureSystemRoles` (linking `roles` and `role_role_types`), `ListRoleTypes`/`GetRoleType`, backfill join query (`roles -> role_role_types -> role_types -> role_type_mappings`), `authorization_resources` upsert/delete/scan, and object-wide tuple mirror cleanup (`DeleteObjectTuples`) in `internal/repository/`, verified by unit tests.

## 5. Listener Validation and Management Catalog/Protection (`internal/service/listen`, `internal/service/management`)

- [x] 5.1 Update `internal/service/listen/validator.go` to validate `resource_events` (`CREATED`, `DELETED`), `"type:id"` `object` syntax, and scoped `<service>/*` namespace isolation, verified by `internal/service/listen/validator_test.go`.
- [x] 5.2 Update `internal/service/management/service.go` to implement `ListRoleTypes` / `GetRoleType`, keep `ListRoles` read-only, populate `is_system` + `role_types` on `Role` responses, and reject rename or delete on `is_system = true` roles, verified by `internal/service/management/service_test.go`.

## 6. Worker Backfill Expansion, Chunking, and Metrics (`internal/metrics`, `internal/service/worker`)

- [x] 6.1 Update `internal/service/worker/applier.go` to chunk combined OpenFGA `Write` requests into sequential batches of at most 100 tuples, verified by `internal/service/worker/applier_test.go`.
- [x] 6.2 Update `internal/service/worker/processor.go` and `internal/metrics/` to expand `CREATED` events for roles only (unconditioned OpenFGA writes), verify service ownership and purge all object tuples on `DELETED` events, and emit resource-event metrics, verified by `internal/service/worker/processor_test.go`.

## 7. Operator Backfill Replay CLI (`cmd`)

- [x] 7.1 Create `cmd/backfill.go` (`authorization-service backfill --service <slug> [--tenant <t>] [--batch-size <n>]`) streaming `authorization_resources` into chunked `permission_update_work` rows, verified by `cmd/backfill_test.go`.

## 8. Documentation and Rollout (`README.md`, `authz/model/services/README.md`)

- [x] 8.1 Document the roles-only `rules.yaml` `backfill` block, `ResourceLifecycleEvent` ingestion contract, `role_types` catalog endpoints, and `authorization-service backfill` CLI usage in `authz/model/services/README.md`, `README.md`, and `LOCAL_DEVELOPMENT.md`.

## 9. End-to-End Integration Testing (`tests/integration`)

- [x] 9.1 Add testcontainers integration tests in `tests/integration/seeding/seeding_test.go` and `tests/integration/worker/backfill_test.go` covering `seed` `role_type_mappings` persistence, duplicate-owner rejection, `CREATED` role-only expansion (unconditioned), `> 100`-tuple chunked writes, `DELETED` full cleanup (including manual grants), cross-service `DELETED` rejection, `/api/v1/role-types` reads, and `backfill` CLI replay.

## 10. Verification Suite

- [x] 10.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./... && make lint`, `go test -short -race ./...`, and `go test -v -race -tags integration ./tests/integration/...`, confirming zero failures.

## Implementation Notes

- Verified after rebase onto `main`: `openspec validate --all --strict` (`12 passed, 0 failed`), `make mocks`, `make build`, `go vet ./...`, `golangci-lint run --new-from-rev=origin/main` (`0 issues`), `make test` (`go test -short -race ./...`), Podman integration suites (`migrations`, `seeding`, `management`, `worker`, `check` with `-race`), and `trivy fs --scanners vuln --severity HIGH,CRITICAL .` (`0 vulnerabilities`).
