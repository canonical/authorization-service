# Design: Role Group Assignee Listing (`ListRoleGroups`)

## Context

`group_roles` already stores `(group_id, role_id, seq_id)` with `idx_group_roles_role_seq (role_id, seq_id)` in PostgreSQL, and `GET /api/v1/roles/{role_id}/users` already implements cursor-paginated role-assignee listing over `user_roles`. Adding `GET /api/v1/roles/{role_id}/groups` completes role-assignee inspection symmetrically.

## Decisions

### Decision 1: Separate `/roles/{role_id}/groups` endpoint mirroring `/roles/{role_id}/users`

Add `rpc ListRoleGroups(ListRoleGroupsRequest) returns (ListRoleGroupsResponse)` mapped to `GET /api/v1/roles/{role_id}/groups` with `tenant`, `role_id`, `after`, and `page_size` parameters, returning `group_ids` and `next_cursor`.

- **Why:** Keeping users and groups on separate endpoints preserves a single monotonic `seq_id` keyset cursor per table instead of requiring a composite cursor across `user_roles` and `group_roles`.
- **Auth & validation:** Share `prepareRoleSubjectList` with `ListRoleUsers` so both endpoints enforce identical `auth`, `requireTenantRead`, UUID `role_id` validation, active-role existence (`404 Not Found`), and `after`/`page_size` normalization.

### Decision 2: Shared repository query helper (`listRoleSubjects`)

Extract `listRoleSubjects` in `internal/repository/management.go` to execute keyset-paginated `SELECT <subject_col>, seq_id` queries joining `roles` with `r.tenant = $2 AND r.deleted_at IS NULL` for both `ListRoleUsers` and `ListRoleGroups`.

## Schema & Index Verification

No new migration is required. `ListRoleGroups` uses the existing `group_roles` table and `idx_group_roles_role_seq (role_id, seq_id)` index (`00004_rebac_management_schema.sql`).
