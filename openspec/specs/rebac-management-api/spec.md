# rebac-management-api Specification

## Purpose

Defines the domain-level gRPC and HTTP REST APIs on `serve` for managing roles, user-to-role assignments, group-to-role assignments, and resource permissions, while supporting filtered direct permission queries, role-assignee listing, idempotent replay, and asynchronous operation tracking.

Goals:
- Expose a consistent ReBAC management contract over gRPC and REST without leaking raw authorization-engine tuples or model DSL to clients.
- Route all permission, user-role, and group-role mutations through the durable work queue (`202 Accepted`) to preserve one write pipeline.
- Enforce handler-level authorization (`can_grant`, anti-escalation, and tenant isolation) with caller contextual `groups` injected before queueing work; mesh `rules.yaml` route setup is deferred to #159 (with portal bootstrap onboarding tracked in #158).
- Serve `GET /api/v1/users/{user_id}/permissions`, `GET /api/v1/roles/{role_id}/permissions`, and read-only `GET /api/v1/groups/{group_id}/permissions` as direct-link cursor-paginated projections with model-aware `permission_type` filtering (`can_grant`, concentric relations, and `exact=true`), while `GET /api/v1/users/{user_id}/roles`, `GET /api/v1/groups/{group_id}/roles`, and `GET /api/v1/roles/{role_id}/users` expose stored role links.

Non-goals:
- Persisting `user -> group` membership in PostgreSQL or OpenFGA (kept ephemeral in STS `TokenClaims.groups` per PR #149).
- Exposing `POST` or `DELETE` on `/api/v1/groups/{group_id}/permissions`.
- Modeling `type group` as a full OpenFGA resource type with `can_view`/`can_edit` relations (deferred to #153).
- Deriving resource tenancy for direct user grants on tenant-ambiguous resources (deferred to #160).
- Adding `authz/model/services/authorization-service/rules.yaml` route rules (#159) or bootstrapping route-level `can_access` grants on `service:authorization-service` in the portal deployment (#158).
- Hosting management APIs or operating modes on `worker`, introducing a second JWKS verifier, or Phase 2 design changes (#138, #159).

Key decisions:
- **Host on `serve` over `worker`**: `serve` already owns gRPC, REST, database, authorization engine, and STS JWKS clients; `worker` stays a background processor. Only `serve` initializes the management service.
- **Direct-links-only permission projections over server-side role/group expansion**: Because `user -> group` membership is ephemeral and absent from PostgreSQL, server-side `UNION ALL` expansion creates asymmetric results between self queries and admin queries for other users. Returning stored direct links on `users`, `roles`, and `groups` permission endpoints keeps every query an exact single-table Index-Only Scan while preserving `permission_type` / `can_grant` / `exact` filtering and letting UIs compose links from `users/{id}/roles`, `groups/{id}/roles`, and `roles/{id}/users`.
- **Ephemeral `user -> group`, persisted `group -> role` soft link**: PostgreSQL stores `group_roles (group_id, role_id)` in lockstep with OpenFGA `(group:<gid>#member, assignee, role:<uuid>)` tuples, matching `user_roles`.
- **Interim group read gate until #153**: Until `type group` defines resource access relations in OpenFGA, `GET /api/v1/groups/{group_id}/roles` and `GET /api/v1/groups/{group_id}/permissions` authorize callers who hold `member` on `group:{group_id}` (via contextual `TokenClaims.groups`) or hold tenant/global admin access.
- **Asynchronous queue writes with caller/RPC/tenant-scoped idempotency**: Queueing atomic envelopes avoids holding database transactions across external RPCs, while `request_hash` fingerprinting on `permission_update_work` makes `Idempotency-Key` replay safe and rejects mismatched reuse with `409 Conflict`.
- **Computed `can_grant` alias without `owner`**: Builds on PR #149's `owner`-free `core.fga` and maps `can_grant` to each resource's top relation (`can_delete`, `can_administer`, or `editor`).
- **No `condition tenant_match`**: Building on PR #149's removal of `condition tenant_match`, this specification carries no per-rule or per-decision tenant condition enforcement (resolving #154). Tenant scoping uses explicit field presence on the optional `tenant` parameter, tenant-scoped role UUIDs, and `tenant:{tenant}` / global `role:admin` admin gates.
- **Natural-key batch revocation over surrogate grant IDs**: Clients revoke permissions by `(resource_type, resource_id, permission_type)` without requiring a database row lookup first, and revocations do not require target-user tenant membership so offboarded users can be cleaned up.

Backward compatibility:
- Additive `/api/v1/*` endpoints and gRPC service definitions preserve `/healthz`, `listen`, and `worker` behavior while building on PR #149's `TokenClaims` and `core.fga` model contract and removing process-wide `multitenancy_enabled` gating.

## Requirements

### Requirement: Management API Hosting and Transport Parity
The `serve` command SHALL expose the ReBAC management service on both the gRPC server and the HTTP REST gateway under `/api/v1/*` while keeping `GET /healthz` unauthenticated and `worker` free of management endpoints.

#### Scenario: Serving management endpoints over gRPC and REST on serve
- **WHEN** `authorization-service serve` starts with valid configuration
- **THEN** `serve` registers the ReBAC management RPCs on the gRPC server and mounts the `/api/v1/*` routes on the REST gateway alongside unauthenticated `GET /healthz`

#### Scenario: Worker exposes no management endpoints
- **WHEN** `authorization-service worker` runs
- **THEN** `worker` processes queued work rows and serves `GET /healthz` without exposing `/api/v1/*` routes

### Requirement: Management Initialization Scope
Only `serve` SHALL initialize the management service and read the authorization model for management operations. One-off commands that do not invoke management RPCs SHALL NOT fail because management initialization failed.

#### Scenario: Running authz check without management initialization
- **WHEN** an operator runs `authorization-service authz check` with valid external-authorization configuration but the management model cannot be read
- **THEN** the command still performs the external-authorization check

### Requirement: Published Management API Contract
The published OpenAPI contract SHALL describe the authentication requirement, success responses, asynchronous `202 Accepted` responses, and `Location` header for every management operation.

#### Scenario: Reading the published contract
- **WHEN** a client reads the generated OpenAPI document
- **THEN** each management operation declares bearer authentication and its documented success response, and each asynchronous mutation declares the `202` response and `Location` header

### Requirement: STS Bearer Token Authentication, Contextual Groups, and Tenant Scoping
Every `/api/v1/*` endpoint SHALL verify the `Bearer` JWT via STS JWKS, decode `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`), and resolve `tenant` from the optional request parameter. An omitted parameter SHALL default to `tenant_id` or `""`. An explicitly supplied empty parameter SHALL select global scope even when the token carries a `tenant_id`. `serve` SHALL validate and deduplicate `groups` and inject `(user:{sub}, member, group:{g})` contextual tuples on every management `BatchCheck`.

#### Scenario: Rejecting missing, invalid, or malformed-group Bearer tokens
- **WHEN** a client calls any `/api/v1/*` endpoint without a `Bearer` token, with an expired token, with a signature verification failure, with an empty `sub` claim, or with a malformed or oversized `groups` claim
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` / gRPC `Unauthenticated` before calling OpenFGA

#### Scenario: Defaulting target tenant from STS token tenant_id claim
- **WHEN** a client calls an `/api/v1/*` endpoint without an explicit `tenant` parameter and the verified token carries `tenant_id = "300"`
- **THEN** `serve` scopes the request to `tenant = "300"`

#### Scenario: Selecting global scope with an explicitly empty tenant
- **WHEN** a client with `tenant_id = "300"` supplies `tenant = ""`
- **THEN** `serve` resolves the request to global scope and applies the global authorization gates

#### Scenario: Global or explicit tenant scoping without token tenant_id lock-in
- **WHEN** a client calls an `/api/v1/*` endpoint with no `tenant_id` claim (resolving `tenant = ""`) or supplies an explicit `tenant` parameter (`""` or `"400"`)
- **THEN** `serve` authenticates the caller and evaluates authorization gates against the resolved target `tenant`

#### Scenario: Authorizing a group-backed caller via contextual tuples
- **WHEN** a caller's verified token carries `groups = ["<group-uuid>"]`, OpenFGA stores `(group:<group-uuid>#member, assignee, role:<role-uuid>)` granting admin or `can_grant` access, and no `user -> group` tuple exists in OpenFGA
- **THEN** `serve` attaches `(user:{sub}, member, group:<group-uuid>)` as a contextual tuple to its management `BatchCheck` calls and authorizes the request

### Requirement: Canonical Role Identifiers
Role IDs used in management requests and role-assignment tuples SHALL use the canonical lowercase UUID form. Non-canonical UUID spellings SHALL NOT alias a different OpenFGA role object.

#### Scenario: Rejecting a non-canonical role UUID
- **WHEN** a caller supplies an uppercase, raw-hex, braced, or URN-form UUID for a role
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Bounded Pagination
Every cursor-paginated endpoint SHALL enforce a documented maximum `page_size`. Values above the maximum SHALL be rejected with `InvalidArgument`.

#### Scenario: Rejecting an oversized page
- **WHEN** a caller supplies a `page_size` greater than the documented maximum
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Idempotent Mutation Replay
Every management mutation SHALL accept an `Idempotency-Key` header. The service SHALL scope the key to the caller, RPC, and target tenant. A retry with the same key and identical request SHALL return the original operation. A retry with the same key and a different request SHALL be rejected.

#### Scenario: Replaying an identical mutation
- **WHEN** a caller repeats a mutation with the same `Idempotency-Key` and identical request body
- **THEN** `serve` returns the original `operation_id` without enqueueing another work row

#### Scenario: Reusing a key for a different mutation
- **WHEN** a caller reuses an `Idempotency-Key` with a different RPC or request body
- **THEN** `serve` rejects the request with HTTP `409 Conflict` / gRPC `AlreadyExists` and leaves the original operation unchanged

### Requirement: Role Lifecycle Management
The service SHALL expose `GET /api/v1/roles`, `GET /api/v1/roles/{role_id}`, `PUT /api/v1/roles/{role_id}`, and `DELETE /api/v1/roles/{role_id}` within the target `tenant`. Mutating a role MUST require `can_edit` on `tenant:{tenant}` when `tenant != ""`, or `assignee` on `role:admin` when `tenant == ""`. Deleting a role MUST soft-delete it immediately and enqueue asynchronous cleanup.

#### Scenario: Upserting and reading a role
- **WHEN** an authorized caller sends `PUT /api/v1/roles/{role_id}` with a canonical UUID `role_id` and non-empty `name`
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
- **THEN** `serve` marks the role deleted so subsequent `GET /api/v1/roles`, `GET /api/v1/roles/{role_id}/users`, `GET /api/v1/users/{user_id}/roles`, and `GET /api/v1/groups/{group_id}/roles` exclude it immediately, enqueues cleanup of the role's user assignments, group assignments, and resource permissions, and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: Role Assignee Listing
The service SHALL expose `GET /api/v1/roles/{role_id}/users` returning the users directly assigned to an active role in the target tenant. The response SHALL use cursor pagination with `after` and `page_size`. The service SHALL exclude group-inherited assignments and soft-deleted roles.

#### Scenario: Listing users assigned to a role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` for an active role in the caller's tenant
- **THEN** `serve` returns HTTP `200 OK` with the directly assigned user IDs ordered by cursor sequence and a `next_cursor` when more results exist

#### Scenario: Rejecting role-assignee listing for an unknown or deleted role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` for a role that does not exist, belongs to another tenant, or is soft-deleted
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`

### Requirement: Permission Catalog Discovery
The service SHALL expose `GET /api/v1/permissions` returning the resource types and directly assignable permission types defined in the active authorization model, excluding computed-only alias relations such as `can_grant`.

#### Scenario: Listing assignable permissions per resource type
- **WHEN** an authenticated caller invokes `GET /api/v1/permissions` (optionally filtered by `resource_type`)
- **THEN** `serve` returns HTTP `200 OK` listing each matching resource type and its assignable permission types while omitting computed-only relations

### Requirement: Model Inspection Robustness
The service SHALL build its permission catalog and filter expansion from the active authorization model. Unsupported rewrite forms SHALL fail only when a management operation requires them. Unrelated relations SHALL NOT prevent service startup.

#### Scenario: Starting with an unrelated tuple-to-userset relation
- **WHEN** the authorization model contains a `from` relation on a type or relation that management operations do not use
- **THEN** `serve` starts successfully and serves the management API

#### Scenario: Rejecting an unsupported rewrite used by a managed relation
- **WHEN** a managed relation uses intersection or difference semantics that the service cannot represent as a direct-relation filter
- **THEN** the affected catalog or filter operation fails with a clear error instead of returning an over-approximated result

#### Scenario: Expanding a group-only stored relation
- **WHEN** a concentric relation includes a stored relation whose direct subject type is `group#member`
- **THEN** permission-type expansion includes that stored relation

### Requirement: Payload Inspection and Anti-Escalation on Resource Grants
Before enqueueing `POST` or `DELETE` on `/api/v1/roles/{role_id}/permissions` or `/api/v1/users/{user_id}/permissions`, `serve` SHALL validate 1 to 50 assignable items and verify that the caller holds `can_grant` and `permission_type` on every target resource. The target-user tenant-membership gate SHALL apply only to grants, not revocations.

#### Scenario: Granting permissions on resources the caller controls
- **WHEN** an authenticated caller holds `can_grant` and `can_edit` on `svc-x/contract:1` under the target `tenant` and sends `POST /api/v1/users/{user_id}/permissions` for an eligible `user_id` with `(svc-x/contract, 1, can_edit)`
- **THEN** `serve` enqueues the atomic write operation into `permission_update_work` and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Denying grant when caller lacks can_grant
- **WHEN** a caller lacks `can_grant` on `svc-x/contract:1`
- **THEN** `serve` rejects the entire request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying grant to a user or role outside a non-empty tenant
- **WHEN** `tenant != ""` and a caller attempts to grant permissions to a `role_id` not active in `tenant` or a `user_id` lacking `can_view` on `tenant:{tenant}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Revoking permissions after the target user leaves the tenant
- **WHEN** an authorized caller revokes direct permissions from a `user_id` that no longer has `can_view` on `tenant:{tenant}`
- **THEN** `serve` validates the caller and payload, enqueues the revocation, and returns HTTP `202 Accepted`

#### Scenario: Denying role permission mutation by non-admin caller
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or lacking `assignee` on `role:admin` (when `tenant == ""`) invokes `POST` or `DELETE /api/v1/roles/{role_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Rejecting empty, oversized, or non-assignable permission payloads
- **WHEN** a caller submits 0 items, more than 50 items, an unknown `resource_type`, or a computed-only `permission_type` such as `can_grant` in a `POST` or `DELETE` permissions payload
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

### Requirement: Role Permission Listing and Natural-Key Revocation
The service SHALL expose `GET /api/v1/roles/{role_id}/permissions` with cursor pagination (`after`, `page_size`) and filters (`resource_type`, `resource_id`, `permission_type`, `exact`), expanding `permission_type` across implied concentric relations unless `exact=true`, and `DELETE /api/v1/roles/{role_id}/permissions` for 1 to 50 natural-key items. Reads SHALL require tenant read access and SHALL authorize before revealing whether the role exists.

#### Scenario: Filtering and paginating permissions granted to a role
- **WHEN** an authenticated caller with tenant read access invokes `GET /api/v1/roles/{role_id}/permissions` for an active role in the caller's tenant with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters
- **THEN** `serve` returns HTTP `200 OK` with matching permissions ordered by cursor sequence with `next_cursor`

#### Scenario: Hiding role existence from an unauthorized caller
- **WHEN** a caller without tenant read access invokes `GET /api/v1/roles/{role_id}/permissions`
- **THEN** `serve` returns HTTP `403 Forbidden` / gRPC `PermissionDenied` without revealing whether the role exists

#### Scenario: Revoking role permissions by natural key
- **WHEN** an authorized caller invokes `DELETE /api/v1/roles/{role_id}/permissions` with 1 to 50 valid `(resource_type, resource_id, permission_type)` items that pass payload inspection
- **THEN** `serve` enqueues the delete operations and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: Direct User Permission Listing and Filtering
The service SHALL expose `GET /api/v1/users/{user_id}/permissions` returning cursor-paginated direct `user:{user_id}` resource grants (excluding `role` `assignee` rows) in the target `tenant` without expanding roles or groups. It SHALL support `resource_type`, `resource_id`, `permission_type` (expanding `can_grant` and concentric relations across applicable types unless `exact=true`), and `exact` filters.

#### Scenario: User lists own direct permissions
- **WHEN** a caller with `sub == user_id` invokes `GET /api/v1/users/{user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` containing direct resource permissions stored for `user:{user_id}` within the target `tenant`, ordered by cursor sequence with `next_cursor`

#### Scenario: Filtering direct user permissions via can_grant without resource_type
- **WHEN** a caller invokes `GET /api/v1/users/{user_id}/permissions?permission_type=can_grant`
- **THEN** `serve` resolves `can_grant` across all applicable resource types and returns matching direct grants

#### Scenario: Filtering direct user permissions via can_grant
- **WHEN** a caller invokes `GET /api/v1/users/{user_id}/permissions?resource_type=svc-x/contract&permission_type=can_grant`
- **THEN** `serve` resolves `can_grant` to the underlying stored relation(s) defined in the authorization model (such as `can_delete` or `can_administer`) and returns cursor-paginated direct resource grants matching those relations

#### Scenario: Implied concentric relation match versus exact filter mode
- **WHEN** a user holds direct stored `can_delete` on `svc-x/contract:1` and invokes `GET /api/v1/users/{user_id}/permissions?resource_type=svc-x/contract&permission_type=can_view`
- **THEN** `serve` returns `svc-x/contract:1` by default and omits it when `exact=true` is set

#### Scenario: Non-admin caller denied when reading another user's permissions
- **WHEN** a caller invokes `GET /api/v1/users/{other_user_id}/permissions` where `other_user_id != sub` and lacks `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`)
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Admin reads another user's direct permissions
- **WHEN** an authorized tenant or platform admin invokes `GET /api/v1/users/{other_user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` with `other_user_id`'s direct resource permissions within the target `tenant`

### Requirement: User Role Assignment Management
The service SHALL expose `GET /api/v1/users/{user_id}/roles`, `POST /api/v1/users/{user_id}/roles`, and `DELETE /api/v1/users/{user_id}/roles/{role_id}` within the target `tenant`. Assignment and removal MUST verify an active role and require `can_edit` on `tenant:{tenant}` (or `assignee` on `role:admin` when `tenant == ""`). Only assignment SHALL verify `can_view` on `tenant:{tenant}` for `user_id` when `tenant != ""`; removal SHALL NOT require current tenant membership.

#### Scenario: Assigning an active role to a user
- **WHEN** an authorized admin invokes `POST /api/v1/users/{user_id}/roles` with `role_id` belonging to an active role in the target `tenant` for an eligible `user_id`
- **THEN** `serve` enqueues the role assignment operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment after the user leaves the tenant
- **WHEN** an authorized admin invokes `DELETE /api/v1/users/{user_id}/roles/{role_id}` for an active role and the target user no longer has `can_view` on `tenant:{tenant}`
- **THEN** `serve` enqueues the removal and returns HTTP `202 Accepted`

#### Scenario: Removing a role assignment from a user
- **WHEN** an authorized admin invokes `DELETE /api/v1/users/{user_id}/roles/{role_id}` for an active role in the target `tenant`
- **THEN** `serve` enqueues the role assignment removal and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Listing active persisted roles assigned to a user
- **WHEN** a caller (`sub == user_id` or authorized admin) invokes `GET /api/v1/users/{user_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles persisted in `user_roles` for `user_id` in the target `tenant`

### Requirement: Group Role Assignment Management
The service SHALL expose `GET`, `POST`, and `DELETE` on `/api/v1/groups/{group_id}/roles` (`DELETE` with `/{role_id}`) in the target `tenant`, persisting `group -> role` links while `user -> group` stays ephemeral. Reads SHALL require contextual `member` on `group:{group_id}` or tenant/global admin (until #153). Writes MUST validate `group_id`, verify an active role in `tenant`, and require tenant/global admin.

#### Scenario: Assigning an active role to a group
- **WHEN** an authorized admin invokes `POST /api/v1/groups/{group_id}/roles` with a valid `group_id` and a `role_id` belonging to an active role in the target `tenant`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` write operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a group
- **WHEN** an authorized admin invokes `DELETE /api/v1/groups/{group_id}/roles/{role_id}` with a valid `group_id` for an active role in the target `tenant`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` delete operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Rejecting malformed group_id on group assignment
- **WHEN** a caller invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles` with an invalid `group_id` (empty, `*`, >250 bytes, or containing `#`, `:`, whitespace, or control characters)
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

#### Scenario: Denying group role mutation by unauthorized caller or inactive role
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`), or targeting a `role_id` not active in the target `tenant`, invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Group member or admin lists active roles assigned to a group
- **WHEN** a caller whose contextual `TokenClaims.groups` includes `group_id`, or an authorized tenant or platform admin, invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles assigned to `group_id` in the target `tenant`

#### Scenario: Non-member non-admin caller denied when listing group roles
- **WHEN** a caller who is neither a contextual `member` of `group:{group_id}` nor an authorized tenant or platform admin invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

### Requirement: Read-Only Direct Group Permission Listing
The service SHALL expose read-only `GET /api/v1/groups/{group_id}/permissions` returning direct stored `group:{group_id}#member` resource grants (excluding `role` `assignee` rows) in the target `tenant`, cursor-paginated with `resource_type`, `resource_id`, `permission_type` (concentric/`can_grant` expansion unless `exact=true`), and `exact` filters, using the group read gate. It SHALL NOT expose `POST` or `DELETE` on this path.

#### Scenario: Filtering and paginating direct permissions granted to a group
- **WHEN** a contextual `member` of `group:{group_id}` or an authorized tenant or platform admin invokes `GET /api/v1/groups/{group_id}/permissions` with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters
- **THEN** `serve` returns HTTP `200 OK` with direct `group:{group_id}#member` resource permissions (excluding `role` `assignee` rows) matching the filters and ordered by cursor sequence with `next_cursor`

#### Scenario: Denying unauthorized caller on direct group permissions
- **WHEN** a caller who is neither a contextual `member` of `group:{group_id}` nor an authorized tenant or platform admin invokes `GET /api/v1/groups/{group_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

### Requirement: Asynchronous Operation Status Inspection
Every queued management mutation SHALL return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}`, `operation_id`, and `status`. `GET /api/v1/operations/{operation_id}` SHALL return the status and terminal error fields only for failed operations matching the caller's target `tenant`, or `404 Not Found` otherwise.

#### Scenario: Polling an operation queued in the target tenant
- **WHEN** an authenticated caller invokes `GET /api/v1/operations/{operation_id}` for a management operation whose envelope `tenant` matches the caller's target `tenant`
- **THEN** `serve` returns HTTP `200 OK` with `operation_id`, `status`, timestamps, and error fields only when `status` is `failed`

#### Scenario: Completed operation does not expose a stale error
- **WHEN** an operation fails transiently, retries, and completes successfully
- **THEN** `serve` returns `status = "completed"` and no error fields

#### Scenario: Hiding operations from other tenants or unknown IDs
- **WHEN** an authenticated caller invokes `GET /api/v1/operations/{operation_id}` for a nonexistent ID, a non-management work row, or an operation belonging to a different `tenant`
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`
