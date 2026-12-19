# Delta Spec: resource-event-backfiller

## MODIFIED Requirements

### Requirement: Seeded Role-Type Mappings With Single-Service Ownership
`seed` SHALL reject reserved types (`tenant`, `user`, `service`), `group#member`, and `role#assignee` in `backfill`, while allowing manageable `group` and `role` relations. `seed` SHALL atomically replace a service's `role_type_mappings` on a newer `revision` and reject duplicate `object_resource_type` ownership. `authz validate` SHALL verify every mapped type and relation against the compiled OpenFGA model.

#### Scenario: Seeding a service with roles-only backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file with a newer `revision` and a valid `backfill` block mapping `svc-x/contract`, `group`, or `role` to `admin: [can_delete]`, `editor: [can_edit]`, and `viewer: [can_view]`
- **THEN** `seed` validates the backfill block and replaces both the route rules and the `role_type_mappings` rows for that service in one database transaction

#### Scenario: Seeding a service without backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file that omits `backfill`
- **THEN** `seed` clears any prior `role_type_mappings` rows for that service and seeds its route rules normally

#### Scenario: Rejecting reserved container or core resource types in backfill
- **WHEN** `authorization-service seed` or `seed validate` processes a `rules.yaml` file with a `backfill` entry for `tenant`, `user`, or `service`, or maps `member` on `group` or `assignee` on `role`
- **THEN** validation rejects the file without modifying the database

#### Scenario: Advancing backfill mappings independently when route rules are at a newer revision
- **WHEN** `authorization_rule.revision` is newer than `role_type_mappings.revision` for `svc-x`, and `seed` processes a `rules.yaml` whose `revision` is newer than `role_type_mappings.revision`
- **THEN** `seed` updates `role_type_mappings` to the file's `revision` without overwriting the newer `authorization_rule` rows

#### Scenario: Rejecting duplicate ownership of an object_resource_type across services
- **WHEN** `authorization-service seed` runs for `svc-y` with a `backfill` mapping for `role`, `group`, or `generic-asset` that is already owned by another service
- **THEN** PostgreSQL rejects the conflicting ownership and rolls back the seed transaction
