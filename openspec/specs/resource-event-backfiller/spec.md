# resource-event-backfiller Specification

## Purpose
Defines first-class `role_types` (`admin`, `editor`, `viewer`), `role_role_types` composition, read-only `/api/v1/role-types` catalog discovery, roles-only permission expansion on `CREATED` and cleanup on `DELETED` resource lifecycle events, live resource tracking, and operator backfill replay.

Goals:
- Let federated services report resource lifecycle events (`CREATED` and `DELETED`) without knowing internal tenant role UUIDs or downstream manual grants.
- Materialize role permissions (`role:<uuid>#assignee`) into both OpenFGA and `authorization_tuples` while linking tenant `roles` to `role_types` via `role_role_types` (`1 role -> N role_types`) for future GCP-IAM-style composition.
- Expose read-only `/api/v1/role-types` catalog endpoints on `serve` and protect standard tenant system roles from rename or deletion.
- Provide `authorization-service backfill --service <slug>` to replay updated mappings across tracked resources (subject to the accepted eventual-consistency races documented in the design).

Non-goals:
- Backfilling single-user (`actor`) or group permissions on `CREATED` events.
- Exposing write APIs (`POST`, `PUT`, `DELETE`) for `role_types`, `role_type_mappings`, or `role_role_types`.
- Allowing multiple federated services to own backfill mappings for the same `object_resource_type`.

Key decisions:
- **First-class `role_types` + `role_role_types` junction table**: Replaces name-keyed role templates so Phase 2 system roles link 1:1 to `admin`, `editor`, and `viewer` while future service-defined `<service>/<role-type>` bundles compose N:M without schema migration.
- **Roles-only `backfill` block in `rules.yaml` with single-service type ownership**: Excludes container and reserved core types (`tenant`, `user`, `role`, `service`) while allowing manageable `group` relations (excluding `group#member`), co-versions route and backfill rules under one `revision`, and protects unscoped resource types like `generic-asset`.
- **Read-only `/api/v1/role-types` catalog endpoints**: Gives UIs and operators visibility without introducing dual-writer drift against `seed`.
- **Chunked unconditioned OpenFGA writes (`<= 100` tuples)**: Respects OpenFGA's batch limit and aligns with PR #149's `tenant_match` removal.

Known trade-offs & listing semantics:
- **Permission listing**: `GET /api/v1/roles/{role_id}/permissions` returns stored rows from `authorization_tuples`, so backfilled system-role grants and manually added grants appear together without a separate provenance field (the parent-tenant alternative is tracked in GitHub issue #179).
- **Resource listing via `BatchCheck`**: Applications that filter database pages with `BatchCheck` observe eventual consistency. A newly created resource stays hidden until the worker finishes `CREATED` expansion, and a failed expansion hides it without returning a read-time error.

Backward compatibility:
- Services without `backfill` blocks continue operating unchanged; existing `PermissionOperation` envelopes remain supported alongside `ResourceLifecycleEvent` entries.

## Requirements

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

### Requirement: Read-Only Role-Types Catalog Endpoints
The `serve` command SHALL expose `GET /api/v1/role-types` (with optional `service` and `resource_type` filters) and `GET /api/v1/role-types/{slug}` to authenticated STS callers, returning each `role_type` and its seeded `(object_resource_type, relation)` rules without exposing write endpoints.

#### Scenario: Listing role types and their resource mappings
- **WHEN** an authenticated caller invokes `GET /api/v1/role-types` (optionally filtered by `resource_type=svc-x/contract`)
- **THEN** `serve` returns HTTP `200 OK` listing matching `role_types` (`admin`, `editor`, `viewer`) and their mapped `(object_resource_type, relation)` entries

#### Scenario: Fetching a single role type by slug or missing slug
- **WHEN** an authenticated caller invokes `GET /api/v1/role-types/admin` or `GET /api/v1/role-types/unknown`
- **THEN** `serve` returns HTTP `200 OK` with `admin`'s details and mappings, or HTTP `404 Not Found` for `unknown`

#### Scenario: Exposing is_system and role_types on tenant role responses
- **WHEN** an authenticated caller invokes `GET /api/v1/roles` or `GET /api/v1/roles/{role_id}`
- **THEN** each returned role includes `is_system` and `role_types` listing its linked `role_type` slugs

### Requirement: Idempotent Provisioning and Protection of Standard Tenant Roles
The service SHALL maintain three built-in `role_types` (`admin`, `editor`, `viewer`), idempotently materialize per-tenant `roles` rows (`is_system = true`) linked via `role_role_types` before worker `CREATED` expansion while keeping `GET /api/v1/roles` read-only, and reject attempts to rename, delete, or claim built-in system role names.

#### Scenario: Materializing standard roles and role_role_types links for a tenant
- **WHEN** worker `CREATED` processing runs for a tenant lacking one or more standard roles
- **THEN** the service creates the missing `admin`, `editor`, and `viewer` `roles` rows (`is_system = true`) with distinct UUIDs and links each in `role_role_types` without duplicating existing rows

#### Scenario: Rejecting deletion or rename of a system role
- **WHEN** a tenant admin invokes `DELETE /api/v1/roles/{role_id}` or `PUT /api/v1/roles/{role_id}` changing `name` for a role with `is_system = true`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `FailedPrecondition` and preserves the role

### Requirement: Roles-Only Resource Creation Expansion and Catalog Tracking
For a `CREATED` `ResourceLifecycleEvent`, the worker SHALL verify `service` owns `object`'s type, ensure tenant system roles exist, join `roles -> role_role_types -> role_types -> role_type_mappings`, write unconditioned `(role:<uuid>#assignee, relation, object)` tuples (capped at 10,000 expanded writes per row), and upsert `authorization_resources`. Unmapped types skip without recording in `authorization_resources` (tracked in #182).

#### Scenario: Expanding a created resource across roles linked to mapped role types
- **WHEN** `svc-x` ingests a `CREATED` event for `svc-x/contract:1` with `tenant = "300"`, and `svc-x` maps `admin: [can_delete]`, `editor: [can_edit]`, and `viewer: [can_view]`
- **THEN** the worker writes unconditioned `(role:<uuid>#assignee, <relation>, svc-x/contract:1)` tuples for tenant `300`'s linked roles to OpenFGA and `authorization_tuples`, and upserts `(300, svc-x, svc-x/contract, 1)` in `authorization_resources`

#### Scenario: Skipping unmapped resource type on created event
- **WHEN** the worker processes a `CREATED` event whose `object` resource type has no seeded `role_type_mappings` row under `envelope.service`
- **THEN** the worker logs a warning, increments `created_unmapped_skipped`, skips expansion without writing `authorization_resources` (so `backfill` replay and later unmapped `DELETED` events do not reach it; see #182), and applies any bundled `PermissionOperation` entries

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

### Requirement: Chunked OpenFGA Tuple Application
The worker SHALL split write and delete batches exceeding 100 operations into sequential idempotent OpenFGA `Write` requests of at most 100 tuples each and SHALL mirror each committed chunk into PostgreSQL before sending the next chunk.

#### Scenario: Applying an expanded batch larger than 100 tuples
- **WHEN** a work row expands into 120 tuple writes or deletes
- **THEN** the worker applies them across two idempotent OpenFGA `Write` calls (100 and 20) and mirrors each committed chunk into `authorization_tuples`

#### Scenario: Preserving committed chunk mirrors when a later chunk fails
- **WHEN** chunk 1 of a 120-tuple batch succeeds in OpenFGA and chunk 2 fails permanently
- **THEN** chunk 1's 100 tuples are already mirrored in `authorization_tuples` before the work row is marked `failed`

### Requirement: Operator Backfill CLI Replay
The CLI SHALL provide `authorization-service backfill --service <slug>` (with optional `--tenant <tenant>`, `--batch-size <n>`, and `--run-id <id>`) that reads live resources for `<slug>` from `authorization_resources` and enqueues `(tenant, object_type)`-grouped `CREATED` backfill envelopes into `permission_update_work`.

#### Scenario: Replaying backfill for a service after mapping update
- **WHEN** an operator runs `authorization-service backfill --service svc-x` after seeding a new `backfill` mapping for `svc-x`
- **THEN** the command reads existing `svc-x` rows from `authorization_resources`, inserts chunked idempotent work rows into `permission_update_work`, and exits `0`
