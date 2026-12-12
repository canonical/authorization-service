# Design

## Context

`cmd/serve.go` currently starts `server/grpc.Server` (`:9091`) with `ExternalAuthzService` (`envoy.service.auth.v3.Authorization`) and `server/rest.Gateway` (`:8070`) serving `GET /healthz`. `cmd/worker.go` runs the background `permission_update_work` queue loop (`worker.Worker` + `worker.Processor`), the stale-row `worker.Reaper`, and `GET /healthz`.

This change builds directly on PR #149, which removed `condition tenant_match` and the worker `ConditionPolicy` and made `core.fga` `owner`-free with `group.member: [user]` and `role.assignee: [user, group#member]`. Three codebase gaps affect domain permission management and tenancy today:
1. `worker.Processor.getTenantID` (`internal/service/worker/processor.go`) returns the `service` slug placeholder because `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) lacks a `tenant` field.
2. `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) wires a broken `matchedRule.Tenant` check in `internal/service/authz/external.go` (failing URL-scoped `/tenants/{tenant_id}` checks when `tenant_id` is empty or set to another tenant).
3. `authorization_tuples` (`migrations/00003_add_permission_update_work.sql`) stores monolithic `"type:id"` strings without `tenant`, monotonic cursor sequence IDs, or `roles` / `user_roles` / `group_roles` soft-link tables.

See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Define `RebacManagementService` in `api/proto/v1/management.proto` and expose it on `cmd/serve.go` over both gRPC and `grpc-gateway` REST (`/api/v1/*`) with generated OpenAPI v2 and v3 specs.
- Reuse PR #149's STS OIDC verifier and `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`), inject contextual `(user:{sub}, member, group:{g})` tuples on management `BatchCheck` calls, and drop process-wide `MULTITENANCY_ENABLED` and any per-rule `tenant_match` (resolving #154).
- Route all permission, user-role, and group-role writes through `permission_update_work` (adding nullable `request_hash` for caller/RPC/tenant-scoped idempotency), returning `202 Accepted` with `operation_id` (`UUIDv7`) and `Location: /api/v1/operations/{operation_id}`.
- Cache an in-memory `ModelInspector` from `ReadAuthorizationModel` (initialized only on `serve`) to serve `GET /api/v1/permissions`, lazily expand `permission_type=can_grant` and concentric filters (including group-only stored relations and rejecting unsupported intersection/difference), and validate writes synchronously.
- Support direct-only keyset pagination (`seq_id > after`, max `page_size` 100) across `roles`, `user_roles`, `group_roles`, and `authorization_tuples` with single-table Index-Only Scan coverage under expanded `relation = ANY(...)` filters.
- Converge role soft-deletion via resumable bounded OpenFGA cleanup and compensating deletes for late role writes.

**Non-Goals:**
- Persisting `user -> group` memberships in PostgreSQL or OpenFGA.
- Exposing `POST` or `DELETE` on `/api/v1/groups/{group_id}/permissions`.
- Promoting `type group` to a first-class OpenFGA resource type with `can_view`/`can_edit` relations (tracked in #153).
- Adding `authz/model/services/authorization-service/rules.yaml` route rules (#159) or bootstrapping route-level `can_access` grants on `service:authorization-service` (#158).
- Deriving resource tenancy for direct user grants on tenant-ambiguous resources (#160).
- Adding HTTP/gRPC servers, operating modes, or dual-JWKS configuration to `cmd/worker.go`.
- Ingesting `resource.created` lifecycle events or running role-template backfills (Phase 2, #138) or Phase 2 design changes (#159).
- Server-side `UNION ALL` expansion across `user_roles`/`group_roles` in permission-listing endpoints or calling OpenFGA `ListObjects`.

## Architecture & Data Flow

```mermaid
flowchart TD
    subgraph Mesh["Istio / Envoy Mesh"]
        EXT["Envoy ext_authz Filter"]
        PROXY["Envoy Upstream Forward (+ STS Bearer JWT)"]
    end

    subgraph Serve["cmd/serve.go"]
        EXTSVC["ExternalAuthzService (contextual groups)"]
        REST["server/rest.Gateway (:8070)"]
        GRPC["server/grpc.Server (:9091)"]
        MGMT["RebacManagementService (internal/service/management)"]
        INSP["ModelInspector (cached OpenFGA model AST)"]
    end

    subgraph Worker["cmd/worker.go (headless)"]
        LOOP["Worker + Processor"]
        REAP["Reaper (stale processing recovery)"]
    end

    subgraph Stores["PostgreSQL & OpenFGA"]
        QUEUE[("permission_update_work (+ request_hash)")]
        ROLES[("roles + user_roles + group_roles")]
        TUPLES[("authorization_tuples (seq_id, tenant, generated parts)")]
        FGA["OpenFGA (BatchCheck + contextual groups, Write, ReadAuthorizationModel)"]
    end

    EXT -->|"1. Route rule check + contextual groups"| EXTSVC
    EXTSVC --> FGA
    PROXY -->|"2. /api/v1/*"| REST
    REST -->|"grpc-gateway"| GRPC
    GRPC --> MGMT
    MGMT -->|"Verify STS TokenClaims + inspect model"| INSP
    MGMT -->|"Payload inspection (can_grant + perm + contextual groups)"| FGA
    MGMT -->|"Read roles / user_roles / group_roles (seq_id > after)"| ROLES
    MGMT -->|"Direct-only single-table scan (users / roles / groups)"| TUPLES
    MGMT -->|"Enqueue envelope (202 + Location)"| QUEUE
    LOOP -->|"ClaimBatch"| QUEUE
    LOOP -->|"ApplyTuples"| FGA
    LOOP -->|"RecordProcessed"| TUPLES
    LOOP -->|"Sync user & group#member -> role#assignee"| ROLES
    REAP --> QUEUE
```

## Decisions

### Decision 1: Protobuf Contract (`management.proto`), `allow_delete_body`, and Hosting on `serve`
- **Choice**:
  - Define `RebacManagementService` in `api/proto/v1/management.proto` mapping HTTP routes under `/api/v1/*` (with optional `tenant` parameter using field presence: omitted defaults to `claims.GetTenantId()` or `""`; explicitly empty `""` selects global scope):
    - Roles: `ListRoles` (`GET /api/v1/roles`), `GetRole` (`GET /api/v1/roles/{role_id}`), `UpsertRole` (`PUT /api/v1/roles/{role_id}`), `DeleteRole` (`DELETE /api/v1/roles/{role_id}`), `ListRoleUsers` (`GET /api/v1/roles/{role_id}/users`).
    - Catalog: `ListAvailablePermissions` (`GET /api/v1/permissions`).
    - Role permissions (direct): `ListRolePermissions` (`GET /api/v1/roles/{role_id}/permissions`), `GrantRolePermissions` (`POST /api/v1/roles/{role_id}/permissions`), `RevokeRolePermissions` (`DELETE /api/v1/roles/{role_id}/permissions`, `body: "*"`).
    - User permissions (direct): `ListUserPermissions` (`GET /api/v1/users/{user_id}/permissions`), `GrantUserPermissions` (`POST /api/v1/users/{user_id}/permissions`), `RevokeUserPermissions` (`DELETE /api/v1/users/{user_id}/permissions`, `body: "*"`).
    - Group permissions (direct, read-only): `ListGroupPermissions` (`GET /api/v1/groups/{group_id}/permissions`). No `POST` or `DELETE` RPCs are exposed for direct group permissions.
    - User roles: `ListUserRoles` (`GET /api/v1/users/{user_id}/roles`), `AssignUserRole` (`POST /api/v1/users/{user_id}/roles`), `RemoveUserRole` (`DELETE /api/v1/users/{user_id}/roles/{role_id}`).
    - Group roles: `ListGroupRoles` (`GET /api/v1/groups/{group_id}/roles`), `AssignGroupRole` (`POST /api/v1/groups/{group_id}/roles`), `RemoveGroupRole` (`DELETE /api/v1/groups/{group_id}/roles/{role_id}`).
    - Operations: `GetOperation` (`GET /api/v1/operations/{operation_id}`).
  - Add `allow_delete_body=true` to `protoc-gen-openapiv2` and `protoc-gen-grpc-gateway` options in `buf.gen.yaml` and normalize generated OpenAPI (`openapi/convert.go`) so management operations declare bearer security, documented success schemas, `202 Accepted`, `Location`, and `Idempotency-Key`.
  - Add `optional string tenant = 9;` and `optional string cleanup_role_id = 10;` to `PermissionUpdateEnvelope` in `api/proto/v1/messages.proto`.
  - Register `RebacManagementService` in `server/grpc` (scoping the management metrics unary interceptor to `/authorization.service.api.v1.RebacManagementService/`) and wire `RegisterRebacManagementServiceHandler` in `server/rest/gateway.go` from `cmd/serve.go` (using grpc-gateway's built-in `Authorization` pass-through and forwarding `Idempotency-Key`).
- **Rationale**: Reuses the existing `buf` + `grpc-gateway` + `openapi/convert.go` pipeline, keeps `worker` free of network API surface, and keeps group permission writes routed through roles while allowing read-only inspection of direct `group#member` tuples (such as `tenant` grants).
- **Alternatives Considered**:
  - *Hosting on `worker` with `standalone`/`hybrid` modes*: Rejected because `serve` already owns external traffic, STS JWKS, Postgres, and OpenFGA clients.
  - *Exposing `POST`/`DELETE /api/v1/groups/{group_id}/permissions`*: Rejected because managed group access should flow through roles rather than direct resource grants on groups.
  - *Surrogate `{ent_id}` path parameter on `DELETE`*: Rejected because async writes have no surrogate row ID before worker processing and OpenFGA deletes by natural tuple key.

### Decision 2: `TokenClaims` Contextual Groups, Computed `can_grant`, Interim Group Gates, and No `tenant_match`
- **Choice**:
  - Build on PR #149's `core.fga` (`group.member: [user]`, `role.assignee: [user, group#member]`, no `owner`) and add computed `define can_grant: <top_relation>` aliases (`core.fga` `generic-asset`: `editor`; `tenant-service.fga` `tenant`: `can_delete`; `support.fga` `support/feature`: `can_administer`).
  - Remove `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) and the broken `matchedRule.Tenant` check in `internal/service/authz/external.go`. Carry no `tenant_match` / `tenant_enabled` / `user_tenant` check context: route checks and management checks evaluate the graph directly against `user:{sub}` plus contextual `group#member` tuples (resolving #154).
  - Defer `authz/model/services/authorization-service/rules.yaml` route setup to #159 (alongside #158 portal `can_access` onboarding); Phase 1 relies on STS Bearer JWT verification and handler-level OpenFGA `BatchCheck` authorization on `/api/v1/*`.
  - Verify the STS Bearer JWT in `RebacManagementService` via `ext_authz_service.jwk_set_url`, decode `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`), resolve `tenant` from optional field presence (omitted defaults to `claims.GetTenantId()` or `""`; explicitly empty `""` selects global scope), validate/deduplicate `groups` with PR #149's fail-closed rules (`401` on invalid/excessive entries), and attach `(user:{sub}, member, group:{g})` contextual tuples to every management OpenFGA `BatchCheck` call.
  - Enforce canonical lowercase UUID validation on role IDs (`ParseRoleUUID`), reject Unicode whitespace/control characters on `user_id`/`group_id`, and enforce centralized pagination limits (default 50, max 100).
  - Enforce handler-level OpenFGA `BatchCheck` (max 50 resource items per request):
    - Resource grant/revoke (`POST`/`DELETE .../permissions`): caller `user:{sub}` MUST pass both `can_grant` and `permission_type` on every target `resource_type:resource_id`.
    - Role & assignment admin gate (`PUT`/`DELETE /roles/{role_id}`, `POST`/`DELETE /roles/{role_id}/permissions`, `POST`/`DELETE /users/{user_id}/roles`, `POST`/`DELETE /groups/{group_id}/roles`, and `GET /users/{user_id}/...` when `user_id != sub`): when `tenant != ""`, caller MUST pass `can_edit` on `tenant:{tenant}`; when `tenant == ""`, caller MUST pass `assignee` on `role:admin`.
    - Tenant read gate (`GET /roles`, `GET /roles/{role_id}`, `GET /roles/{role_id}/permissions`, `GET /roles/{role_id}/users`): require `can_view` on `tenant:{tenant}` (or `assignee` on `role:admin` for global scope) before role lookup so unauthorized callers cannot probe role existence.
    - Tenant user membership gate (`POST /users/{user_id}/permissions`, `POST /users/{user_id}/roles` when `tenant != ""`): target `user:{user_id}` MUST pass `can_view` on `tenant:{tenant}`. Revocations (`DELETE /users/{user_id}/permissions`, `DELETE /users/{user_id}/roles/{role_id}`) omit target membership so offboarded users can be cleaned up.
    - Group assignment validation (`POST`/`DELETE /groups/{group_id}/roles`): validate `group_id` against PR #149's group identifier rules (`400` on invalid) and require an active `role_id` in target `tenant` (`403` otherwise); no OpenFGA target-group tenant-membership check in Phase 1 because groups are global UUIDv7 containers.
    - Phase 1 interim group read gate (`GET /groups/{group_id}/roles`, `GET /groups/{group_id}/permissions`): caller MUST pass `member` on `group:{group_id}` (evaluated against contextual `TokenClaims.groups`) OR pass the tenant/global admin gate (`can_edit` on `tenant:{tenant}` / `assignee` on `role:admin`). Tracked in #153 to replace this with explicit OpenFGA `group` resource access checks (`can_view`) once `type group` becomes a first-class resource type.
- **Rationale**: Reuses PR #149's ephemeral group contract without duplicating group storage, lets group-backed admins manage roles/permissions seamlessly, stays forward-compatible with #153's first-class `type group` model, and removes the `condition tenant_match` complexity that PR #149 already removed (resolving #154).
- **Alternatives Considered**:
  - *Process-wide `MULTITENANCY_ENABLED` flag*: Rejected because the `matchedRule.Tenant` gate breaks URL-scoped `/tenants/{tenant_id}` routes when `tenant_id` is empty or set to another tenant.
  - *Re-introducing `condition tenant_match` per decision*: Rejected; PR #149 removed it because tenant-scoped role UUIDs already scope assignments, and the condition blocked cross-tenant resource access (#154).
  - *Blocking group-role API on full `type group` modeling*: Deferred to #153; the interim `member`-or-admin read gate is a forward-compatible subset of future `group#can_view`.

### Decision 3: Cached `ModelInspector` for Catalog, `can_grant` Filter Expansion, and Validation
- **Choice**: Introduce `internal/model/permissions/model_inspector.go` initialized only by `cmd/serve.go` (`InitializeServices` `Management: true`, disabled in `cmd/authz/check.go`), cloning the OpenFGA SDK HTTP client before setting `OPENFGA_TIMEOUT` so `http.DefaultClient` is never mutated:
  1. **Assignable catalog (`GET /api/v1/permissions`)**: Separates stored relations (including `group#member`-only relations) from directly user- or role-assignable relations, excluding computed-only aliases (`can_grant`).
  2. **Lazy concentric & computed filter expansion (`permission_type`, `exact`)**: Resolves same-object concentric union and `computedUserset` chains lazily per requested relation (including when `resource_type` is omitted), rejects intersection/difference/unsupported `tupleToUserset` only for managed operations instead of blocking startup on unrelated relations, and matches literal `t.relation = $permission_type` when `exact=true`.
  3. **Synchronous payload validation**: Rejects unknown `resource_type`s or non-assignable `permission_type`s with `InvalidArgument` (`400`) before queueing.
- **Rationale**: Eliminates hardcoded per-service relation maps and powers filtered permission queries from SQL indexes without OpenFGA `ListObjects`.
- **Alternatives Considered**:
  - *OpenFGA `ListObjects` for UI permission queries*: Rejected as the primary path because `ListObjects` lacks cursor pagination and caps unsorted results at 1000 items.

### Decision 4: Asynchronous Queue Persistence, Idempotent Replay, and Resumable Role Cleanup
- **Choice**:
  - Add nullable `request_hash TEXT` to `permission_update_work` (`tenant` and internal `cleanup_role_id` ride inside `PermissionUpdateEnvelope` in `payload`). Management writes use reserved service slug `"authorization-service"` (rejected unconditionally by `listen.NewServiceRegistry`), scope caller `Idempotency-Key` headers as `<tenant>:<caller_sub>:<rpc>:<client-key>` (defaulting to a generated `UUIDv7`), and store `SHA-256(canonical request)` in `request_hash`. On duplicate key conflict, matching `request_hash` returns the existing `operation_id` while mismatch returns `AlreadyExists` (`409`). Listener rows keep `request_hash` null.
  - Return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` (via `grpc.SetHeader` + `grpc-gateway` response modifier) containing `operation_id` and `status = "received"`. On `GET /api/v1/operations/{operation_id}`, verify `row.Service == "authorization-service"` and `decodedEnvelope.GetTenant() == callerTenant` (returning `404` otherwise), derive `updated_at` from all transition timestamps, and expose error fields only when `status == "failed"`.
  - Enforce OpenFGA's 100-tuple transaction limit before enqueue and reject oversized rows in `openFGAApplier.ApplyTuples`.
  - On `DELETE /api/v1/roles/{role_id}`: in one Postgres transaction, set `roles.deleted_at = now()` and enqueue a cleanup work row carrying `cleanup_role_id`. The worker repeatedly reads remaining role tuples from OpenFGA (querying `Object: role:<id>` plus `User: role:<id>#assignee` with `Object: <type>:` per relation-bearing model type) and deletes bounded batches from OpenFGA and the mirror until empty. Late writes for deleted roles are converted to idempotent compensating deletes before apply; if a role is deleted concurrently after apply, bookkeeping locks the role row, skips role-link creation, and enqueues follow-up cleanup.
- **Rationale**: Soft-deleting `roles.deleted_at` immediately hides the role from list endpoints (`WHERE r.deleted_at IS NULL`), while OpenFGA-backed resumable cleanup and compensating deletes converge even across partial failures and concurrent writes.
- **Alternatives Considered**:
  - *Synchronous PG transaction bracketing OpenFGA `Write`*: Rejected for Phase 1 to avoid holding DB connections across network RPCs and split-brain commit edge cases.

### Decision 5: Normalized Soft-Link Tables, Direct-Only Permission Queries, and `seq_id` Keyset Pagination
- **Choice**:
  - Create `roles` (`seq_id`, `id UUID PK`, `tenant`, `name`, `description`, `deleted_at`), `user_roles` (`seq_id`, `user_id`, `role_id UUID FK`, `PRIMARY KEY (user_id, role_id)`), and `group_roles` (`seq_id`, `group_id`, `role_id UUID FK`, `PRIMARY KEY (group_id, role_id)` — omitting redundant `tenant` on both link tables since `role_id` binds to `roles.tenant`, and never persisting `user -> group` links).
  - Keep `00003`'s global tuple unique constraints on `authorization_tuples` (matching OpenFGA's single tuple space), drop the redundant `idx_authorization_tuples_subject_userset` index, and add `seq_id BIGINT GENERATED ALWAYS AS IDENTITY` (without redundant inline `UNIQUE`), `tenant TEXT NOT NULL DEFAULT ''`, stored generated columns `subject_type`, `subject_id`, `object_type`, and `object_id`, a colon-delimiter `CHECK` constraint, and `INCLUDE`-backed keyset indexes so `relation = ANY(...)` stays strictly ordered by `seq_id` as an Index-Only Scan.
  - Serve all three permission-listing endpoints as **direct-only** single-table scans on `authorization_tuples` ordered by `seq_id ASC` with `seq_id > $after LIMIT $page_size`:
    - `GET /api/v1/users/{user_id}/permissions`: `tenant = $tenant AND subject_type = 'user' AND subject_id = $user_id AND user_set_subject_relation IS NULL AND object_type != 'role'`
    - `GET /api/v1/roles/{role_id}/permissions`: `tenant = $tenant AND subject_type = 'role' AND subject_id = $role_id AND user_set_subject_relation = 'assignee'`
    - `GET /api/v1/groups/{group_id}/permissions`: `tenant = $tenant AND subject_type = 'group' AND subject_id = $group_id AND user_set_subject_relation = 'member' AND object_type != 'role'`
    UIs compose effective views from these direct endpoints plus `GET /api/v1/users/{user_id}/roles` and `GET /api/v1/groups/{group_id}/roles`.
  - In `RecordProcessed`, delete `authorization_tuples` by the tenant-less OpenFGA natural key `(subject, user_set_subject_relation, relation, object)` (matching OpenFGA's single tuple space) and synchronize `(user:<uid>, assignee, role:<uuid>)` into `user_roles` and `(group:<gid>#member, assignee, role:<uuid>)` into `group_roles` only when `<uuid>` is a canonical UUID matching an active (`deleted_at IS NULL`) row in `roles`.
- **Rationale**: Eliminates ephemeral-group asymmetry between self and admin queries, avoids `UNION ALL` duplicate rows and cursor instability, prevents raw `role#assignee` rows from leaking into direct resource permissions, keeps `relation = ANY(...)` scans sort-free, and mirrors `user_roles` and `group_roles` uniformly without cross-table tenant drift.
- **Alternatives Considered**:
  - *Server-side 3-way `UNION ALL` expanding `user_roles` and caller `claims.Groups` in `GET /users/{user_id}/permissions`*: Rejected because admin queries for other users cannot see ephemeral JWT groups, producing inconsistent behavior and duplicate cursor rows.
  - *`OFFSET`/`LIMIT` pagination*: Rejected because linear offset scans degrade as tuple counts grow.

## Database Schema Modifications

New migration `migrations/00004_rebac_management_schema.sql`:

```sql
-- +goose Up
-- +goose StatementBegin

CREATE TABLE roles (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY,
    id          UUID        PRIMARY KEY,
    tenant      TEXT        NOT NULL DEFAULT '',
    name        TEXT        NOT NULL,
    description TEXT        NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_at  TIMESTAMPTZ
);

CREATE UNIQUE INDEX uq_roles_tenant_name_active
    ON roles (tenant, name)
    WHERE deleted_at IS NULL;

CREATE INDEX idx_roles_tenant_seq
    ON roles (tenant, seq_id)
    WHERE deleted_at IS NULL;

CREATE TABLE user_roles (
    seq_id     BIGINT      GENERATED ALWAYS AS IDENTITY,
    user_id    TEXT        NOT NULL,
    role_id    UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, role_id)
);

CREATE INDEX idx_user_roles_user_seq
    ON user_roles (user_id, seq_id);

CREATE INDEX idx_user_roles_role_seq
    ON user_roles (role_id, seq_id);

CREATE TABLE group_roles (
    seq_id     BIGINT      GENERATED ALWAYS AS IDENTITY,
    group_id   TEXT        NOT NULL,
    role_id    UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (group_id, role_id)
);

CREATE INDEX idx_group_roles_group_seq
    ON group_roles (group_id, seq_id);

CREATE INDEX idx_group_roles_role_seq
    ON group_roles (role_id, seq_id);

ALTER TABLE authorization_tuples
    ADD COLUMN seq_id       BIGINT GENERATED ALWAYS AS IDENTITY,
    ADD COLUMN tenant       TEXT   NOT NULL DEFAULT '',
    ADD COLUMN subject_type TEXT   GENERATED ALWAYS AS (split_part(subject, ':', 1)) STORED,
    ADD COLUMN subject_id   TEXT   GENERATED ALWAYS AS (substr(subject, strpos(subject, ':') + 1)) STORED,
    ADD COLUMN object_type  TEXT   GENERATED ALWAYS AS (split_part(object, ':', 1)) STORED,
    ADD COLUMN object_id    TEXT   GENERATED ALWAYS AS (substr(object, strpos(object, ':') + 1)) STORED,
    ADD CONSTRAINT chk_authorization_tuples_colon_delimited
        CHECK (strpos(subject, ':') > 1 AND strpos(object, ':') > 1);

ALTER TABLE permission_update_work
    ADD COLUMN request_hash TEXT;

DROP INDEX IF EXISTS idx_authorization_tuples_subject_userset;

CREATE INDEX idx_authz_tuples_subject_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, seq_id)
    INCLUDE (object_type, object_id, relation);

CREATE INDEX idx_authz_tuples_subject_type_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, object_type, seq_id)
    INCLUDE (relation, object_id);

CREATE INDEX idx_authz_tuples_object_seq
    ON authorization_tuples (tenant, object_type, object_id, relation, seq_id);

CREATE INDEX idx_authz_tuples_subject_natural
    ON authorization_tuples (subject_type, subject_id, user_set_subject_relation, seq_id)
    INCLUDE (tenant, relation, object_type, object_id, object, created_at);

CREATE INDEX idx_authz_tuples_object_natural
    ON authorization_tuples (object_type, object_id, seq_id)
    INCLUDE (tenant, subject_type, subject_id, user_set_subject_relation, relation, created_at);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authz_tuples_object_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_type_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_seq;
DROP INDEX IF EXISTS idx_authz_tuples_object_natural;
DROP INDEX IF EXISTS idx_authz_tuples_subject_natural;

ALTER TABLE permission_update_work
    DROP COLUMN IF EXISTS request_hash;

CREATE INDEX idx_authorization_tuples_subject_userset
    ON authorization_tuples (subject, user_set_subject_relation);

ALTER TABLE authorization_tuples
    DROP CONSTRAINT IF EXISTS chk_authorization_tuples_colon_delimited,
    DROP COLUMN IF EXISTS object_id,
    DROP COLUMN IF EXISTS object_type,
    DROP COLUMN IF EXISTS subject_id,
    DROP COLUMN IF EXISTS subject_type,
    DROP COLUMN IF EXISTS tenant,
    DROP COLUMN IF EXISTS seq_id;

DROP TABLE IF EXISTS group_roles;
DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;
-- +goose StatementEnd
```

## Cross-Cutting Considerations

- **Security**: Never log raw Bearer JWTs or raw `groups` values. Inject validated contextual `TokenClaims.groups` tuples on management `BatchCheck` calls, fail closed (`401`) on malformed/excessive group claims, enforce explicit scope checks (`tenant:{tenant}` when `tenant != ""`, `role:admin` when `tenant == ""`), enforce interim group read checks (`member` on `group:{group_id}` or admin until #153), and cap batch sizes at 50 items so each payload inspection fits within one OpenFGA `BatchCheck` call with explicit `context.WithTimeout`.
- **Performance & Scalability**: `ModelInspector` caches immutable OpenFGA model metadata in memory; direct-only single-table queries backed by `INCLUDE` `seq_id` keyset indexes deliver $O(\log N + \text{page\_size})$ Index-Only Scans without sort spills or `UNION ALL` merges even when concentric relations expand to `relation = ANY(...)`.
- **Observability**: Reuse `server/grpc` and `server/rest` request-ID, structured `slog` (`*Context`), and Prometheus middleware, adding management operation counters and latency histograms in `internal/metrics`.

## Risks / Trade-offs

- **[Risk] Eventual consistency between `202 Accepted` and read projections** -> **Mitigation**: Return `operation_id` on every queued mutation and expose `GET /api/v1/operations/{operation_id}` so UIs can confirm completion before refreshing state.
- **[Risk] Brief OpenFGA window after `DELETE /api/v1/roles/{role_id}` before worker runs** -> **Mitigation**: Soft-delete `roles.deleted_at` immediately for API reads and place both `user:{uid} assignee role:{id}` and `group:{gid}#member assignee role:{id}` deletes first in the queued cleanup envelope so role membership edges disappear immediately on apply.
- **[Trade-off] Client-side composition for effective permissions** -> **Mitigation**: Direct-only endpoints stay exact and fast across ephemeral groups; UIs compose user, group, and role tabs from `users/{id}/roles`, `groups/{id}/roles`, and `*/permissions` (with server-side `permission_type`/`can_grant` filtering on each).
- **[Risk] Interim group read gate before `type group` resource modeling (#153)** -> **Mitigation**: Restrict Phase 1 group reads to contextual `member` or tenant/global admin (a forward-compatible subset of future `group#can_view`) and track full `type group` modeling in #153.
- **[Risk] Future `.fga` types using cross-object `from parent` (`tupleToUserset`) for `can_grant`** -> **Mitigation**: `ModelInspector` detects non-concentric `can_grant` definitions at startup and logs/rejects unsupported expressions until `ListObjects` fallback is needed.

## Migration Plan

1. Ensure PR #149 (`TokenClaims` contextual groups and `owner`-free, `tenant_match`-free `core.fga`) is merged and `hook-service` emits UUIDv7 group IDs.
2. Run `authorization-service migrate` to apply `00004_rebac_management_schema.sql` before rolling out updated binaries.
3. Compile and write the updated `.fga` model (`authz write-model`).
4. Deploy updated `worker` and `serve` instances with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.
5. Roll back by redeploying the previous binary version and running `goose down` only if `roles`/`user_roles`/`group_roles` data can be discarded.
