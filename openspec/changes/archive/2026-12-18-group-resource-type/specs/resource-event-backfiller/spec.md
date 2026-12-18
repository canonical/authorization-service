# Spec Delta: resource-event-backfiller

## MODIFIED Requirements

### Requirement: Seeded Role-Type Mappings With Single-Service Ownership
`seed` SHALL reject reserved types (`tenant`, `user`, `role`, `service`) and `group#member` in `backfill`, while allowing manageable `group` relations. `seed` SHALL atomically replace a service's `role_type_mappings` on a newer `revision` and reject duplicate `object_resource_type` ownership. `authz validate` SHALL verify every mapped type and relation against the compiled OpenFGA model.

#### Scenario: Seeding a service with roles-only backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file with a newer `revision` and a valid `backfill` block mapping `svc-x/contract` or `group` to `admin: [can_delete]`, `editor: [can_edit]`, and `viewer: [can_view]`
- **THEN** `seed` validates the backfill block and replaces both the route rules and the `role_type_mappings` rows for that service in one database transaction

#### Scenario: Seeding a service without backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file that omits `backfill`
- **THEN** `seed` clears any prior `role_type_mappings` rows for that service and seeds its route rules normally

#### Scenario: Rejecting reserved container or core resource types in backfill
- **WHEN** `authorization-service seed` or `seed validate` processes a `rules.yaml` file with a `backfill` entry for `tenant`, `user`, `role`, or `service`, or maps `member` on `group`
- **THEN** validation rejects the file without modifying the database

#### Scenario: Advancing backfill mappings independently when route rules are at a newer revision
- **WHEN** `authorization_rule.revision` is newer than `role_type_mappings.revision` for `svc-x`, and `seed` processes a `rules.yaml` whose `revision` is newer than `role_type_mappings.revision`
- **THEN** `seed` updates `role_type_mappings` to the file's `revision` without overwriting the newer `authorization_rule` rows

#### Scenario: Rejecting duplicate ownership of an object_resource_type across services
- **WHEN** `authorization-service seed` runs for `svc-y` with a `backfill` mapping for `group` or `generic-asset` that is already owned by another service
- **THEN** PostgreSQL rejects the conflicting ownership and rolls back the seed transaction

### Requirement: Resource Deletion Full Tuple Cleanup
For `DELETED` events, `worker` SHALL verify service ownership and drain every tuple targeting `object` from OpenFGA and `authorization_tuples` (bounded to 1,000 pages per claim). When `object` is `group:<uuid>`, `worker` SHALL also drain `group:<uuid>#member` tuples under that page budget (`group_subject_delete_incomplete` on limit). After drain, `worker` SHALL sweep `group_roles`, subject mirror rows, and `authorization_resources`.

#### Scenario: Deleting a resource purges backfilled and manually granted tuples
- **WHEN** `svc-x/contract:1` has backfilled role permissions in `tenant = "300"` and direct user permissions written under any tenant label, and `svc-x` ingests a `DELETED` event for `svc-x/contract:1`
- **THEN** the worker deletes every tuple whose object is `svc-x/contract:1` from OpenFGA and `authorization_tuples` and removes `(svc-x, svc-x/contract, 1)` rows from `authorization_resources`

#### Scenario: Rejecting cross-service deletion of another service's unscoped resource
- **WHEN** `asset-service` owns `generic-asset` and `svc-x` emits a `DELETED` event for `generic-asset:300`
- **THEN** the worker rejects the event as a permanent failure without deleting tuples

#### Scenario: Deleting a resource with no stored tuples is idempotent
- **WHEN** owning service `svc-x` ingests a `DELETED` event for an absent `svc-x/contract:999`
- **THEN** the worker marks the work row `processed` without error

#### Scenario: Deleting a group purges object grants, subject grants, and role assignments
- **WHEN** `hook-service` emits a `DELETED` event for `group:<uuid>` that has backfilled `(role:<r1>#assignee, can_edit, group:<uuid>)` grants, a direct `(user:u1, can_view, group:<uuid>)` grant, and a role assignment `(group:<uuid>#member, assignee, role:<r2>)` in OpenFGA and `group_roles`
- **THEN** the worker removes all object-side and subject-side tuples for `group:<uuid>` from OpenFGA and `authorization_tuples`, deletes `group_roles` rows for `<uuid>`, and deletes `(hook-service, group, <uuid>)` from `authorization_resources`

#### Scenario: Resuming large group deletion across bounded batches
- **WHEN** `group:<uuid>` has more combined object-side and subject-side tuples than the work row's per-attempt page budget allows
- **THEN** the worker mirrors each deleted batch, requeues the work row without incrementing `attempt_count`, and completes the remaining deletes on the next claim
