# Design

## Context

See `proposal.md` for motivation. This change implements the locked-in decisions from `#159`: opaque pagination cursors across ReBAC management list endpoints, an `authorization-service.fga` module extending core `type role` with `can_delete`/`can_edit`/`can_view`, `role` backfill support, and `rules.yaml` route protection for the 12 URI-scoped role and group endpoints.

Tenant addressing stays on the non-URI `/api/v1/*` contract for v1 (`#192` tracks a future `/api/v2/tenants/{tenant_id}/...` evaluation). Collection, user, catalog, role-creation, and operations routes stay out of `rules.yaml` until `#193` adds `{jwt.tenant_id}` substitution to `TupleResolver`.

## Goals / Non-Goals

**Goals:**
- Prevent clients from coupling to raw `seq_id` integers or mixing cursors across list endpoints.
- Promote `role` to a manageable OpenFGA resource type mirroring `hook-service.fga` (`group`) while keeping `role#assignee` blocked from raw permission endpoints and backfill.
- Protect all 12 URI-scoped role and group routes at Envoy `ext_authz` without `can_access service:portal` or static `role:admin` rules.

**Non-Goals:**
- Changing PostgreSQL table schemas or adding new database migrations (existing `seq_id` columns and indexes remain unchanged).
- Adding `{jwt.tenant_id}` substitution to `TupleResolver` (`#193`) or moving `tenant_id` into the URL path (`#192`).
- Exposing `PUT /api/v1/roles/{role_id}` (role creation) or `GET /api/v1/operations/{operation_id}` through public `rules.yaml` rules.

## Architecture

```mermaid
flowchart LR
    Client["Client / Portal"] --> Envoy["Envoy ext_authz"]
    Envoy -->|"12 URI-scoped routes<br/>(role:{role_id}, group:{group_id})"| Authz["ExternalAuthzService"]
    Authz -->|"BatchCheck<br/>can_view / can_edit / can_delete"| OpenFGA["OpenFGA<br/>(core + authorization-service.fga)"]
    Envoy -->|"Allowed"| Serve["RebacManagementService"]
    Serve -->|"encodeCursor / decodeCursor<br/>base64url(v1:scope:seq_id)"| PG["PostgreSQL"]
```

## Decisions

### 1. Opaque Versioned Endpoint-Scoped Cursors
- **Choice:** Encode cursors with `base64.RawURLEncoding` over `v1:<scope>:<seq_id>` (for example, `v1:roles:4821` -> `djE6cm9sZXM6NDgyMQ`) in a dedicated `internal/service/management/cursor.go` helper.
- **Scopes:** `roles`, `role_users`, `role_groups`, `role_permissions`, `user_permissions`, `group_permissions`, `user_roles`, `group_roles`.
- **Rationale:** Version prefix `v1` supports future composite cursors (`v2`) without breaking clients. The scope prefix rejects cross-endpoint cursor reuse with `400 Bad Request` / `InvalidArgument` instead of silently returning wrong rows. Rejecting raw integers prevents clients from synthesizing cursors or inferring cross-tenant sequence counts.
- **Alternatives considered:**
  - *Keep raw integer `seq_id`*: Rejected because any future sort change or composite cursor breaks clients.
  - *HMAC-signed cursors*: Deferred; cursors carry no secrets and queries already enforce tenant and authorization filters on every page.

### 2. Extend Core `type role` via `authorization-service.fga`
- **Choice:** Add `authz/model/services/authorization-service/authorization-service.fga`:
  ```fga
  module authorization-service

  extend type role
    relations
      define can_delete: [user, role#assignee]
      define can_edit: [user, role#assignee] or can_delete
      define can_view: [user, role#assignee] or can_edit or assignee
  ```
- **Rationale:** Matches `hook-service.fga` (`extend type group`) verbatim. Including `or assignee` on `can_view` allows role assignees to view their assigned role while reserving edits and deletion for holders of `can_edit` and `can_delete`.
- **Reserved-type boundary:** Remove `role` from the whole-type blocklist in `ModelInspector` and `seed` backfill validation, and block only the `role#assignee` relation (matching `group#member` from PR `#186`). Enforce canonical lowercase UUID validation on `resource_type="role"` in permission grant/revoke handlers.
- **Alternatives considered:**
  - *Gate routes on `can_access service:portal`*: Rejected because it relies on a coarse `user:*` service grant instead of resource-level OpenFGA permissions.

### 3. URI-Scoped `rules.yaml` + Role Backfill (12 Routes)
- **Choice:** Add `authz/model/services/authorization-service/rules.yaml` with:
  - **4 group routes:** `GET /api/v1/groups/{group_id}/{permissions,roles}` (`can_view`), `POST /api/v1/groups/{group_id}/roles` (`can_edit`), `DELETE /api/v1/groups/{group_id}/roles/{role_id}` (`can_edit`).
  - **8 role routes:** `GET /api/v1/roles/{role_id}`, `GET /api/v1/roles/{role_id}/{users,groups,permissions}` (`can_view`), `POST|DELETE /api/v1/roles/{role_id}/permissions` (`can_edit`), `DELETE /api/v1/roles/{role_id}` (`can_delete`), `DELETE /api/v1/users/{user_id}/roles/{role_id}` (`can_edit`).
  - **`backfill` block:** Map `object_resource_type: role` to `admin: [can_delete]`, `editor: [can_edit]`, `viewer: [can_view]`.
- **Rationale:** Every listed route carries `{role_id}` or `{group_id}` in its path, so `TupleResolver` resolves the OpenFGA check directly with zero static `role:admin` rules.
- **Excluded routes:** `PUT /api/v1/roles/{role_id}` (cannot check `role:{role_id}` before the role exists), `GET /api/v1/operations/{operation_id}`, and the 9 tenant-scoped collection/user/catalog routes remain excluded from public `rules.yaml` until `#193` lands.

## Database Schema & Migration Considerations

No new SQL migrations are required. Existing `seq_id` columns and keyset indexes from `00004_rebac_management_schema.sql` continue to back opaque cursors with identical query plans.

## Security, Performance & Observability Considerations

- **Security:** `role#assignee` remains blocked from `/api/v1/*/permissions` and `backfill`, preventing privilege escalation through raw permission writes. Non-canonical UUID `role_id` values fail validation (`400`).
- **Performance:** `base64url` cursor encode/decode adds negligible CPU overhead and preserves Index-Only Scan plans.
- **Observability:** Existing OTel spans, structured context logs, and Prometheus metrics on `ExternalAuthzService` and `GRPCServer` cover all checks without new high-cardinality labels.

## Risks / Trade-offs

- **Breaking cursor format** → Acceptable pre-portal-GA; update existing unit and integration tests in the same PR and document the opaque cursor contract in `README.md`.
- **Existing roles created before `authorization-service.fga` lack `role` tuples** → Run `authorization-service authz write-model`, `authorization-service seed`, and `authorization-service backfill --service authorization-service` during rollout so existing roles receive `admin`/`editor`/`viewer` grants before enabling Envoy routing for `/api/v1/*`.
- **Double OpenFGA check on URI-scoped routes** → Envoy `ext_authz` checks `role:{role_id}` / `group:{group_id}` and `serve` checks tenant/attenuation rules; acceptable for v1 defense-in-depth and bounded by Valkey/OpenFGA latency.
