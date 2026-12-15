# Proposal

## Why

Portal applications need domain APIs to manage roles, user-role links, group-role links, and resource permissions without exposing raw tuples. Hosting these APIs on `serve` and routing writes through the work queue preserves one pipeline for database queries and mesh enforcement.

## What Changes

- Expose gRPC and REST APIs on `serve` for roles, role assignees (`GET /api/v1/roles/{role_id}/users`), user-role assignments, group-role assignments (`/api/v1/groups/{group_id}/roles`), direct role/user/group permission listings, role/user grants and revocations, permission catalog discovery, and operation status.
- Build on PR #149 (`sts.v1.TokenClaims` with `sub`, `tenant_id`, ephemeral contextual `groups`, and `owner`-free, `tenant_match`-free `core.fga`), standardize `core.fga` `generic-asset` on `can_delete`/`can_edit`/`can_view`, enforce `can_edit` as the baseline grantable floor with caller attenuation (dropping synthetic `can_grant` aliases), block core primitives (`user`, `group`, `role`, `service`) from `/permissions`, temporarily allow scoped `*/group` types via `/permissions` until #153, and drop global `multitenancy_enabled` and per-rule `tenant_match` (resolving #154).
- Serve `GET /api/v1/{users,roles,groups}/{id}/permissions` as direct-link `authorization_tuples` projections with `seq_id` keyset pagination (max `page_size` 100) and concentric `permission_type` filtering (including `can_edit` and optional `exact=true`).
- Persist soft links in `roles`, `user_roles`, and `group_roles` while keeping `user -> group` membership ephemeral in STS tokens.
- Inspect write payloads synchronously in `serve` (with caller contextual `groups`) before queueing into `permission_update_work` (with nullable `request_hash` for caller/RPC/tenant-scoped `Idempotency-Key` replay), returning `202 Accepted` with `Location: /api/v1/operations/{operation_id}`.
- Converge role soft-deletion via resumable OpenFGA cleanup batches and compensating deletes for late role writes.

## Non-goals

- Persisting `user -> group` memberships, exposing `POST`/`DELETE /api/v1/groups/{group_id}/permissions`, or allowing core primitives (`user`, `group`, `role`, `service`) on `/api/v1/*/permissions`.
- Modeling `type group` as a full OpenFGA resource type or solving `<service>/group` (`*/group`) bootstrap/member-write semantics before standardization (#153).
- Adding `authz/model/services/authorization-service/rules.yaml` route rules (#159) or bootstrapping route-level `can_access` grants on `service:authorization-service` (#158).
- Deriving resource tenancy for direct user grants on tenant-ambiguous resources (#160).
- Resource-creation backfill (Phase 2, #138), Phase 2 API design topics (#159), `worker` API modes, dual-JWKS verification, or raw tuple/model endpoints.

## Capabilities

### New Capabilities
- `rebac-management-api`: Domain gRPC and REST APIs on `serve` for roles, role-assignee listing, user-role and group-role links, direct permission listing with filtering, role/user grants and offboarded revocations, payload authorization, caller/RPC/tenant-scoped idempotency, bounded pagination, and operation status.

### Modified Capabilities
- `permission-update-ingestion`: Carries `tenant` in `PermissionUpdateEnvelope` and internal `cleanup_role_id` on `permission_update_work`, syncs active-role `user_roles`/`group_roles` and tenant-less natural-key `authorization_tuples`, and provides bounded resumable role cleanup and retry compensation.
## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `openapi`, `authz/model`, `migrations`, `config`, `cmd`, `server/grpc`, `server/rest`, `internal/model/permissions`, `internal/repository`, `internal/service/authz`, `internal/service/listen`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Additive protos, migrations, and `/api/v1/*` routes preserve existing behavior while aligning with PR #149 and removing global `multitenancy_enabled`.

## Success Metrics

- 100% of unit and testcontainers integration tests pass with race detection enabled across gRPC and REST transports.
- Unauthorized resource grants or cross-tenant mutations fail synchronously with `403 Forbidden` before any queue insert occurs.
- Cursor-paginated permission queries execute via indexed keyset scans without `OFFSET`.
