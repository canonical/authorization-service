# Spec Delta

## Purpose

Defines the domain-level gRPC and HTTP REST APIs on `serve` for managing roles, role assignments, role permissions, and user permissions, while supporting authorized resource search and asynchronous operation tracking.

Goals:
- Expose a consistent ReBAC management contract over gRPC and REST without leaking raw authorization-engine tuples or model DSL to clients.
- Route all permission and role-assignment mutations through the durable work queue (`202 Accepted`) to preserve one write pipeline.
- Enforce two-tier authorization: mesh route checks followed by payload inspection (`can_grant`, anti-escalation, and tenant isolation) before queueing work.
- Serve `/api/v1/users/{user_id}/permissions` and `/api/v1/roles/{role_id}/permissions` from one cursor-paginated projection, including `permission_type=can_grant` resolution for UI resource pickers.

Non-goals:
- Hosting management APIs or operating modes on `worker`.
- Introducing a second JWKS verifier for non-STS tokens.
- Automatic resource-creation backfill (deferred to Phase 2).

Key decisions:
- **Host on `serve` over `worker`**: `serve` already owns gRPC, REST, database, authorization engine, and STS JWKS clients; `worker` stays a background processor.
- **Asynchronous queue writes over synchronous dual writes**: Queueing atomic envelopes avoids holding database transactions across external RPCs (alternative: synchronous write-through, deferred).
- **Computed `can_grant` alias without `owner`**: Resource models map `can_grant` to their top relation (such as `can_delete` or `can_administer`), and `core.fga` drops `owner` from `group` and `role`.
- **Decision-basis `tenant_match` over global `multitenancy_enabled`**: `tenant_match` stays disabled (`tenant_enabled = false`) unless a decision opts in, allowing URL-scoped `{tenant_id}`, global (`tenant = ""`), and session-bound (`jwt.org`) checks to coexist.
- **Natural-key batch revocation over surrogate grant IDs**: Clients revoke permissions by `(resource_type, resource_id, permission_type)` without requiring a database row lookup first.

Backward compatibility:
- Additive `/api/v1/*` endpoints and gRPC service definitions preserve `/healthz`, `listen`, and `worker` behavior while removing unused `owner` relations and replacing process-wide `multitenancy_enabled` gating.

## ADDED Requirements

### Requirement: Management API Hosting and Transport Parity
The `serve` command SHALL expose the ReBAC management service on both the gRPC server and the HTTP REST gateway under `/api/v1/*` while keeping `GET /healthz` unauthenticated and `worker` free of management endpoints.

#### Scenario: Serving management endpoints over gRPC and REST on serve
- **WHEN** `authorization-service serve` starts with valid configuration
- **THEN** `serve` registers the ReBAC management RPCs on the gRPC server and mounts the `/api/v1/*` routes on the REST gateway alongside unauthenticated `GET /healthz`

#### Scenario: Worker exposes no management endpoints
- **WHEN** `authorization-service worker` runs
- **THEN** `worker` processes queued work rows and serves `GET /healthz` without exposing `/api/v1/*` routes

### Requirement: STS Bearer Token Authentication and Tenant Scoping
Every `/api/v1/*` endpoint SHALL verify the `Authorization: Bearer <jwt>` credential against the STS JWKS endpoint and extract `sub` and optional `org`. Each request SHALL resolve its target `tenant` from the optional request `tenant` parameter, defaulting to `org` (or `""` for global scope when unset).

#### Scenario: Rejecting missing or invalid Bearer token
- **WHEN** a client calls any `/api/v1/*` endpoint without a `Bearer` token, with an expired token, with a signature verification failure, or with an empty `sub` claim
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` / gRPC `Unauthenticated`

#### Scenario: Defaulting target tenant from STS token org claim
- **WHEN** a client calls an `/api/v1/*` endpoint without an explicit `tenant` parameter and the verified token carries `org = "300"`
- **THEN** `serve` scopes the request to `tenant = "300"`

#### Scenario: Global or explicit tenant scoping without token org lock-in
- **WHEN** a client calls an `/api/v1/*` endpoint with no `org` claim (resolving `tenant = ""`) or supplies an explicit `tenant` parameter (`""` or `"400"`)
- **THEN** `serve` authenticates the caller and evaluates authorization gates against the resolved target `tenant`

### Requirement: Role Lifecycle Management
The service SHALL expose `GET /api/v1/roles`, `GET /api/v1/roles/{role_id}`, `PUT /api/v1/roles/{role_id}`, and `DELETE /api/v1/roles/{role_id}` within the target `tenant`. Mutating a role MUST require `can_edit` on `tenant:{tenant}` when `tenant != ""`, or `assignee` on `role:admin` when `tenant == ""`. Deleting a role MUST soft-delete it immediately and enqueue asynchronous cleanup.

#### Scenario: Upserting and reading a role
- **WHEN** an authorized caller sends `PUT /api/v1/roles/{role_id}` with a valid UUID `role_id` and non-empty `name`
- **THEN** `serve` creates or updates the role within the target `tenant` and returns HTTP `200 OK` with the role details

#### Scenario: Rejecting duplicate role name in the same tenant scope
- **WHEN** an authorized caller sends `PUT /api/v1/roles/{role_id}` with a `name` that already belongs to another active role in the same `tenant`
- **THEN** `serve` rejects the request with HTTP `409 Conflict` / gRPC `AlreadyExists`

#### Scenario: Allowing identical role names in different tenants
- **WHEN** tenant `A` and tenant `B` each create a role named `editor` with distinct UUIDs
- **THEN** `serve` stores both roles without conflict and `GET /api/v1/roles` for each tenant returns only that tenant's roles using cursor pagination

#### Scenario: Denying role mutation by unauthorized caller
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (for `tenant != ""`) or lacking `assignee` on `role:admin` (for `tenant == ""`) invokes `PUT` or `DELETE /api/v1/roles/{role_id}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Soft-deleting a role and enqueueing cleanup
- **WHEN** an authorized caller invokes `DELETE /api/v1/roles/{role_id}` for an active role in the target `tenant`
- **THEN** `serve` marks the role deleted so subsequent `GET /api/v1/roles` and user permission queries exclude it immediately, enqueues cleanup of the role's user assignments and resource permissions, and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: Permission Catalog Discovery
The service SHALL expose `GET /api/v1/permissions` returning the resource types and directly assignable permission types defined in the active authorization model, excluding computed-only alias relations such as `can_grant`.

#### Scenario: Listing assignable permissions per resource type
- **WHEN** an authenticated caller invokes `GET /api/v1/permissions` (optionally filtered by `resource_type`)
- **THEN** `serve` returns HTTP `200 OK` listing each matching resource type and its assignable permission types while omitting computed-only relations

### Requirement: Payload Inspection and Anti-Escalation on Resource Grants
Before enqueueing `POST` or `DELETE` on `/api/v1/roles/{role_id}/permissions` or `/api/v1/users/{user_id}/permissions`, `serve` SHALL validate 1 to 50 assignable items and verify that the caller holds `can_grant` and `permission_type` on every target resource with `tenant_enabled = (tenant != "")` and `user_tenant = tenant`.

#### Scenario: Granting permissions on resources the caller controls
- **WHEN** an authenticated caller holds `can_grant` and `can_edit` on `svc-x/contract:1` under the target `tenant` and sends `POST /api/v1/users/{user_id}/permissions` for an eligible `user_id` with `(svc-x/contract, 1, can_edit)`
- **THEN** `serve` enqueues the atomic write operation into `permission_update_work` and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Denying grant when caller lacks can_grant or matching tenant role
- **WHEN** a caller lacks `can_grant` on `svc-x/contract:1` or holds `can_grant` only through a conditioned tuple for a different tenant when `tenant != ""`
- **THEN** `serve` rejects the entire request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying grant to a user or role outside a non-empty tenant
- **WHEN** `tenant != ""` and a caller attempts to grant permissions to a `role_id` not active in `tenant` or a `user_id` lacking `can_view` on `tenant:{tenant}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying role permission mutation by non-admin caller
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or lacking `assignee` on `role:admin` (when `tenant == ""`) invokes `POST` or `DELETE /api/v1/roles/{role_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Rejecting empty, oversized, or non-assignable permission payloads
- **WHEN** a caller submits 0 items, more than 50 items, an unknown `resource_type`, or a computed-only `permission_type` such as `can_grant` in a `POST` or `DELETE` permissions payload
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

### Requirement: Role Permission Listing and Natural-Key Revocation
The service SHALL expose `GET /api/v1/roles/{role_id}/permissions` with cursor pagination (`after`, `page_size`) and filters (`resource_type`, `resource_id`, `permission_type`, `exact`), expanding `permission_type` across implied concentric relations unless `exact=true`, and `DELETE /api/v1/roles/{role_id}/permissions` for 1 to 50 natural-key items.

#### Scenario: Filtering and paginating permissions granted to a role
- **WHEN** an authenticated caller invokes `GET /api/v1/roles/{role_id}/permissions` for an active role in the caller's tenant with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters
- **THEN** `serve` returns HTTP `200 OK` with matching permissions (expanding implied concentric relations by default or matching literal `relation` when `exact=true`) ordered by cursor sequence with `next_cursor`

#### Scenario: Revoking role permissions by natural key
- **WHEN** an authorized caller invokes `DELETE /api/v1/roles/{role_id}/permissions` with 1 to 50 valid `(resource_type, resource_id, permission_type)` items that pass payload inspection
- **THEN** `serve` enqueues the delete operations and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: User Permission Listing and Authorized Resource Search
The service SHALL expose `GET /api/v1/users/{user_id}/permissions` returning direct resource grants (`source = "direct"`, excluding `role` assignments) and active role grants (`source = "role"`, `source_role_id`) with cursor pagination and filters. Unless `exact=true`, `serve` MUST expand `permission_type` (including `can_grant`) across concentric model relations.

#### Scenario: User lists own direct and role-inherited permissions
- **WHEN** a caller with `sub == user_id` invokes `GET /api/v1/users/{user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` containing direct resource permissions (excluding `role` `assignee` rows) and active role-inherited permissions within the target `tenant`, ordered by cursor sequence

#### Scenario: Authorized search for grantable resources via can_grant filter
- **WHEN** a caller invokes `GET /api/v1/users/{user_id}/permissions?resource_type=svc-x/contract&permission_type=can_grant` (or without `resource_type`)
- **THEN** `serve` resolves `can_grant` to the underlying stored relation(s) defined in the authorization model (such as `can_delete` or `can_administer`) and returns cursor-paginated resources the user can grant

#### Scenario: Implied concentric relation match versus exact filter mode
- **WHEN** a user holds stored `can_delete` on `svc-x/contract:1` (where `can_view` includes `can_edit` and `can_delete`) and invokes `GET /api/v1/users/{user_id}/permissions?resource_type=svc-x/contract&permission_type=can_view`
- **THEN** `serve` returns `svc-x/contract:1` (`permission_type = "can_delete"`) by default, and omits it when `exact=true` is set

#### Scenario: Non-admin caller denied when reading another user's permissions
- **WHEN** a caller invokes `GET /api/v1/users/{other_user_id}/permissions` where `other_user_id != sub` and lacks `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`)
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Admin reads another user's permissions
- **WHEN** an authorized tenant or platform admin invokes `GET /api/v1/users/{other_user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` with `other_user_id`'s permissions within the target `tenant`

### Requirement: User Role Assignment Management
The service SHALL expose `GET /api/v1/users/{user_id}/roles`, `POST /api/v1/users/{user_id}/roles`, and `DELETE /api/v1/users/{user_id}/roles/{role_id}` within the target `tenant`. Mutating assignments MUST verify an active role, require `can_edit` on `tenant:{tenant}` (or `assignee` on `role:admin` when `tenant == ""`), and verify `can_view` on `tenant:{tenant}` for `user_id` when `tenant != ""`.

#### Scenario: Assigning an active role to a user
- **WHEN** an authorized admin invokes `POST /api/v1/users/{user_id}/roles` with `role_id` belonging to an active role in the target `tenant` for an eligible `user_id`
- **THEN** `serve` enqueues the role assignment operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a user
- **WHEN** an authorized admin invokes `DELETE /api/v1/users/{user_id}/roles/{role_id}` for an active role in the target `tenant`
- **THEN** `serve` enqueues the role assignment removal and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Listing active roles assigned to a user
- **WHEN** a caller (`sub == user_id` or authorized admin) invokes `GET /api/v1/users/{user_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles assigned to `user_id` in the target `tenant`

### Requirement: Asynchronous Operation Status Inspection
Every queued management mutation SHALL return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}`, `operation_id`, and `status`. `GET /api/v1/operations/{operation_id}` SHALL return the status and terminal error fields for operations matching the caller's target `tenant`, or `404 Not Found` otherwise.

#### Scenario: Polling an operation queued in the target tenant
- **WHEN** an authenticated caller invokes `GET /api/v1/operations/{operation_id}` for a management operation whose envelope `tenant` matches the caller's target `tenant`
- **THEN** `serve` returns HTTP `200 OK` with `operation_id`, `status`, timestamps, and error fields when `status` is `failed`

#### Scenario: Hiding operations from other tenants or unknown IDs
- **WHEN** an authenticated caller invokes `GET /api/v1/operations/{operation_id}` for a nonexistent ID, a non-management work row, or an operation belonging to a different `tenant`
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`
