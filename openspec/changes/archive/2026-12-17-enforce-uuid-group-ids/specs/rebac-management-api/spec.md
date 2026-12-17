# Spec Delta

## ADDED Requirements

### Requirement: Canonical Group Identifiers
The `group_id` path parameter on group endpoints SHALL use the canonical lowercase UUID form. Non-canonical UUID spellings SHALL NOT alias a different OpenFGA group object.

#### Scenario: Rejecting a non-canonical group_id path parameter
- **WHEN** a caller invokes a group endpoint with a `group_id` that is an uppercase, braced, URN, or unhyphenated UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

## MODIFIED Requirements

### Requirement: STS Bearer Token Authentication, Contextual Groups, and Tenant Scoping
Every `/api/v1/*` endpoint SHALL verify the `Bearer` JWT via STS JWKS and decode `sts.v1.TokenClaims`. Each endpoint SHALL resolve `tenant` by field presence (omitted defaults to `tenant_id` or `""`; explicit `""` selects global). `serve` SHALL accept standard, braced, URN, or unhyphenated UUIDs (any version, including nil), lowercase and deduplicate `groups` (max 100), and inject `(user:{sub}, member, group:{group_uuid})` tuples on each `BatchCheck`.

#### Scenario: Rejecting missing, invalid, or malformed-group Bearer tokens
- **WHEN** a client calls any `/api/v1/*` endpoint without a `Bearer` token, with an expired or invalid token, with an empty `sub` claim, or with a malformed or non-UUID `groups` claim
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` / gRPC `Unauthenticated` before calling OpenFGA

#### Scenario: Defaulting target tenant from STS token tenant_id claim
- **WHEN** a client calls an `/api/v1/*` endpoint without an explicit `tenant` parameter and the verified token carries `tenant_id = "300"`
- **THEN** `serve` scopes the request to `tenant = "300"`

#### Scenario: Selecting global scope with an explicitly empty tenant
- **WHEN** a client with `tenant_id = "300"` supplies `tenant = ""`
- **THEN** `serve` resolves the request to global scope and applies the global authorization gates

#### Scenario: Global or explicit tenant scoping without token tenant_id lock-in
- **WHEN** a client calls an `/api/v1/*` endpoint with no `tenant_id` claim or supplies an explicit `tenant` parameter (`""` or `"400"`)
- **THEN** `serve` authenticates the caller and evaluates authorization gates against the resolved target `tenant`

#### Scenario: Authorizing a group-backed caller via contextual tuples
- **WHEN** a caller's verified token carries `groups = ["11111111-2222-4333-8444-555555555555"]`, OpenFGA stores `(group:11111111-2222-4333-8444-555555555555#member, assignee, role:{role_id})` granting admin or `can_edit` access, and no `user -> group` tuple exists in OpenFGA
- **THEN** `serve` attaches `(user:{sub}, member, group:11111111-2222-4333-8444-555555555555)` as a contextual tuple to its management `BatchCheck` calls and authorizes the request

### Requirement: Group Role Assignment Management
The service SHALL expose `GET`, `POST`, and `DELETE` on `/api/v1/groups/{group_id}/roles` and `/roles/{role_id}`. It SHALL persist `group -> role` links while keeping `user -> group` ephemeral. Reads SHALL require contextual `member` on `group:{group_id}` with tenant read access, or tenant/global admin (until #153). Reads and writes SHALL require a canonical lowercase UUID `group_id`. Writes SHALL verify an active role and require tenant/global admin.

#### Scenario: Assigning an active role to a group
- **WHEN** an authorized admin invokes `POST /api/v1/groups/{group_id}/roles` with a valid `group_id` and a `role_id` belonging to an active role in the target `tenant`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` write operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a group
- **WHEN** an authorized admin invokes `DELETE /api/v1/groups/{group_id}/roles/{role_id}` with a valid `group_id` for an active role in the target `tenant`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` delete operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Rejecting malformed group_id on group assignment
- **WHEN** a caller invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles` with a `group_id` that is not a canonical lowercase UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

#### Scenario: Denying group role mutation by unauthorized caller or inactive role
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`), or targeting a `role_id` not active in the target `tenant`, invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Group member or admin lists active roles assigned to a group
- **WHEN** a caller whose contextual `TokenClaims.groups` includes `group_id` and holds tenant read access, or an authorized tenant or platform admin, invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles assigned to `group_id` in the target `tenant`

#### Scenario: Non-member non-admin caller denied when listing group roles
- **WHEN** a caller who is neither a contextual `member` of `group:{group_id}` with tenant read access nor an authorized tenant or platform admin invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`
