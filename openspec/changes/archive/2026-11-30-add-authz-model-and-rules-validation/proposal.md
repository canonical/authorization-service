# Proposal

## Why

Federated services onboard to Authorization-service by contributing both an OpenFGA model module (`authz/model/fga.mod` + `*.fga`) and route protection rules (`authz/model/services/<service>/rules.yaml`). Today, `seed validate` validates `rules.yaml` syntax offline, but there is no offline validation for the modular OpenFGA model (`authz write-model` always requires a store ID and live OpenFGA server), no check for namespace scoping (`serviceSlug/type`) or whitespace in route paths, and no cross-check verifying that types and permissions referenced by `rules.yaml` actually exist in the compiled OpenFGA model. Misaligned models and route rules are only caught at runtime.

## What Changes

- Add an offline `authz validate` CLI subcommand (with optional `--dir` / `-d` flag, defaulting to embedded `authz/model`) that compiles and validates the modular OpenFGA model, flags orphan `*.fga` modules missing from `fga.mod`, validates `rules.yaml` files, and cross-checks route rule types and permissions against the compiled OpenFGA model.
- Add `--dry-run` and `--dir` / `-d` (valid only with `--dry-run`) to `authz write-model`, making `<store-id>` and OpenFGA configuration optional in dry-run mode and executing the same validation pipeline as `authz validate` (mirroring `seed` and `seed validate`).
- Strengthen `rules.yaml` validation (shared by `seed validate`, `seed --dry-run`, `authz validate`, and `authz write-model --dry-run`) to reject whitespace in `match` paths, enforce scoped type namespace alignment (`<serviceSlug>/<type>` and `<tenant>/<serviceSlug>/<type>`), and report all validation issues rather than stopping at the first error.
- Update `.github/workflows/validate-rules.yaml` to trigger on `fga.mod` and `*.fga` changes as well as `rules.yaml`, running `authz validate` in CI, and update `authz/model/services/README.md`.

## Capabilities

### New Capabilities
- `authz-model-and-rules-validation`: Offline validation of the modular OpenFGA authorization model, route rules syntax/namespace scoping, orphan `.fga` detection, and cross-validation between route rules and the compiled OpenFGA model via `authz validate` and `authz write-model --dry-run`.

### Modified Capabilities
- `command-config-validation`: Exempt `authz validate` and `authz write-model --dry-run` from requiring OpenFGA or environment configuration.

## Impact

- Affected packages: `cmd/authz`, `cmd` (`seed`), `internal/service/rules`, `internal/service/authz` (or `internal/model`), `.github/workflows/validate-rules.yaml`, `authz/model/services/README.md`.

## Non-goals

- Adding the gRPC endpoint for dynamic rules ingestion/validation or remote rule management CLI commands (deferred to a follow-up change for Issue #126).
- Modifying database schemas, migrations, or runtime `ExternalAuthzService` evaluation.

## Success Metrics

- 100% of federation PRs touching `fga.mod`, `*.fga`, or `rules.yaml` are validated offline in CI before merge.
- Zero runtime authorization failures caused by typos in `object_resource_type`, `user_resource_type`, or `permission` between `rules.yaml` and `*.fga`.
- `authz validate` and `authz write-model --dry-run` succeed with zero external dependencies or environment variables configured.
