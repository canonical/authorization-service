# Spec Delta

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
- **Roles-only `backfill` block in `rules.yaml` with single-service type ownership**: Co-versions route and backfill rules under one `revision` and protects unscoped types like `tenant`.
- **Read-only `/api/v1/role-types` catalog endpoints**: Gives UIs and operators visibility without introducing dual-writer drift against `seed`.
- **Chunked unconditioned OpenFGA writes (`<= 100` tuples)**: Respects OpenFGA's batch limit and aligns with PR #149's `tenant_match` removal.

Backward compatibility:
- Services without `backfill` blocks continue operating unchanged; existing `PermissionOperation` envelopes remain supported alongside `ResourceLifecycleEvent` entries.

## ADDED Requirements

### Requirement: Seeded Role-Type Mappings With Single-Service Ownership
The `seed` command SHALL atomically replace a federated service's `role_type_mappings` rows (`object_resource_type`, `role_type_id`, `relation`) whenever `rules.yaml` `revision` advances, and SHALL reject conflicting ownership of any `object_resource_type` already owned by another service.

#### Scenario: Seeding a service with roles-only backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file with a newer `revision` and a valid `backfill` block mapping `svc-x/contract` to `admin: [can_delete]`, `editor: [can_edit]`, and `viewer: [can_view]`
- **THEN** `seed` replaces both the route rules and the `role_type_mappings` rows for `svc-x` in one database transaction

#### Scenario: Seeding a service without backfill mappings
- **WHEN** `authorization-service seed` processes a `rules.yaml` file that omits `backfill`
- **THEN** `seed` clears any prior `role_type_mappings` rows for that service and seeds its route rules normally

#### Scenario: Rejecting duplicate ownership of an object_resource_type across services
- **WHEN** `authorization-service seed` runs for `svc-y` with a `backfill` mapping for `tenant` that is already owned by `tenant-service`
- **THEN** PostgreSQL rejects the conflicting insert and rolls back `svc-y`'s seed transaction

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
The service SHALL maintain three built-in `role_types` (`admin`, `editor`, `viewer`), idempotently materialize per-tenant `roles` rows (`is_system = true`) linked via `role_role_types` on `GET /api/v1/roles` and before `CREATED` expansion, and reject attempts to rename or delete system roles.

#### Scenario: Materializing standard roles and role_role_types links for a tenant
- **WHEN** `GET /api/v1/roles` or worker `CREATED` processing runs for a tenant lacking one or more standard roles
- **THEN** the service creates the missing `admin`, `editor`, and `viewer` `roles` rows (`is_system = true`) with distinct UUIDs and links each in `role_role_types` without duplicating existing rows

#### Scenario: Rejecting deletion or rename of a system role
- **WHEN** a tenant admin invokes `DELETE /api/v1/roles/{role_id}` or `PUT /api/v1/roles/{role_id}` changing `name` for a role with `is_system = true`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `FailedPrecondition` and preserves the role

### Requirement: Roles-Only Resource Creation Expansion and Catalog Tracking
When the worker processes a `CREATED` `ResourceLifecycleEvent` for `(service, tenant, object)`, it SHALL verify `service` owns a mapping for `object`'s type, ensure tenant system roles exist, join `roles -> role_role_types -> role_types -> role_type_mappings`, write unconditioned `(role:<uuid>#assignee, relation, object)` tuples to OpenFGA and `authorization_tuples`, and record the resource in `authorization_resources`.

#### Scenario: Expanding a created resource across roles linked to mapped role types
- **WHEN** `svc-x` ingests a `CREATED` event for `svc-x/contract:1` with `tenant = "300"`, and `svc-x` maps `admin: [can_delete]`, `editor: [can_edit]`, and `viewer: [can_view]`
- **THEN** the worker writes unconditioned `(role:<uuid>#assignee, <relation>, svc-x/contract:1)` tuples for tenant `300`'s linked roles to OpenFGA and `authorization_tuples`, and upserts `(300, svc-x, svc-x/contract, 1)` in `authorization_resources`

#### Scenario: Rejecting unmapped resource type on created event
- **WHEN** the worker processes a `CREATED` event whose `object` resource type has no seeded `role_type_mappings` row under `envelope.service`
- **THEN** the worker marks the work row `failed` as a permanent error without writing tuples

### Requirement: Resource Deletion Full Tuple Cleanup
When the worker processes a `DELETED` `ResourceLifecycleEvent` for `(service, tenant, object)`, it SHALL verify `service` owns `object`'s resource type (via `role_type_mappings` or `authorization_resources`), remove every tuple referencing `(tenant, object)` from OpenFGA and `authorization_tuples`, and delete the `authorization_resources` row.

#### Scenario: Deleting a resource purges backfilled and manually granted tuples
- **WHEN** `svc-x/contract:1` in `tenant = "300"` has both backfilled role permissions and direct user permissions granted via the management API, and `svc-x` ingests a `DELETED` event for `svc-x/contract:1`
- **THEN** the worker deletes all tuples on `svc-x/contract:1` in `tenant = "300"` from OpenFGA and `authorization_tuples` and removes `(300, svc-x, svc-x/contract, 1)` from `authorization_resources`

#### Scenario: Rejecting cross-service deletion of another service's unscoped resource
- **WHEN** `tenant-service` owns `tenant` and `svc-x` emits a `DELETED` event for `tenant:300`
- **THEN** the worker rejects the event as a permanent failure without deleting tuples

#### Scenario: Deleting a resource with no stored tuples is idempotent
- **WHEN** owning service `svc-x` ingests a `DELETED` event for an absent `svc-x/contract:999`
- **THEN** the worker marks the work row `processed` without error

### Requirement: Chunked OpenFGA Tuple Application
The worker's OpenFGA tuple applier SHALL split write and delete batches exceeding 100 operations into sequential idempotent OpenFGA `Write` requests of at most 100 tuples each.

#### Scenario: Applying an expanded batch larger than 100 tuples
- **WHEN** a work row expands into 120 tuple writes or deletes
- **THEN** the worker applies them across two idempotent OpenFGA `Write` calls (100 and 20) and records all 120 changes in `authorization_tuples`

### Requirement: Operator Backfill CLI Replay
The CLI SHALL provide `authorization-service backfill --service <slug>` (with optional `--tenant <tenant>` and `--batch-size <n>`) that reads live resources for `<slug>` from `authorization_resources` and enqueues chunked `CREATED` backfill envelopes into `permission_update_work`.

#### Scenario: Replaying backfill for a service after mapping update
- **WHEN** an operator runs `authorization-service backfill --service svc-x` after seeding a new `backfill` mapping for `svc-x`
- **THEN** the command reads existing `svc-x` rows from `authorization_resources`, inserts chunked idempotent work rows into `permission_update_work`, and exits `0`
