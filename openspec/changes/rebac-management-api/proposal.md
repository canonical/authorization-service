# Proposal

## Why

Portal applications and user interfaces need domain-level APIs to manage roles, role assignments, and resource permissions without exposing raw authorization-engine tuples. Hosting these APIs on `serve` and routing writes through the existing work queue keeps one consistent pipeline for database queries and mesh enforcement.

## What Changes

- Expose gRPC and REST management APIs on `serve` for roles, user-role assignments, role permissions, direct user permissions, permission catalog discovery, and asynchronous operation status.
- Remove `owner` relations from `core.fga`, add computed `can_grant` aliases and `with tenant_match` on direct resource grants, remove the global `multitenancy_enabled` flag, and disable `tenant_match` enforcement by default (`tenant_enabled = false`) unless enabled per decision (`tenant_match: true` on route rules or tenant-scoped resource grant checks).
- Serve `/api/v1/users/{user_id}/permissions` and `/api/v1/roles/{role_id}/permissions` from `roles`, `user_roles`, and `authorization_tuples` using `seq_id` keyset pagination and model-aware `permission_type` expansion (`can_grant` and concentric relations, with optional `exact=true`).
- Inspect write payloads synchronously in `serve` before queueing work so callers mutate roles and grant permissions only when authorized for the target resource and scope (`tenant:{tenant}` or global `role:admin`).
- Enqueue all mutations into `permission_update_work` without modifying its table schema (carrying `tenant` in `PermissionUpdateEnvelope`) and return `202 Accepted` with `operation_id` and `Location: /api/v1/operations/{operation_id}`.

## Non-goals

- Resource-creation event ingestion and automatic role-template backfill (covered in Phase 2).
- Adding gRPC or REST servers or operating modes to `worker`.
- Introducing a dual-JWKS verifier for direct external identity providers that bypass STS.
- Exposing raw tuple or raw authorization-model endpoints to API consumers.

## Capabilities

### New Capabilities
- `rebac-management-api`: Domain gRPC and REST endpoints on `serve` for role management, user and role permission management, authorized resource search, payload authorization, and operation status tracking.

### Modified Capabilities
- `permission-update-ingestion`: Carries `tenant` in `PermissionUpdateEnvelope`, attaches `tenant_match` whenever declared in the model, and syncs `user_roles` and decomposed `authorization_tuples` columns.
- `external-authorization`: Disables `tenant_match` across the board by default (`tenant_enabled = false`) and enables it per route decision when `tenant_match: true` is configured on the matched rule.
- `authz-model-and-rules-validation`: Supports optional per-rule `tenant_match` boolean in `rules.yaml` and seeding.

## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `openapi`, `authz/model`, `migrations`, `config`, `cmd`, `server/grpc`, `server/rest`, `internal/model/rules`, `internal/model/permissions`, `internal/repository`, `internal/service/rules`, `internal/service/authz`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Additive protobuf fields, additive database migrations, default-off `tenant_match` route flag, and new `/api/v1/*` routes preserve existing `serve`, `listen`, and `worker` behavior while removing unused `owner` relations and broken global `multitenancy_enabled` gating.

## Success Metrics

- 100% of unit and testcontainers integration tests pass with race detection enabled across gRPC and REST transports.
- Unauthorized resource grants or cross-tenant mutations fail synchronously with `403 Forbidden` before any queue insert occurs.
- Cursor-paginated permission queries execute via indexed keyset scans without `OFFSET`.
