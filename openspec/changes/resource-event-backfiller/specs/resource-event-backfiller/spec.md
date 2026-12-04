# Spec Delta

## Purpose

Defines automatic permission expansion and cleanup for federated resource lifecycle events (`CREATED` and `DELETED`), idempotent per-tenant provisioning of standard system roles (`admin`, `editor`, `viewer`), live resource catalog tracking, and operator-driven backfill replay.

Goals:
- Let federated services report resource creation and deletion events without knowing internal tenant role UUIDs or downstream manual permission grants.
- Materialize creator and standard-role (`admin`, `editor`, `viewer`) permissions into both OpenFGA and `authorization_tuples` so `/api/v1/roles/{role_id}/permissions` and `/api/v1/users/{user_id}/permissions` serve concrete resource grants directly.
- Protect standard tenant roles from accidental deletion or rename while keeping user assignment and permission listing uniform.
- Provide an operator CLI command (`backfill`) to replay updated service mappings across existing resources safely.

Non-goals:
- Tenant-customizable auto-assignment rules on custom roles (Model 2).
- Running historical tuple backfills automatically inside `authorization-service seed`.

Key decisions:
- **Static federation mappings (Model 1) over custom-role auto-assignment rules (Model 2)**: Declaring `backfill` rules per service in `rules.yaml` for fixed standard roles (`admin`, `editor`, `viewer`) keeps validation offline, avoids dynamic per-tenant rule engines, and prevents large re-materialization storms whenever a tenant edits a custom role (Model 2 was rejected due to operational complexity and unbounded write fan-out on custom role edits).
- **Optional `backfill` block in `rules.yaml` (Option 1A) over separate `backfill.yaml` (Option 1B)**: Versions and seeds route rules and backfill mappings atomically under one `revision`.
- **Idempotent runtime `EnsureSystemRoles` over seed-time tenant role rows**: Tenants are created dynamically at runtime, so standard roles are materialized lazily per tenant (`ON CONFLICT DO NOTHING`) with distinct UUIDs per tenant.
- **Chunked OpenFGA writes (`<= 100` tuples)**: Prevents OpenFGA batch-limit failures on multi-event envelopes and heavily shared `DELETED` resources.

Backward compatibility:
- Services without `backfill` rules continue operating unchanged; existing raw `PermissionOperation` envelopes remain supported alongside `ResourceLifecycleEvent` items.

## ADDED Requirements

### Requirement: Seeded Service Backfill Mappings
The `seed` command SHALL atomically replace a federated service's backfill mappings (`object_resource_type`, optional `actor_permission`, and standard role mappings for `admin`, `editor`, `viewer`) in PostgreSQL whenever the service's `rules.yaml` `revision` advances.

#### Scenario: Seeding a service with backfill rules
- **WHEN** `authorization-service seed` processes a `rules.yaml` file with a newer `revision` and a valid `backfill` section
- **THEN** `seed` replaces both the route rules and the backfill mappings for that service in one database transaction

#### Scenario: Seeding a service without backfill rules
- **WHEN** `authorization-service seed` processes a `rules.yaml` file that omits `backfill`
- **THEN** `seed` clears any prior backfill mappings for that service and seeds its route rules normally

### Requirement: Idempotent Provisioning and Protection of Standard Tenant Roles
The service SHALL maintain three system-managed standard role templates (`admin`, `editor`, `viewer`) and idempotently materialize distinct `roles` rows (`is_system = true`) per tenant on role listing and before resource backfill expansion. The management API MUST reject attempts to rename or delete system-managed roles.

#### Scenario: Materializing standard roles for a tenant on first access or event
- **WHEN** `GET /api/v1/roles` or worker resource-event processing runs for a tenant that lacks one or more standard roles
- **THEN** the service creates the missing `admin`, `editor`, and `viewer` rows with distinct UUIDs and `is_system = true` for that tenant without duplicating existing rows

#### Scenario: Rejecting deletion or rename of a system role
- **WHEN** a tenant admin invokes `DELETE /api/v1/roles/{role_id}` or `PUT /api/v1/roles/{role_id}` changing the `name` of a role with `is_system = true`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `FailedPrecondition` and preserves the system role

### Requirement: Resource Creation Permission Expansion and Catalog Tracking
When the worker processes a `CREATED` `ResourceLifecycleEvent` for `(service, tenant, object, actor)`, it SHALL verify the service owns a backfill mapping for `object`'s resource type, ensure the tenant's standard roles exist, write the configured `actor_permission` (when `actor` is set) and mapped standard-role permissions (`role:<uuid>#assignee`) to OpenFGA and `authorization_tuples`, and record the live resource in `authorization_resources`.

#### Scenario: Expanding a created contract across creator and tenant roles
- **WHEN** `svc-x` ingests a `CREATED` event for `svc-x/contract:1` with `actor = "user:x"` and `tenant = "300"`, and `svc-x` maps `actor -> can_delete`, `admin -> can_delete`, `editor -> can_edit`, and `viewer -> can_view`
- **THEN** the worker writes `(user:x, can_delete, svc-x/contract:1)` and `(role:<uuid>#assignee, <relation>, svc-x/contract:1)` for tenant `300`'s `admin`, `editor`, and `viewer` roles to OpenFGA and `authorization_tuples`, and upserts `(300, svc-x/contract, 1)` in `authorization_resources`

#### Scenario: Created event without actor omits creator tuple
- **WHEN** `svc-x` ingests a `CREATED` event for `svc-x/contract:2` with no `actor` (or no `actor_permission` configured)
- **THEN** the worker writes only the configured standard-role tuples and records the resource in `authorization_resources`

#### Scenario: Rejecting unmapped resource type on created event
- **WHEN** the worker processes a `CREATED` event whose resource type has no seeded backfill mapping under `envelope.service`
- **THEN** the worker marks the work row `failed` as a permanent error without writing tuples

### Requirement: Resource Deletion Full Tuple Cleanup
When the worker processes a `DELETED` `ResourceLifecycleEvent` for `(tenant, object)`, it SHALL remove every tuple referencing `(tenant, object)` from both OpenFGA and `authorization_tuples` (including creator, role, and manually granted permissions) and delete the resource entry from `authorization_resources`.

#### Scenario: Deleting a resource purges backfilled and manually granted tuples
- **WHEN** `svc-x/contract:1` in `tenant = "300"` has both backfilled role permissions and direct user permissions granted via the management API, and `svc-x` ingests a `DELETED` event for `svc-x/contract:1`
- **THEN** the worker deletes all tuples on `svc-x/contract:1` in `tenant = "300"` from OpenFGA and `authorization_tuples` and removes the row from `authorization_resources`

#### Scenario: Deleting a resource with no stored tuples is idempotent
- **WHEN** `svc-x` ingests a `DELETED` event for a resource that does not exist in `authorization_resources` or `authorization_tuples`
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
