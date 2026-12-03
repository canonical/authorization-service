# Tasks

## 1. Strengthen Route Rules Validation (`internal/service/rules`)

- [x] 1.1 Update `internal/service/rules/seeder.go` to:
  - Reject spaces and tabs in `match` paths.
  - Validate scoped `objectResourceType` and `userResourceType` namespace alignment (`type` unscoped, `<serviceSlug>/<type>`, and 3-segment multitenant `<tenant>/<serviceSlug>/<type>`, rejecting mismatched slugs, empty segments, or `>= 4` segments).
  - Collect and return all validation errors per `SeedFile` (via a structured `ValidationErrors` type implementing `error`) instead of returning on the first error.
  - **Testing**: Add/update unit tests in `internal/service/rules/seeder_test.go` covering whitespace rejection, unscoped types, 2-segment valid/invalid scoped types, 3-segment valid/invalid multitenant scoped types, malformed slash forms, and multi-error aggregation.

## 2. OpenFGA Modular Model Compilation, Orphan Detection & Cross-Validation (`internal/service/authz`)

- [x] 2.1 Add `internal/service/authz/model_validator.go` providing:
  - `CompileModularModelFromFS(fsys fs.FS) (*openfgav1.AuthorizationModel, *openfga.WriteAuthorizationModelRequest, error)` (generalizing the logic currently in `cmd/authz/write-model.go`).
  - `FindOrphanFGAFiles(fsys fs.FS, modFile *transformer.ModFile) ([]string, error)` to detect `*.fga` files under `core/` or `services/` not listed in `fga.mod`.
  - `CrossValidateRulesWithModel(authModel *openfgav1.AuthorizationModel, seedFiles []rules.SeedFile) error` checking that every tuple's `userResourceType` and `objectResourceType` (with 3-segment `<tenant>/<serviceSlug>/<type>` fallback to `<serviceSlug>/<type>`) exist as types in the compiled model and `permission` exists as a relation on `objectResourceType`, collecting all violations.
  - `ValidateModelAndRulesFS(fsys fs.FS, logger *slog.Logger) error` orchestrating model compilation, orphan detection, `rules.LoadSeedFilesFromFS` + `rules.ValidateSeedFile`, and cross-validation.
  - **Testing**: Add unit tests in `internal/service/authz/model_validator_test.go` using `fstest.MapFS` covering valid embedded `model.ModelFS`, invalid `fga.mod`, syntax-broken `.fga`, orphan `.fga`, unknown `objectResourceType`, unknown `userResourceType`, unknown `permission`, and 3-segment tenant prefix fallback. (No external dependencies; integration tests with testcontainers are not applicable for offline validation.)

## 3. CLI Commands: `authz validate` and `authz write-model --dry-run` (`cmd/authz`)

- [x] 3.1 Add `cmd/authz/validate.go` implementing `authz validate` with `--dir` / `-d` flag (defaulting to embedded `model.ModelFS`, physical `os.DirFS(dir)` when specified), running offline without `config.LoadConfigFor` using a CLI-flag-only logger (`SetupLogger` from `--log-level` / `--log-format`), and register it in `cmd/authz/authz.go`.
- [x] 3.2 Update `cmd/authz/write-model.go` to:
  - Reuse `authzservice.CompileModularModelFromFS(model.ModelFS)` instead of the local `compileModularModel()`.
  - Add `--dry-run` and `--dir` / `-d` flags.
  - Change `Args` to `cobra.MaximumNArgs(1)`: when `--dry-run` is set, delegate directly to `runAuthzValidate` (no `<store-id>` or OpenFGA config required); when `--dry-run` is false, reject `--dir` if explicitly set and require `<store-id>`.
  - **Testing**: Add unit tests in `cmd/authz/validate_test.go` and update `cmd/authz/write_model_test.go` covering `authz validate` (embedded + `--dir` success/failure), `authz write-model --dry-run` (embedded + `--dir` without env vars or `<store-id>`), `authz write-model --dir` without `--dry-run` error, and `authz write-model` without `<store-id>` or `--dry-run` error.

## 4. CI Workflow & Documentation

- [x] 4.1 Update `.github/workflows/validate-rules.yaml` to trigger on `authz/model/fga.mod`, `authz/model/**/*.fga`, and `authz/model/services/*/rules.yaml` and run `go run main.go authz validate` (alongside `go run main.go seed validate` or as the unified check).
- [x] 4.2 Update `authz/model/services/README.md` to document `authz validate`, `authz write-model --dry-run`, the scoped/multitenant type rules, and OpenFGA cross-validation.

## 5. Verification Suite

- [x] 5.1 Run `openspec validate --all` (0 failures).
- [x] 5.2 Run `make mocks` and `make build` (clean compile).
- [x] 5.3 Run `go vet ./...` and `make lint` (0 new issues).
- [x] 5.4 Run `make test` (`go test -short -race ./...` — 0 failures, 0 race diagnostics).
- [x] 5.5 Smoke-test `./bin/app authz validate`, `./bin/app authz write-model --dry-run`, and `./bin/app seed validate` with an empty environment (`env -i ./bin/app authz validate`).

## Implementation Notes

- Renamed `.github/workflows/validate-rules.yaml` to `.github/workflows/validate-authz.yaml` and ordered `go run main.go seed validate` ahead of `go run main.go authz validate` so `rules.yaml` syntax errors surface immediately even if `fga.mod` fails to compile.
- Hardened validation per PR #133 review: nested wildcard/placeholder error checks to prevent duplicate errors, switched `match` whitespace check to `unicode.IsSpace`, rejected whitespace and OpenFGA delimiters (`:`, `#`) in resource type segments, guarded 3-segment fallback against empty/malformed tenant prefixes, preserved orphan `.fga` diagnostics on YAML load failure, and added nil-check in `FindOrphanFGAFiles`.
