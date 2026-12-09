# Proposal

## Why

Portal applications need domain APIs to manage roles, user-role links, group-role links, and resource permissions without exposing raw tuples. Hosting these APIs on `serve` and routing writes through the work queue preserves one pipeline for database queries and mesh enforcement.

## What Changes

- Expose gRPC and REST APIs on `serve` for roles, user-role assignments, group-role assignments (`/api/v1/groups/{group_id}/roles`), direct role/user/group permission listings, role/user grants and revocations, permission catalog discovery, and operation status.
- Build on PR #149 (`sts.v1.TokenClaims` with `sub`, `tenant_id`, ephemeral contextual `groups`, and `owner`-free `core.fga`), add computed `can_grant` aliases and `with tenant_match` on direct `generic-asset` grants, drop global `multitenancy_enabled`, and disable `tenant_match` unless opted in per decision (#154).
- Serve `GET /api/v1/{users,roles,groups}/{id}/permissions` as direct-link `authorization_tuples` projections with `seq_id` keyset pagination and `permission_type` filtering (`can_grant`, concentric expansion, optional `exact=true`).
- Persist soft links in `roles`, `user_roles`, and `group_roles` while keeping `user -> group` membership ephemeral in STS tokens.
- Inspect write payloads synchronously in `serve` (with caller contextual `groups`) before queueing into unchanged `permission_update_work`, returning `202 Accepted` with `Location: /api/v1/operations/{operation_id}`.

## Non-goals

- Persisting `user -> group` memberships or exposing `POST`/`DELETE /api/v1/groups/{group_id}/permissions`.
- Modeling `type group` as a full OpenFGA resource type (#153) or removing `condition tenant_match` (#154).
- Resource-creation backfill (Phase 2, #138), `worker` API modes, dual-JWKS verification, or raw tuple/model endpoints.

## Capabilities

### New Capabilities
- `rebac-management-api`: Domain gRPC and REST APIs on `serve` for roles, user-role and group-role links, direct permission listing with filtering, role/user grants, payload authorization, and operation status.

### Modified Capabilities
- `permission-update-ingestion`: Carries `tenant` in `PermissionUpdateEnvelope`, attaches `tenant_match` per active model, and syncs `user_roles`, `group_roles`, and decomposed `authorization_tuples`.
- `external-authorization`: Disables `tenant_match` by default (`tenant_enabled = false`) and enables it per route when `tenant_match: true`, using `TokenClaims.tenant_id`.
- `authz-model-and-rules-validation`: Supports optional per-rule `tenant_match` boolean in `rules.yaml` and seeding.

## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `openapi`, `authz/model`, `migrations`, `config`, `cmd`, `server/grpc`, `server/rest`, `internal/model/rules`, `internal/model/permissions`, `internal/repository`, `internal/service/rules`, `internal/service/authz`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Additive protos, migrations, default-off `tenant_match` flag, and `/api/v1/*` routes preserve existing behavior while aligning with PR #149.

## Success Metrics

- 100% of unit and testcontainers integration tests pass with race detection enabled across gRPC and REST transports.
- Unauthorized resource grants or cross-tenant mutations fail synchronously with `403 Forbidden` before any queue insert occurs.
- Cursor-paginated permission queries execute via indexed keyset scans without `OFFSET`.
