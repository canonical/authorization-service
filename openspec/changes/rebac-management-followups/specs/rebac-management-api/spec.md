# Delta Spec: rebac-management-api

## MODIFIED Requirements

### Requirement: Bounded Pagination
Every cursor-paginated endpoint SHALL default `page_size` to `50` and enforce a maximum `page_size` of `100`. Every paginated endpoint SHALL return opaque, versioned, endpoint-scoped `base64url` cursors in `next_cursor` and SHALL NOT accept raw integer sequence IDs. Values below `0`, values above `100`, malformed `after` cursors, or cursors from a different endpoint SHALL fail with HTTP `400 Bad Request` / gRPC `InvalidArgument`.

#### Scenario: Rejecting an oversized page
- **WHEN** a caller supplies `page_size > 100`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

#### Scenario: Returning and advancing an opaque cursor
- **WHEN** a caller lists a paginated endpoint with more rows than `page_size` and passes the returned `next_cursor` as `after` on the next request
- **THEN** `serve` returns an opaque `base64url` cursor on the first page and returns the next non-overlapping page on the follow-up request

#### Scenario: Rejecting a raw integer or cross-endpoint cursor
- **WHEN** a caller supplies a raw integer such as `after=42` or passes a cursor from `ListRoles` into `ListRoleUsers`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Permission Catalog Discovery and Reserved Type Exclusion
The service SHALL expose `GET /api/v1/permissions` returning directly assignable permission types for resource types that define `can_edit` (including `group` and `role`) and for temporary `<service>/group` (`*/group`) types. The service SHALL exclude core primitives (`user`, `service`), role/group membership relations (`role#assignee`, `group#member`), types lacking `can_edit` (except `*/group`), and computed-only relations.

#### Scenario: Listing assignable permissions for standardized and temporary scoped-group types
- **WHEN** an authenticated caller invokes `GET /api/v1/permissions` (optionally filtered by `resource_type=group` or `resource_type=role`)
- **THEN** `serve` returns HTTP `200 OK` listing assignable permission types for `can_edit`-bearing types (including `tenant`, `generic-asset`, `group`, and `role` with `can_delete`, `can_edit`, and `can_view`) and temporary `*/group` types while omitting `role#assignee`, `group#member`, `user`, and `service`

#### Scenario: Rejecting core role, group, and service types on permission endpoints
- **WHEN** a caller submits `resource_type` set to `service` or `user`, or submits `(resource_type="role", permission_type="assignee")` or `(resource_type="group", permission_type="member")`, in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

#### Scenario: Granting manageable group permissions to a role or user
- **WHEN** an authorized caller holding `can_edit` and `can_view` on `group:{group_id}` submits `(resource_type="group", resource_id="{group_id}", permission_type="can_view")` with a canonical lowercase UUID `{group_id}` to `POST /api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` validates the payload, enqueues the write operation, and returns HTTP `202 Accepted`

#### Scenario: Granting manageable role permissions to a role or user
- **WHEN** an authorized caller holding `can_edit` and `can_view` on `role:{role_id}` submits `(resource_type="role", resource_id="{role_id}", permission_type="can_view")` with a canonical lowercase UUID `{role_id}` to `POST /api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` validates the payload, enqueues the write operation, and returns HTTP `202 Accepted`

#### Scenario: Rejecting non-UUID group resource ID on permission endpoints
- **WHEN** a caller submits `resource_type` set to `group` or `role` with a `resource_id` that is not a canonical lowercase UUID in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

## ADDED Requirements

### Requirement: Authorization Service OpenFGA Module and URI-Scoped Route Rules
`authorization-service.fga` SHALL extend core `type role` with `can_delete`, `can_edit`, and `can_view` (`or assignee`). `authorization-service/rules.yaml` SHALL protect the 12 URI-scoped role and group endpoints using `role:{role_id}` and `group:{group_id}` checks without `can_access service:portal` or static `role:admin` rules. Role creation (`PUT /api/v1/roles/{role_id}`) and `GET /api/v1/operations/{operation_id}` SHALL remain excluded until `#193` lands.

#### Scenario: Authorizing URI-scoped role and group routes through ext_authz
- **WHEN** Envoy `ext_authz` evaluates any of the 8 role routes (`/api/v1/roles/{role_id}*`, `DELETE /api/v1/users/{user_id}/roles/{role_id}`) or 4 group routes (`/api/v1/groups/{group_id}*`)
- **THEN** `ext_authz` resolves `can_view`, `can_edit`, or `can_delete` directly on `role:{role_id}` or `group:{group_id}` according to the HTTP method

#### Scenario: Failing closed on excluded non-public routes
- **WHEN** Envoy `ext_authz` evaluates `PUT /api/v1/roles/{role_id}` or `GET /api/v1/operations/{operation_id}` before `#193` lands
- **THEN** `ext_authz` finds no matching route rule and denies the request fail-closed
