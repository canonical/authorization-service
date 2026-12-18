# Tasks

## 1. Permissions helpers

- [x] 1.1 Add `CanonicalGroupUUID(id string) (string, bool)` and `ValidateGroupUUID(id string) bool` to `internal/model/permissions/management.go`, mirroring `ParseRoleUUID`.
- [x] 1.2 Add unit tests in `internal/model/permissions/work_test.go` for canonical normalization, rejection of non-UUIDs, and case/spelling handling.

## 2. External authorization service

- [x] 2.1 Update `buildGroupContextualTuples` in `internal/service/authz/external.go`: replace `ValidateSubjectID` (formerly `ValidateGroupID`) with `CanonicalGroupUUID`; normalize each entry before dedup; skip empty entries first; use canonical value for `seen` key and emitted `Object`; evaluate `maxContextualGroups` on unique canonical entries.
- [x] 2.2 Update `internal/service/authz/external_test.go` fixtures (`g-eng`, `g-ops`, etc.) to canonical UUIDs.
- [x] 2.3 Update integration tests under `tests/integration/check/` group fixtures to canonical UUIDs.
- [x] 2.4 Verify `client/v1/sts/token_test.go` group fixtures: N/A (tests protojson transport decoding only; no change needed).

## 3. ReBAC management service

- [x] 3.1 Remove the `isValidGroupID` wrapper in `internal/service/management/service.go` and its wrapper test in `service_test.go`.
- [x] 3.2 Update `authenticate` to store normalized lowercase UUIDs in `caller.groups`.
- [x] 3.3 Update `buildContextualTuples` to normalize token groups via `CanonicalGroupUUID`, deduplicate after normalization, and use canonical value for `seen` and emitted `Object`.
- [x] 3.4 Switch `isValidGroupID` call sites in `internal/service/management/grpc.go` (~596, 874, 910, 943) to `ValidateGroupUUID`; return `400`/`InvalidArgument`.
- [x] 3.5 Update `internal/service/management/service_test.go` and `grpc_test.go` fixtures and expectations.
- [x] 3.6 Update `tests/integration/management/management_test.go` fixtures (`g-ops`, `g-admins`, `g-other-admins`) to canonical UUIDs.
- [x] 3.7 Add regression test for mixed-case token group against canonical path id in read gate.

## 4. Specs and docs

- [x] 4.1 Sync delta specs to main specs (`external-authorization`, `rebac-management-api`).
- [x] 4.2 Update `openspec/specs/external-authorization/spec.md` group scenarios to UUID fixtures and strict enforcement.
- [x] 4.3 Add "Canonical Group Identifiers" requirement to `openspec/specs/rebac-management-api/spec.md` mirroring role requirement.
- [x] 4.4 Update `tests/integration/check/check_integration_test.md` group fixtures and scenarios to canonical UUIDs.

## 5. Verification

- [x] 5.1 Run `make mocks`, `make build`, `go vet ./...`, `make lint`, `make test`, and `make test-int`.
- [x] 5.2 Run `openspec validate --all --strict`.
