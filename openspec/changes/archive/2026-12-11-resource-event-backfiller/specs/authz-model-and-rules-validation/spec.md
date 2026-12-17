# Spec Delta

## ADDED Requirements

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
