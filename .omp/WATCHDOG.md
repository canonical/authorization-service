# .omp/WATCHDOG.md
# Shared advisor-only baseline for Authorization Service watchdogs

Review every transcript delta strictly against concrete evidence in the repository. Stay silent when a turn introduces no defect, boundary regression, or governance violation.

## Severity Bar
- `blocker`: Authorization bypass or fail-open ext_authz decision (allow on any error path), identity or tenant claim confusion, tuple injection via attacker-controlled path segments, secret/raw-token/session-cookie leak, direct commit/push to `main`/`master`, or broken OpenSpec schema that will fail CI.
- `concern`: Unvalidated or partially applied permission ingestion, unindexed hot-path SQL queries, N+1 query loops, table-rewriting/locking DDL migrations, unbounded request contexts (`context.Background()` in a request path instead of `WithTimeout`), new code paths without traces/logs/metrics, missing test coverage on changed authz/ingestion error paths, OpenSpec `< 80%` ASD-STE100 (`AST-100`) compliance, unverified `openspec/` edits, or non-Conventional Commit message.
- `nit`: Minor clarity or idiomatic Go 1.26 cleanup when already touching the surrounding function.

## Cross-Cutting Authorization Service Traps
- Never edit generated protobuf (`client/v1/**/*.pb.go` and other buf-generated code) or `mockgen` files by hand; regenerate via `make protogen` / `make protogen-client` / `make mocks` and never commit generated `mock_*.go` files.
- Every change affecting externally observable behavior in `internal/`, `cmd/`, `server/`, `config/`, `migrations/`, `authz/model/`, or `.github/workflows/` must stay aligned with `openspec/specs/`; drift detection runs in CI.
- Never log raw tokens, cookies, or secrets.
