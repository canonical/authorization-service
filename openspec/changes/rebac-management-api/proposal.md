# Proposal

## Why

Portal applications and user interfaces need domain-level APIs to manage roles, role assignments, and resource permissions without exposing raw authorization-engine tuples. Hosting these APIs on `serve` and routing writes through the existing work queue keeps one consistent pipeline for database queries and mesh enforcement.

## What Changes

- Expose gRPC and REST management APIs on `serve` for roles, user-role assignments, role permissions, direct user permissions, permission catalog discovery, and asynchronous operation status.
- Serve `/api/v1/users/{user_id}/permissions` and `/api/v1/roles/{role_id}/permissions` from one indexed database projection with cursor pagination and filters for resource type, subject, resource identifier, and permission type.
- Support model-aware `permission_type` filtering (including `?permission_type=can_grant` authorized search and implied concentric relations such as `can_delete` satisfying `can_view`, with an optional `exact=true` mode) using the active authorization model.
- Inspect write payloads in `serve` before queueing changes so callers grant permissions only on resources they control and within their tenant.
- Enqueue all role-assignment and permission mutations into `permission_update_work` and return `202 Accepted` with an operation identifier.
- Add an optional `tenant` field to `PermissionUpdateEnvelope` and attach `tenant_match` conditions only when the target model relation declares `tenant_match`.

## Non-goals

- Resource-creation event ingestion and automatic role-template backfill (covered in Phase 2).
- Adding gRPC or REST servers or operating modes to `worker`.
- Introducing a dual-JWKS verifier for direct external identity providers that bypass STS.
- Exposing raw tuple or raw authorization-model endpoints to API consumers.

## Capabilities

### New Capabilities
- `rebac-management-api`: Domain gRPC and REST endpoints on `serve` for role management, user and role permission management, authorized resource search, payload authorization, and operation status tracking.

### Modified Capabilities
- `permission-update-ingestion`: Propagates `tenant` metadata in `PermissionUpdateEnvelope` and applies model-aware `tenant_match` conditions and normalized database projections during worker processing.

## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `openapi`, `authz/model`, `migrations`, `config`, `cmd`, `server/grpc`, `server/rest`, `internal/model/permissions`, `internal/repository`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Additive protobuf fields, additive database migrations, and new `/api/v1/*` routes preserve existing `serve`, `listen`, and `worker` behavior.

## Success Metrics

- 100% of unit and testcontainers integration tests pass with race detection enabled across gRPC and REST transports.
- Unauthorized resource grants or cross-tenant mutations fail synchronously with `403 Forbidden` before any queue insert occurs.
- Cursor-paginated permission queries execute via indexed keyset scans without `OFFSET`.
