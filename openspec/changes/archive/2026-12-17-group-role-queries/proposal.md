# Proposal: Role Group Assignee Listing (`ListRoleGroups`)

## Why

The ReBAC management API exposes `GET /api/v1/roles/{role_id}/users` for direct user assignees of a role and `GET /api/v1/groups/{group_id}/roles` for roles assigned to a group, but it has no endpoint to list which groups hold a given role. Portal and service clients need a symmetric, cursor-paginated query over `group_roles` to display and audit group assignees of a role.

## What Changes

- Add `ListRoleGroups` (`GET /api/v1/roles/{role_id}/groups`) to `api/proto/v1/management.proto`, generated gRPC/gateway stubs, and OpenAPI definitions.
- Add `ListRoleGroups(ctx, tenant, roleID, after, pageSize)` to `ManagementRepository` and `PostgresManagementRepository` (`internal/repository/management.go`), sharing cursor pagination with `ListRoleUsers`.
- Implement `GRPCServer.ListRoleGroups` in `internal/service/management/grpc.go` with the same tenant-read gate, active-role check (`404 Not Found` on missing/deleted/cross-tenant role), and cursor validation as `ListRoleUsers`.

## Non-goals

- Changing `GET /api/v1/users/{user_id}/roles` or adding a separate effective-roles endpoint (tracked in a follow-up PR).
- Combining user and group assignees into a single `/assignees` endpoint (two `seq_id` sequences would require a composite cursor).
- Adding new database tables or migrations (`group_roles` and `idx_group_roles_role_seq` already exist).

## Capabilities

### Modified Capabilities

- `rebac-management-api`: Extend `Role Assignee Listing` with `GET /api/v1/roles/{role_id}/groups`.

## Affected Packages

`api/proto/v1/`, `api/v1/`, `openapi/`, `internal/repository/`, `internal/service/management/`, `server/rest/`, `tests/integration/management/`.

## Compatibility

Strictly additive: adds a new RPC and HTTP route with no breaking changes to existing endpoints or cursors.
