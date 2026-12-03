# Spec Delta

## ADDED Requirements

### Requirement: Backfill Mapping Syntax and Standard Role Validation in rules.yaml
The `rules.yaml` validator (`seed validate`, `seed --dry-run`, `authz validate`, and `authz write-model --dry-run`) SHALL accept an optional `backfill` list and verify that each entry has a unique non-empty `objectResourceType` aligned with the service namespace, at least one target (`actorPermission` or `rolePermissions`), and `rolePermissions` keys restricted strictly to `admin`, `editor`, and `viewer` with non-empty permission names.

#### Scenario: Accepting a rules.yaml file with valid backfill mappings
- **WHEN** a `rules.yaml` file for `service: svc-x` defines a `backfill` entry for `svc-x/contract` with `actorPermission: can_delete` and `rolePermissions` keys in `{admin, editor, viewer}`
- **THEN** syntax and namespace validation succeeds

#### Scenario: Rejecting unknown role names or cross-service types in backfill
- **WHEN** a `rules.yaml` file for `service: svc-x` defines a `backfill` entry with role key `reader` (not in `{admin, editor, viewer}`), duplicate `objectResourceType`, or `objectResourceType: billing/invoice`
- **THEN** validation fails and reports all detected `backfill` errors

### Requirement: Cross-Validation of Backfill Mappings Against Compiled OpenFGA Model
When running `authz validate` or `authz write-model --dry-run`, the validator SHALL verify that every `backfill` entry's `objectResourceType` exists in the compiled OpenFGA model, `actorPermission` (when set) accepts direct `user` assignments on that type, and every `rolePermissions` relation accepts `role#assignee` on that type.

#### Scenario: Rejecting backfill permission missing or non-assignable in OpenFGA model
- **WHEN** a `backfill` entry references an `objectResourceType` missing from the compiled model, a nonexistent relation, or a computed-only relation such as `can_grant`
- **THEN** `authz validate` fails with a descriptive error naming the file, `objectResourceType`, and invalid permission
