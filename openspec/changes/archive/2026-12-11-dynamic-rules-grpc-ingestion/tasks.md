# Tasks

## 1. API and Authorization Model

- [x] 1.1 Keep `RuleIngestionService` credential-free in `api/proto/v1/rules.proto`. Add optional `force` to `IngestServiceRulesRequest` and `repeated string warnings` to `IngestServiceRulesResponse`. Do not add `google.api.http` annotations. Regenerate `api/v1/rules.pb.go`, `api/v1/rules_grpc.pb.go`, `api/v1/rules.pb.gw.go`, and the OpenAPI output with `make protogen`. Test: `make protogen` completes and produces no uncommitted diff.
- [x] 1.2 Remove the `can_manage_rules` relation from `authz/model/core/core.fga`. Keep the existing ext_authz relations unchanged. Test: run the authorization model validation tests and confirm that rule ingestion adds no model requirement.

## 2. Database and Repository

- [x] 2.1 Add `migrations/00006_add_authorization_rule_match.sql` with `authorization_rule.match`. Use the existing `federated_service.description` column. Test in `tests/integration/migrations/`: use testcontainers PostgreSQL, apply all migrations, verify existing rows remain readable, and verify new rules receive an empty `match` default.
- [x] 2.2 Update `internal/repository/rules_seed.go` to persist and read `description` and `match`, upsert the service, lock the service row, replace rule sets transactionally, and return the active revision. Order rules and tuples deterministically by stable columns, not random UUIDs. Add a query that returns active rule metadata for other services for overlap warnings. Test in `tests/integration/rules_ingest/`: use testcontainers PostgreSQL and cover insert, replace, rollback, revision read, deterministic `GetServiceRules` output, and cross-service overlap metadata.
- [x] 2.3 Document in `internal/repository/rules.go` and `internal/service/rules/resolver.go` that candidate lookup is global and that the deployment manager owns cross-service path partitioning. Test: existing candidate lookup and resolver tests pass without a service filter.

## 3. Validation

- [x] 3.1 Fix `ValidateSeedFile` in `internal/service/rules/seeder.go` so a priority error does not discard other violations. Test in `internal/service/rules/seeder_test.go`: cover both priority bounds and a rule set that also has an invalid method.
- [x] 3.2 Remove duplicate syntax, priority, and namespace checks from `CrossValidateRulesWithTypeRelations` in `internal/service/rules/cross_validate.go`. Make `CrossValidateRulesWithModel` in `internal/service/authz/model_validator.go` delegate to the same live-model validation path. Test in both packages: one violation produces one entry, and offline and gRPC validation return the same result.
- [x] 3.3 Verify natural revision comparison in `internal/service/rules/seeder.go` for `1.0.0`, `1.0.0-1`, `1.0.0-alpha`, and `1.0.0-alpha.1`. Test in `internal/service/rules/seeder_test.go`.
- [x] 3.4 Add advisory overlap detection in `internal/service/rules/cross_validate.go` or a new `internal/service/rules/overlap.go`. Compare incoming rules with other services' active rules by method, static prefix, and segment count. Return exact collisions and potential overlaps. Never reject on overlap. Test in `internal/service/rules/overlap_test.go`: exact collision, template overlap, wildcard overlap, different methods, different services, and no overlap.

## 4. gRPC Service and CLI

- [x] 4.1 Update `internal/service/rules/grpc.go` to remove STS, OIDC, and OpenFGA authorization dependencies. Process requests without credentials for any service slug. Keep validation, dry-run, rollforward, retrieval, and legacy-empty-match behavior. Add `force` handling that bypasses only the revision check and returns a `forced overwrite` warning. Return overlap warnings without blocking the write. Log request ID, service, revision, result, warning count, and peer. Do not log a caller subject. Test in `internal/service/rules/grpc_test.go`: unauthenticated success, any-service-slug success, no authorization call, validation failure with no mutation, forced overwrite, invalid forced request, overlap warnings, dry run, retrieval, and legacy-row `FailedPrecondition`.
- [x] 4.2 Update `internal/service/rules/interfaces.go` and `internal/service/rules/mocks/mock_ingest.go` to remove unused authentication and authorization interfaces. Use the generated mocks in `internal/service/rules/grpc_test.go` or remove the unused directive. Test: `make mocks` and `go test ./internal/service/rules/...` pass.
- [x] 4.3 Update `internal/metrics/rules.go` to record `authz_rule_ingest_total{result}` with `applied`, `skipped`, `validated`, `invalid`, and `error`. Do not add a `service` label. Test in `internal/metrics/rules_test.go`: the metric has only the `result` label.
- [x] 4.4 Update `server/grpc/server.go`, `config/helper.go`, and `cmd/serve.go` to construct and register the credential-free ingestion service without changing ext_authz wiring. Test in `server/grpc/server_test.go` and `config/helper_test.go`: the service starts without rule-ingestion STS or OpenFGA authorization dependencies.
- [x] 4.5 Update `cmd/authz/rules.go` to remove token flags and STS exchange. Keep `--grpc-addr`, `--service`, and `--file`. Add `--force` to `apply`, print status and warnings, and do not add TLS options. Test in `cmd/authz/rules_test.go`: apply and get send no credentials, `--force` sets the request flag, warnings print and exit zero, an unreachable address returns an error, and an invalid local file sends no request.

## 5. Integration and Isolation Tests

- [x] 5.1 Rewrite `tests/integration/rules_ingest/rules_ingest_test.go` to use `suite.NewTestPostgres` with the noop tracer and a real OpenFGA testcontainer, following the setup pattern in `tests/integration/check/`. Cover credential-free ingestion, any-service-slug access, validation, forced overwrite of seed-written rules, invalid forced requests, overlap warnings, no-overlap responses, dry run, retrieval, legacy empty match, concurrent writers, and all-violations reporting. Call `require` only from the test goroutine.
- [x] 5.2 Add migration coverage in `tests/integration/migrations/` for the new columns and legacy empty-match behavior. Use testcontainers PostgreSQL.
- [x] 5.3 Add `server/rest/gateway_test.go` coverage that `IngestServiceRules` and `GetServiceRules` return HTTP 404 through the REST gateway.
- [x] 5.4 Verify no public or REST route exposes rule ingestion in `k8s/authorization-service/routes.yaml`, `k8s/istio/policies.yaml`, and `terraform/authorization-service.tf` (in phase 1 `RuleIngestionService` intentionally shares the internal `serve` gRPC port with `ext_authz` until application-level authorization is added).

## 6. Documentation and Rollout

- [x] 6.1 Update `authz/model/services/README.md`: remove `can_manage_rules` grants and token examples. Document the private network boundary, the admin-only setup, the deployment manager as sole dynamic writer, path-partitioning responsibility, credential-free calls, and phase-2 Juju integration. State explicitly that a higher seed revision can replace dynamic rules, that `authz rules apply --force` lets the deployment manager overwrite seed-written rules, that force bypasses only the revision check, and that overlap warnings are advisory. State that phase 1 has no TLS and must use a private network.
- [x] 6.2 Update `API.md` with `IngestServiceRules` and `GetServiceRules`, their request and response fields, the `force` flag, `warnings`, status values, error codes, and the private-network contract. State that REST does not expose them.
- [x] 6.3 Document rollout in `authz/model/services/README.md`: apply the migration, establish deployment-manager network access, deploy the service, re-seed or re-apply legacy services, and verify credential-free gRPC access, overlap warnings, forced overwrite, and REST 404 responses. Explain that the migration cannot reconstruct `match` for existing rows and that `GetServiceRules` returns `FailedPrecondition` until the service is re-seeded or re-applied.

## 7. Verification

- [x] 7.1 Run `openspec validate dynamic-rules-grpc-ingestion --strict` and require zero failures. Run `openspec validate --all --strict` and require no new failures. Record any pre-existing failures separately.
- [x] 7.2 Run `make mocks` and require generated mocks to match the interfaces.
- [x] 7.3 Run `make build` and require zero errors.
- [x] 7.4 Run `go vet ./...` and `make lint`, and require zero new issues.
- [x] 7.5 Run `make test` and require all unit tests to pass with the race detector.
- [x] 7.6 Run `make test-int` with Docker and require all integration tests to pass, including `tests/integration/rules_ingest/`, `tests/integration/migrations/`, and `tests/integration/check/`.
- [x] 7.7 Verify that a private-network request without credentials succeeds, overlap warnings appear for a known conflict, `force` overwrites seed-written rules, and no public or REST route exposes rule ingestion.
- [x] 7.8 Archive `dynamic-rules-grpc-ingestion` after implementation and before merge so the OpenSpec check passes.

## Implementation Notes

- Planning change: phase 1 uses private-network access only. Application authentication, caller audit, TLS, and per-service authorization moved out of scope. Juju service integration is phase 2.
- Added advisory overlap warnings and an explicit `force` path so the deployment manager can overwrite seed-written rules.
- Deterministic candidate ordering: `FindCandidates` orders matching candidates by `segment_count DESC, priority ASC, length(static_prefix) DESC, s.slug ASC, r.match ASC, r.id ASC` so re-ingesting colliding rules with new random UUIDs never flips the winning rule.
- Verification: `openspec validate --all --strict` (`13 passed, 0 failed`), `make mocks`, `make build`, `go vet ./...`, `golangci-lint run --new-from-rev=origin/docs/resource-event-backfiller-spec` (`0 issues`), `make test` (`go test -short -race ./...`), Podman integration tests (`./tests/integration/rules_ingest`, `./tests/integration/migrations`, `./tests/integration/check`, `./tests/integration/seeding` with `-race`), and `trivy fs --scanners vuln --severity HIGH,CRITICAL .` (`0 vulnerabilities`) all pass.