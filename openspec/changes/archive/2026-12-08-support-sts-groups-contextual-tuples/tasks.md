# Tasks

## 1. STS `TokenClaims` Client Protobuf Contract (`client/proto/v1/sts`, `client/v1/sts`)

- [x] 1.1 Vendor `client/proto/v1/sts/token.proto`, align `sts.v1` `go_package` in `sts.proto`, run `make protogen-client`, and verify `protojson` `DiscardUnknown: true` decoding in `client/v1/sts/token_test.go`.

## 2. Core OpenFGA Model Update (`authz/model/core`)

- [x] 2.1 Update `authz/model/core/core.fga` (`group.member: [user]`, `role.assignee: [user with tenant_match, group#member with tenant_match]`, remove `owner`), and verify with `go run . authz validate` and `cmd/authz/validate_test.go`.

## 3. Envoy External Authorization Contextual Group Tuples (`internal/service/authz`)

- [x] 3.1 Update `internal/service/authz/external.go` to decode `stsv1.TokenClaims`, map `user_tenant` from `claims.GetTenantId()`, and attach deduplicated contextual group tuples (fail-closed validation), with unit tests in `internal/service/authz/external_test.go`.

## 4. Testcontainers Integration Tests (`tests/integration`)

- [x] 4.1 Update `tests/integration/check/tenant_match_test.go`, `tests/integration/worker/multitenancy_test.go`, and `tests/integration/writemodel/writemodel_test.go` to test `tenant_match` on `role:r1#assignee` and `owner`-free `core.fga` compilation.
- [x] 4.2 Extend `tests/integration/check/check_integration_test.go` and add `tests/integration/check/contextual_groups_test.go` to verify `user -> contextual group -> persistent role#assignee -> resource`, deduplication, empty groups, and fail-closed denials against OpenFGA.

## 5. Documentation and Rollout (`README.md`, `authz/model/services/README.md`)

- [x] 5.1 Document `sts.v1.TokenClaims`, contextual `group#member` evaluation, and `authz write-model` rollout ordering in `README.md` and `authz/model/services/README.md`.

## 6. Verification Suite

- [x] 6.1 Run `openspec validate --all`, `./bin/app authz validate`, `make mocks`, `make build`, `go vet ./...`, `make test`, and full `make test-int` (see Implementation Notes for local `golangci-lint` binary mismatch).

## Implementation Notes

- **Validation without trimming**: `buildGroupContextualTuples` skips exact `""` entries without calling `strings.TrimSpace`. It rejects IDs equal to `*`, IDs longer than 250 bytes, and IDs containing `#`, `:`, whitespace, or control characters (`401` / `invalid_groups_claim`, logged at `WarnContext` with `subject` and `tenant`, raw group values redacted).
- **RFC 7519 `aud`/`iat`/`exp` tolerance**: `extractJWTClaims` strips only array `aud` or fractional `iat`/`exp` via strict top-level JSON decoding (`normalizeRFC7519Claims`) that preserves duplicate-key rejection.
- **Worker condition compatibility**: `worker.Processor` resolves `tenant_match` per model type restriction (`internal/service/worker/condition.go`), verified against a real OpenFGA container in `TestWorker_OpenFGAConditionCompatibility_Integration`.
- **Local environment exceptions**: `make lint` failed locally because `golangci-lint` (`v1.64.8`, built with `go1.26.0`) cannot read `go1.27.1` export data; CI runs `make lint` under matching Go tooling. Full `make test-int` passes locally via `HostAccessPorts` on rootless Podman.
