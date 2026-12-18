# Spec Delta: rebac-management-api

## MODIFIED Requirements

### Requirement: STS Bearer Token Authentication, Contextual Groups, and Tenant Scoping
Every `/api/v1/*` endpoint SHALL verify the `Bearer` JWT via STS JWKS and decode `sts.v1.TokenClaims`. Non-group endpoints SHALL resolve `tenant` by field presence (omitted uses `tenant_id`; `""` selects global). Group endpoints SHALL reject empty `jwt.tenant_id` or a mismatched `tenant` with `403`. `serve` SHALL lowercase and deduplicate UUID `groups` (max 100) into contextual `group:{uuid}#member` tuples.

#### Scenario: Rejecting missing, invalid, or malformed-group Bearer tokens
- **WHEN** a client calls any `/api/v1/*` endpoint without a `Bearer` token, with an expired or invalid token, with an empty `sub` claim, or with a malformed or non-UUID `groups` claim
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` / gRPC `Unauthenticated` before calling OpenFGA

#### Scenario: Defaulting target tenant from STS token tenant_id claim
- **WHEN** a client calls an `/api/v1/*` endpoint without an explicit `tenant` parameter and the verified token carries `tenant_id = "300"`
- **THEN** `serve` scopes the request to `tenant = "300"`

#### Scenario: Selecting global scope with an explicitly empty tenant
- **WHEN** a client with `tenant_id = "300"` supplies `tenant = ""` on a non-group endpoint
- **THEN** `serve` resolves the request to global scope and applies the global authorization gates

#### Scenario: Global or explicit tenant scoping without token tenant_id lock-in
- **WHEN** a client calls a non-group `/api/v1/*` endpoint with no `tenant_id` claim or supplies an explicit `tenant` parameter (`""` or `"400"`)
- **THEN** `serve` authenticates the caller and evaluates authorization gates against the resolved target `tenant`

#### Scenario: Rejecting empty token tenant or mismatched tenant on group endpoints
- **WHEN** a client calls `/api/v1/groups/{group_id}/{roles,permissions}` with an empty `jwt.tenant_id` or with an explicit `tenant` parameter differing from `jwt.tenant_id`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` before querying OpenFGA or PostgreSQL

#### Scenario: Authorizing a group-backed caller via contextual tuples
- **WHEN** a caller's verified token carries `groups = ["11111111-2222-4333-8444-555555555555"]`, OpenFGA stores `(group:11111111-2222-4333-8444-555555555555#member, assignee, role:{role_id})` granting admin or `can_edit` access, and no `user -> group` tuple exists in OpenFGA
- **THEN** `serve` attaches `(user:{sub}, member, group:11111111-2222-4333-8444-555555555555)` as a contextual tuple to its management `BatchCheck` calls and authorizes the request

### Requirement: Permission Catalog Discovery and Reserved Type Exclusion
The service SHALL expose `GET /api/v1/permissions` returning directly assignable permission types for resource types that define `can_edit` (including `group`) and for temporary `<service>/group` (`*/group`) types. The service SHALL exclude core primitives (`user`, `role`, `service`), contextual relations (`group#member`), types lacking `can_edit` (except `*/group`), and computed-only relations.

#### Scenario: Listing assignable permissions for standardized and temporary scoped-group types
- **WHEN** an authenticated caller invokes `GET /api/v1/permissions` (optionally filtered by `resource_type=group`)
- **THEN** `serve` returns HTTP `200 OK` listing assignable permission types for `can_edit`-bearing resource types (including `tenant`, `generic-asset`, and `group` with `can_delete`, `can_edit`, and `can_view`) and temporary `*/group` types while omitting `group#member`, `user`, `role`, and `service`

#### Scenario: Rejecting core role, group, and service types on permission endpoints
- **WHEN** a caller submits `resource_type` set to `role`, `service`, or `user`, or submits `(resource_type="group", permission_type="member")`, in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

#### Scenario: Granting manageable group permissions to a role or user
- **WHEN** an authorized caller holding `can_edit` and `can_view` on `group:{group_id}` submits `(resource_type="group", resource_id="{group_id}", permission_type="can_view")` with a canonical lowercase UUID `{group_id}` to `POST /api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` validates the payload, enqueues the write operation, and returns HTTP `202 Accepted`

#### Scenario: Rejecting non-UUID group resource ID on permission endpoints
- **WHEN** a caller submits `(resource_type="group", resource_id="{group_id}")` where `{group_id}` is not a canonical lowercase UUID in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Read-Only Direct Group Permission Listing
The service SHALL expose read-only `GET /api/v1/groups/{group_id}/permissions` scoped strictly to `jwt.tenant_id` with `resource_type`, `resource_id`, `permission_type`, and `exact` filters. It SHALL return cursor-paginated direct `group:{group_id}#member` grants, excluding `role` `assignee` rows. Reads SHALL require `can_view` on `group:{group_id}` and reject empty or mismatched tenants. `POST` and `DELETE` SHALL NOT be exposed.

#### Scenario: Filtering and paginating direct permissions granted to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_view` on `group:{group_id}` (directly, via an assigned role, or via contextual `member`) invokes `GET /api/v1/groups/{group_id}/permissions` with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters and no conflicting `tenant` parameter
- **THEN** `serve` returns HTTP `200 OK` with direct `group:{group_id}#member` resource permissions in tenant `"300"` (excluding `role` `assignee` rows) ordered by cursor sequence with `next_cursor`

#### Scenario: Denying unauthorized caller on direct group permissions
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who lacks `can_view` on `group:{group_id}` invokes `GET /api/v1/groups/{group_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Denying direct-grant tenant admin without group permission
- **WHEN** a caller holds a direct `can_delete` or `can_edit` grant on `tenant:"300"` without holding the tenant `admin` system role or `can_view` on `group:{group_id}` and invokes `GET /api/v1/groups/{group_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` because direct tenant grants do not inherit group permissions (`#179` tracks the open parent-tenant question; tenant admins must hold the tenant `admin` role)

#### Scenario: Rejecting missing jwt.tenant_id or mismatched tenant parameter on group permissions
- **WHEN** a caller invokes `GET /api/v1/groups/{group_id}/permissions` with an empty `jwt.tenant_id` or with `?tenant="400"` while `jwt.tenant_id = "300"`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` before querying PostgreSQL

#### Scenario: Rejecting non-canonical group_id on group permission read
- **WHEN** a caller invokes `GET /api/v1/groups/{group_id}/permissions` with a `group_id` that is not a canonical lowercase UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Group Role Assignment Management
`serve` SHALL expose `GET`, `POST`, `DELETE` on `/api/v1/groups/{group_id}/roles` scoped to `jwt.tenant_id` and reject empty or mismatched tenants. Reads SHALL require `can_view` on `group:{group_id}`. Writes SHALL require `can_edit` on `group:{group_id}` and an active `role_id` in `jwt.tenant_id`. `serve` SHALL NOT yet restrict which active role a `can_edit` holder assigns or removes (`#160`), so a tenant `editor` or direct grantee can assign `admin` or remove roles.

#### Scenario: Assigning an active role to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_edit` on `group:{group_id}` (such as a tenant `editor` or direct grantee) invokes `POST /api/v1/groups/{group_id}/roles` with a valid `group_id` and an active `role_id` in tenant `"300"` (including the tenant `admin` role until `#160`)
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` write operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_edit` on `group:{group_id}` invokes `DELETE /api/v1/groups/{group_id}/roles/{role_id}` with a valid `group_id` and an active `role_id` in tenant `"300"`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` delete operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Rejecting malformed group_id on group assignment
- **WHEN** a caller invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles` with a `group_id` that is not a canonical lowercase UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

#### Scenario: Denying group role mutation by unauthorized caller or inactive role
- **WHEN** a caller lacking `can_edit` on `group:{group_id}`, or targeting a `role_id` not active in `jwt.tenant_id`, invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Group member or admin lists active roles assigned to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_view` on `group:{group_id}` (directly, via an assigned role, or via contextual `member`) invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles assigned to `group_id` in tenant `"300"`

#### Scenario: Non-member non-admin caller denied when listing group roles
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who lacks `can_view` on `group:{group_id}` invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Denying direct-grant tenant admin without group edit permission
- **WHEN** a caller holds a direct `can_delete` or `can_edit` grant on `tenant:"300"` without holding the tenant `admin` system role or `can_edit` on `group:{group_id}` and invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` because direct tenant grants do not inherit group permissions (`#179` tracks the open parent-tenant question; tenant admins must hold the tenant `admin` role)

#### Scenario: Rejecting empty jwt.tenant_id or mismatched tenant parameter on group roles
- **WHEN** a caller invokes `GET`, `POST`, or `DELETE` on `/api/v1/groups/{group_id}/roles` with an empty `jwt.tenant_id` or with a `tenant` parameter differing from `jwt.tenant_id`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing
