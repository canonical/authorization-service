# Design

## Context

`authorization-service` embeds both the modular OpenFGA model (`authz/model/fga.mod`, `core/*.fga`, `services/*/*.fga`) and route protection rules (`authz/model/services/*/rules.yaml`) via `authz/model/embed.go` (`model.ModelFS`).

Currently:
- `cmd/seed.go` provides `seed validate` and `seed --dry-run`, which run offline using `rules.ValidateSeedFile` without DB or env config, and `.github/workflows/validate-rules.yaml` runs `go run main.go seed validate`.
- `cmd/authz/write-model.go` compiles `fga.mod` + `*.fga` via `compileModularModel()` (hardcoded to `model.ModelFS`), always requires `<store-id>` (`cobra.ExactArgs(1)`), and always loads `config.ComponentOpenFGAModelWriter`.
- `ValidateSeedFile` in `internal/service/rules/seeder.go` returns on the first error, does not check whitespace in `match`, does not enforce `serviceSlug/type` namespace scoping, and does not cross-check against the OpenFGA model.

## Goals / Non-Goals

**Goals:**
- Provide `authz validate [--dir]` and `authz write-model --dry-run [--dir]` with exact ergonomic parity to `seed validate` / `seed --dry-run`.
- Keep `cmd/authz/` thin by placing model compilation, orphan `.fga` detection, and cross-validation logic in `internal/service/` (respecting `AGENTS.md` §1.2 dependency direction).
- Upgrade `ValidateSeedFile` to check whitespace, enforce 2-segment and 3-segment scoped namespace alignment, and collect all validation issues.
- Update `.github/workflows/validate-rules.yaml` and `authz/model/services/README.md`.

**Non-Goals:**
- Dynamic gRPC ingestion/validation endpoints (tracked separately for the next iteration of Issue #126).
- Database schema changes or migrations (none required).

## Decisions

### 1. Package Placement & Separation of Concerns

```mermaid
flowchart TD
    CLI_AUTHZ["cmd/authz/validate.go & write-model.go"] --> MV["internal/service/rules (or model validator)"]
    CLI_SEED["cmd/seed.go (seed / seed validate)"] --> RV["internal/service/rules/seeder.go"]
    MV --> FGA["CompileModularModelFromFS(fsys)"]
    MV --> RV
    MV --> XC["CrossValidateRulesWithModel(model, seedFiles)"]
```

- **Decision**: Extract `CompileModularModelFromFS(fsys fs.FS) (*openfgav1.AuthorizationModel, *openfga.WriteAuthorizationModelRequest, error)` and `FindOrphanFGAFiles(fsys fs.FS, modFile) ([]string, error)` into `internal/service/rules/` (or a dedicated `internal/service/authz/model_validator.go` file in `internal/service/authz` — note `internal/service/authz` already imports `internal/service/rules`, so placing `model_validator.go` in `internal/service/authz` avoids any new package and respects the existing `authz -> rules` import direction!).
- **Alternative considered**: Keeping `compileModularModel()` in `cmd/authz/write-model.go`. Rejected because `cmd/` should remain a thin CLI wrapper and unit testing/reusing validation across layers is cleaner in `internal/service/`.

### 2. Scoped Resource Type Validation (`serviceSlug/type` and `<tenant>/<serviceSlug>/<type>`)

- **Decision**: Add `validateResourceTypeScope(serviceSlug, resourceType string) error` called for both `ObjectResourceType` and `UserResourceType`:
  - Split on `/`:
    - 1 part (`type`): unscoped global/core type — valid (must be non-empty).
    - 2 parts (`<slug>/<type>`): valid iff `<slug> == serviceSlug` and `<type> != ""`.
    - 3 parts (`<tenant>/<slug>/<type>`): valid iff `<tenant> != ""`, `<slug> == serviceSlug`, and `<type> != ""`.
    - `>= 4` parts or any empty segment: invalid.
- **Trade-off**: Allowing unscoped types (1 part) is required for backward compatibility with core types (`user`, `role`, `service`) and shared unscoped types (`tenant`, `domainAdmin`, `testGroup`).

### 3. Multi-Error Collection in `ValidateSeedFile`

- **Decision**: Introduce a structured `ValidationError` / `ValidationErrors` (implementing `error` via `errors.Join` or formatted multi-line output) in `internal/service/rules/` so `ValidateSeedFile` accumulates all violations per file instead of returning on the first failure.
- **Trade-off**: Callers expecting `error` (`seed`, `seed validate`, tests) continue to work with zero breaking API changes, while CI logs and future gRPC endpoints get complete, actionable diagnostics.

### 4. Cross-Validation Semantics (`rules.yaml` <-> Compiled OpenFGA Model)

- **Decision**: Build a lookup map `map[typeName]map[relationName]struct{}` from the compiled `*openfgav1.AuthorizationModel`'s `TypeDefinitions`. For each tuple in each `SeedFile`:
  1. Resolve `userResourceType` (exact match; if 3-segment `<tenant>/<slug>/<type>` and not found literally, fall back to `<slug>/<type>`). Verify type exists.
  2. Resolve `objectResourceType` (same exact-then-fallback resolution). Verify type exists.
  3. Verify `permission` exists as a relation key in `typeDef.Relations` for the resolved `objectResourceType`.
- **Why not check `DirectlyRelatedUserTypes`?** Computed relations (e.g., `define can_view: viewer or editor`) have no direct user type restrictions on the outer relation; checking type existence + relation existence catches all typos and missing definitions with zero false positives on computed relations.

### 5. `authz write-model` Argument & Flag Handling

- **Decision**: Change `writeModelCmd.Args` from `cobra.ExactArgs(1)` to `cobra.MaximumNArgs(1)` and validate inside `writeModel`:
  - If `--dry-run`: delegate directly to `runAuthzValidate(cmd, args)` (no `<store-id>` required, no `config.LoadConfigFor`).
  - If not `--dry-run`: reject if `--dir` was explicitly set; require `len(args) == 1` (`<store-id>`); proceed with `config.LoadConfigFor(cmd, config.ComponentOpenFGAModelWriter, ...)` and `WriteAuthorizationModel`.

## Security, Performance, Observability & Migration Considerations

- **Security**: Offline validation never reads secrets, credentials, or connects to external services. Enforcing `serviceSlug/type` namespace scoping prevents a federated service from accidentally declaring scoped types belonging to another service.
- **Performance**: Model compilation and rule validation operate on in-memory embedded or local files in milliseconds.
- **Observability**: `authz validate` and `authz write-model --dry-run` build a structured `slog.Logger` from CLI `--log-level` / `--log-format` flags (reusing the same `SetupLogger` pattern as `cmd/seed.go`).
- **Migration**: Zero database migrations; fully backward compatible with existing `seed validate`, `seed --dry-run`, and `authz write-model <store-id>`.
