# authz-model-and-rules-validation Specification

## Purpose

Provides deterministic, offline validation for Authorization-service's modular OpenFGA authorization model (`fga.mod` and `*.fga`) and federated service route rules (`services/*/rules.yaml`), including namespace scoping checks and cross-validation between route rules and the compiled OpenFGA model.

- **Intent & Goals**: Catch malformed models, forgotten `.fga` module declarations, invalid route syntax, cross-service namespace violations, and references to non-existent OpenFGA types or relations before merge or deployment, without requiring a live OpenFGA server, PostgreSQL database, or environment configuration.
- **Non-goals**: Runtime OpenFGA tuple evaluation, dynamic gRPC ingestion of route rules, or modifying database schemas.
- **Key Decisions**:
  - Mirror the existing `seed` / `seed validate` / `seed --dry-run` UX by adding `authz validate` and `authz write-model --dry-run` rather than introducing a separate top-level command group.
  - Support 2-segment (`<serviceSlug>/<type>`) scoped resource types alongside unscoped global types. Three-segment multitenant types are no longer accepted after removal of multitenancy (#154).
  - Collect and report all validation issues across orphan `.fga` detection, route rules loading/validation, and cross-checks rather than failing on the first error (model compilation errors stop early because cross-checking requires a compiled model).
- **Backward Compatibility**: All existing `seed validate` and `seed --dry-run` invocations remain supported and automatically inherit the stricter `rules.yaml` checks (whitespace and scoped namespace alignment). All existing embedded models and `rules.yaml` files remain valid. Three-segment multitenant resource types are no longer accepted.

## Requirements

### Requirement: Offline OpenFGA Modular Model Validation
The CLI SHALL provide an `authz validate` subcommand and an `authz write-model --dry-run` mode that compile and validate the modular OpenFGA authorization model (`fga.mod` and referenced `*.fga` modules) completely offline without requiring a store ID, OpenFGA server, database, or environment configuration.

#### Scenario: Validating embedded model and rules with authz validate
- **WHEN** a user runs `authz validate` without `--dir` and with no environment variables configured
- **THEN** the command compiles the embedded `authz/model` (`fga.mod` and all listed modules), validates all embedded `services/*/rules.yaml` files, cross-checks them against the compiled model, and exits with status 0

#### Scenario: Validating a physical directory with authz validate --dir
- **WHEN** a user runs `authz validate --dir <path>` pointing to a directory containing a valid `fga.mod`, module `.fga` files, and `services/*/rules.yaml`
- **THEN** the command validates the model and rules from `<path>` instead of the embedded filesystem and exits with status 0

#### Scenario: Validating via authz write-model --dry-run
- **WHEN** a user runs `authz write-model --dry-run` (with or without `<store-id>`, and optionally with `--dir <path>`)
- **THEN** the command executes the same offline validation pipeline as `authz validate` without connecting to OpenFGA or requiring OpenFGA configuration

#### Scenario: Rejecting --dir on authz write-model without --dry-run
- **WHEN** a user runs `authz write-model <store-id> --dir <path>` without `--dry-run`
- **THEN** the command fails with an error stating that `--dir` / `-d` can only be used with `--dry-run`

#### Scenario: Rejecting missing store-id on authz write-model without --dry-run
- **WHEN** a user runs `authz write-model` without `<store-id>` and without `--dry-run`
- **THEN** the command fails with an error indicating that `<store-id>` is required

#### Scenario: Detecting invalid fga.mod or OpenFGA module syntax
- **WHEN** `fga.mod` is missing, malformed, references a missing `.fga` file, or any `.fga` module fails OpenFGA DSL compilation
- **THEN** validation fails with a descriptive error identifying the compilation failure and exits non-zero

#### Scenario: Detecting orphan .fga module files not listed in fga.mod
- **WHEN** a `*.fga` file exists under `core/` or `services/` in the validated model directory but is not listed in `fga.mod` `contents`
- **THEN** validation fails with an error identifying the unreferenced `.fga` file

### Requirement: Strengthened Route Rules Syntax and Namespace Scoping Validation
The route rules validator (shared by `seed validate`, `seed --dry-run`, `authz validate`, and `authz write-model --dry-run`) SHALL reject whitespace in route `match` paths, enforce scoped type namespace alignment for both 2-segment and 3-segment multitenant forms, and collect all validation issues per file rather than stopping at the first error.

#### Scenario: Rejecting whitespace in match path
- **WHEN** a `rules.yaml` rule defines a `match` path containing a space or tab character (e.g., `/api/v1/my path`)
- **THEN** validation fails with an error indicating that whitespace is not allowed in `match`

#### Scenario: Accepting unscoped resource types
- **WHEN** a tuple declares an unscoped `objectResourceType` or `userResourceType` containing no `/` (e.g., `user`, `role`, `service`, `tenant`)
- **THEN** namespace scoping validation accepts the type

#### Scenario: Accepting 2-segment scoped resource types matching service slug
- **WHEN** a tuple in a service with `service: support` declares `objectResourceType: support/feature`
- **THEN** namespace scoping validation accepts the type

#### Scenario: Rejecting 3-segment multitenant scoped resource types
- **WHEN** a tuple in a service with `service: support` declares `objectResourceType: tenantX/support/feature`
- **THEN** namespace scoping validation rejects the type as unsupported (must be `<type>` or `<service>/<type>`)

#### Scenario: Rejecting cross-service scoped resource types
- **WHEN** a tuple in a service with `service: support` declares `objectResourceType: billing/invoice`
- **THEN** namespace scoping validation fails with an error stating that the scoped namespace `billing` does not match service `support`

#### Scenario: Rejecting malformed scoped resource types
- **WHEN** a tuple declares a resource type with empty segments or more than one `/` separator (e.g., `/feature`, `support/`, `a//b`, `a/b/c`)
- **THEN** namespace scoping validation fails with an error indicating a malformed resource type

#### Scenario: Reporting multiple validation errors in a single pass
- **WHEN** a `rules.yaml` file contains multiple distinct validation errors across rules or tuples
- **THEN** validation reports all detected errors in a single run instead of stopping after the first error

### Requirement: Cross-Validation Between Route Rules and Compiled OpenFGA Model
When validating via `authz validate` or `authz write-model --dry-run`, the validator SHALL cross-check every tuple in every discovered `rules.yaml` against the compiled OpenFGA authorization model.

#### Scenario: Validating existing types and relations across model and rules
- **WHEN** every tuple's `userResourceType` and `objectResourceType` exist as type definitions in the compiled OpenFGA model, `permission` exists as a relation on `objectResourceType`, and `userResourceType` is an allowed subject type for `permission`
- **THEN** cross-validation succeeds

#### Scenario: Rejecting disallowed userResourceType for permission
- **WHEN** a tuple references a `userResourceType` that is not an allowed subject type resolved from the compiled OpenFGA model for `permission` on `objectResourceType`
- **THEN** cross-validation fails with an error identifying the file, rule, tuple, user type, permission, and object type

#### Scenario: Rejecting 3-segment multitenant type
- **WHEN** a tuple declares a 3-segment `objectResourceType` `<tenant>/<serviceSlug>/<type>`
- **THEN** cross-validation rejects the type as unsupported (multitenancy removed in #154)

#### Scenario: Rejecting unknown objectResourceType in rules.yaml
- **WHEN** a tuple references an `objectResourceType` that does not exist in the compiled OpenFGA model
- **THEN** cross-validation fails with an error identifying the file, rule, tuple, and unknown object type

#### Scenario: Rejecting unknown userResourceType in rules.yaml
- **WHEN** a tuple references a `userResourceType` that does not exist in the compiled OpenFGA model
- **THEN** cross-validation fails with an error identifying the file, rule, tuple, and unknown user type

#### Scenario: Rejecting unknown permission on objectResourceType
- **WHEN** a tuple references a `permission` that is not defined as a relation on `objectResourceType` in the compiled OpenFGA model
- **THEN** cross-validation fails with an error identifying the file, rule, tuple, object type, and unknown permission

### Requirement: CI Validation Workflow Coverage
The repository CI workflow (`.github/workflows/validate-authz.yaml`) SHALL trigger on pull requests modifying `authz/model/fga.mod`, `authz/model/**/*.fga`, or `authz/model/services/*/rules.yaml` and run `seed validate` followed by `authz validate` to enforce rules, model, and cross-check validity.

#### Scenario: Pull request modifies an OpenFGA model file or rules.yaml
- **WHEN** a pull request changes `authz/model/fga.mod`, any `authz/model/**/*.fga`, or any `authz/model/services/*/rules.yaml`
- **THEN** the validation workflow runs `go run main.go seed validate` followed by `go run main.go authz validate` and fails the check if rules validation, model compilation, orphan detection, or cross-checking fails

### Requirement: Backfill Mapping Syntax and Role-Type Validation in rules.yaml
The `rules.yaml` validator (`seed validate`, `seed --dry-run`, `authz validate`, and `authz write-model --dry-run`) SHALL accept an optional `backfill` list and verify that each entry defines a unique `objectResourceType` aligned with the service namespace and at least one `role_types` key in `{"admin", "editor", "viewer"}` with a non-empty list of unique permission names.

#### Scenario: Accepting a rules.yaml file with valid roles-only backfill mappings
- **WHEN** a `rules.yaml` file for `service: svc-x` defines a `backfill` entry for `svc-x/contract` with `role_types` keys in `{admin, editor, viewer}` and non-empty permission lists
- **THEN** syntax and namespace validation succeeds

#### Scenario: Rejecting unknown role types, empty permission lists, or cross-service types in backfill
- **WHEN** a `rules.yaml` file for `service: svc-x` defines a `backfill` entry with unknown `role_type` key `reader`, an empty permission list, duplicate `objectResourceType`, or `objectResourceType: billing/invoice`
- **THEN** validation fails and reports all detected `backfill` errors

### Requirement: Cross-Validation of Backfill Mappings and Single-Owner Uniqueness
When running `authz validate` or `authz write-model --dry-run`, the validator SHALL verify that every `backfill` `objectResourceType` exists in the compiled model, every mapped relation accepts `role#assignee`, and no two services declare `backfill` for the same `objectResourceType`.

#### Scenario: Rejecting backfill relation missing or non-assignable in OpenFGA model
- **WHEN** a `backfill` entry references an `objectResourceType` missing from the compiled model, a nonexistent relation, or a relation that does not accept `role#assignee`
- **THEN** `authz validate` fails with a descriptive error naming the file, `objectResourceType`, and invalid permission

#### Scenario: Rejecting duplicate backfill ownership across two service rules.yaml files
- **WHEN** both `tenant-service` and `support` declare a `backfill` entry for `tenant`
- **THEN** `authz validate` fails with an error identifying the conflicting services and `objectResourceType`
