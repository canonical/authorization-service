# Tasks

## 1. Protobuf Resource Event Schema (`api/proto/v1`, `api/v1`)

- [ ] 1.1 Add `ResourceEventOp`, `ResourceLifecycleEvent`, and `repeated ResourceLifecycleEvent resource_events = 10` in `api/proto/v1/messages.proto`, and verify `make protogen && make protogen-client` succeed.

## 2. Database Migration (`migrations`)

- [ ] 2.1 Create `migrations/00005_resource_event_backfiller.sql` adding `system_role_templates`, `roles.is_system`, `authorization_backfill_mapping`, `authorization_backfill_role_mapping`, and `authorization_resources`, and verify up/down migrations pass in `tests/integration/migrations/`.

## 3. Seed Models and Offline Validation (`internal/model/rules`, `internal/service/rules`, `cmd/authz`)

- [ ] 3.1 Add `SeedBackfill` structs and YAML unmarshaling (`snake_case` and `camelCase`) in `internal/model/rules/seed.go`, and verify unit tests in `internal/model/rules/rule_test.go` pass.
- [ ] 3.2 Update `ValidateSeedFile` in `internal/service/rules/seeder.go` and model cross-validation in `cmd/authz/` to validate `backfill` syntax, `{admin, editor, viewer}` role keys, namespace alignment, and assignable OpenFGA relations, verified by `internal/service/rules/seeder_test.go`.

## 4. Backfill and Resource Repositories (`internal/repository`)

- [ ] 4.1 Extend `internal/repository/rules_seed.go` to replace `authorization_backfill_mapping` and `authorization_backfill_role_mapping` atomically during `RuleSeeder` runs, verified by `internal/repository/rules_seed_test.go`.
- [ ] 4.2 Add `EnsureSystemRoles`, backfill mapping lookup, `authorization_resources` upsert/delete/scan, and object-wide tuple lookup/cleanup in `internal/repository/management.go` and `internal/repository/permission_work.go`, verified by unit tests in `internal/repository/`.

## 5. Listener Validation and System Role Protection (`internal/service/listen`, `internal/service/management`)

- [ ] 5.1 Update `internal/service/listen/validator.go` to validate `resource_events` (`CREATED`, `DELETED`), `tenant` presence when multitenancy is enabled, and scoped `<service>/*` namespace isolation, verified by `internal/service/listen/validator_test.go`.
- [ ] 5.2 Update `internal/service/management/service.go` to call `EnsureSystemRoles` on `ListRoles` and reject rename or delete on `is_system = true` roles, verified by `internal/service/management/service_test.go`.

## 6. Worker Backfill Expansion, Chunking, and Metrics (`internal/metrics`, `internal/service/worker`)

- [ ] 6.1 Update `internal/service/worker/applier.go` to chunk OpenFGA `Write` requests into batches of at most 100 tuples, verified by unit tests in `internal/service/worker/applier_test.go`.
- [ ] 6.2 Update `internal/service/worker/processor.go` and `internal/metrics/` to expand `CREATED` events, purge all object tuples on `DELETED` events, and emit resource-event metrics, verified by `internal/service/worker/processor_test.go`.

## 7. Operator Backfill Replay CLI (`cmd`)

- [ ] 7.1 Create `cmd/backfill.go` (`authorization-service backfill --service <slug> [--tenant <t>] [--batch-size <n>]`) streaming `authorization_resources` into chunked `permission_update_work` rows, and verify `cmd/backfill_test.go` passes.

## 8. Documentation and Rollout (`README.md`, `authz/model/services/README.md`)

- [ ] 8.1 Document the `rules.yaml` `backfill` block, `ResourceLifecycleEvent` ingestion contract, system-role behavior, and `authorization-service backfill` CLI usage in `authz/model/services/README.md`, `README.md`, and `LOCAL_DEVELOPMENT.md`.

## 9. End-to-End Integration Testing (`tests/integration`)

- [ ] 9.1 Add testcontainers integration tests in `tests/integration/seeding/seeding_test.go` and `tests/integration/worker/backfill_test.go` covering `seed` backfill persistence, `CREATED` creator + `admin`/`editor`/`viewer` tuple materialization, `> 100`-tuple chunked writes, `DELETED` full cleanup (including manual UI grants), cross-service namespace rejection, and `backfill` CLI replay.

## 10. Verification Suite

- [ ] 10.1 Run `openspec validate --all`, `make mocks`, `make build`, `go vet ./... && make lint`, `go test -short -race ./...`, and `go test -v -race -tags integration ./tests/integration/...`, confirming zero failures.

## Implementation Notes

- Record any deviations discovered during implementation here.
