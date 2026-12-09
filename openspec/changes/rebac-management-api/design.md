# Design

## Context

`cmd/serve.go` currently starts `server/grpc.Server` (`:9091`) with `ExternalAuthzService` (`envoy.service.auth.v3.Authorization`) and `server/rest.Gateway` (`:8070`) serving `GET /healthz`. `cmd/worker.go` runs the background `permission_update_work` queue loop (`worker.Worker` + `worker.Processor`), the stale-row `worker.Reaper`, and `GET /healthz`.

Three codebase gaps affect domain permission management and tenancy today:
1. `worker.Processor.getTenantID` (`internal/service/worker/processor.go`) returns the `service` slug placeholder because `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) lacks a `tenant` field, and PR #149's `ConditionPolicy` compiles from the embedded model rather than the active `OPENFGA_AUTHORIZATION_MODEL_ID` model inspected at runtime.
2. `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) wires `tenant_enabled` globally across all `ExternalAuthzService` route checks (`internal/service/authz/external.go`, breaking URL-scoped `/tenants/{tenant_id}` checks when `tenant_id` is empty or set to another tenant), while `core.fga` (updated by PR #149 to drop `owner`, make `group.member: [user]`, and allow `role.assignee: [user with tenant_match, group#member with tenant_match]`) still omits `with tenant_match` on direct `[user]` `generic-asset` relations and lacks computed `can_grant` aliases.
3. `authorization_tuples` (`migrations/00003_add_permission_update_work.sql`) stores monolithic `"type:id"` strings without `tenant`, monotonic cursor sequence IDs, or `roles` / `user_roles` / `group_roles` soft-link tables.

See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Define `RebacManagementService` in `api/proto/v1/management.proto` and expose it on `cmd/serve.go` over both gRPC and `grpc-gateway` REST (`/api/v1/*`) with generated OpenAPI v2 and v3 specs.
- Reuse PR #149's STS OIDC verifier and `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`), inject contextual `(user:{sub}, member, group:{g})` tuples on management `BatchCheck` calls, drop process-wide `MULTITENANCY_ENABLED`, and disable `tenant_match` by default (`tenant_enabled = false`) so it activates strictly per decision (`tenant_match: true` on route rules or tenant-scoped resource grant checks; removal evaluated in #154).
- Route all permission, user-role, and group-role writes through `permission_update_work` without altering its table schema, returning `202 Accepted` with `operation_id` (`UUIDv7`) and `Location: /api/v1/operations/{operation_id}`.
- Cache an in-memory `ModelInspector` from `ReadAuthorizationModel` to serve `GET /api/v1/permissions`, expand `permission_type=can_grant` and concentric filters, validate writes synchronously, and attach `tenant_match` on conditioned relations in `worker.Processor`.
- Support direct-only keyset pagination (`seq_id > after`) across `roles`, `user_roles`, `group_roles`, and `authorization_tuples` with single-table Index-Only Scan coverage under expanded `relation = ANY(...)` filters.

**Non-Goals:**
- Persisting `user -> group` memberships in PostgreSQL or OpenFGA.
- Exposing `POST` or `DELETE` on `/api/v1/groups/{group_id}/permissions`.
- Promoting `type group` to a first-class OpenFGA resource type with `can_view`/`can_edit` relations (tracked in #153).
- Removing `condition tenant_match` or redesigning cross-tenant resource access (tracked in #154).
- Adding HTTP/gRPC servers, operating modes, or dual-JWKS configuration to `cmd/worker.go`.
- Ingesting `resource.created` lifecycle events or running role-template backfills (Phase 2, #138).
- Server-side `UNION ALL` expansion across `user_roles`/`group_roles` in permission-listing endpoints or calling OpenFGA `ListObjects`.

## Architecture & Data Flow

```mermaid
flowchart TD
    subgraph Mesh["Istio / Envoy Mesh"]
        EXT["Envoy ext_authz Filter"]
        PROXY["Envoy Upstream Forward (+ STS Bearer JWT)"]
    end

    subgraph Serve["cmd/serve.go"]
        EXTSVC["ExternalAuthzService (per-rule tenant_match)"]
        REST["server/rest.Gateway (:8070)"]
        GRPC["server/grpc.Server (:9091)"]
        MGMT["RebacManagementService (internal/service/management)"]
        INSP["ModelInspector (cached OpenFGA model AST)"]
    end

    subgraph Worker["cmd/worker.go (headless)"]
        LOOP["Worker + Processor (model-aware tenant_match)"]
        REAP["Reaper (stale processing recovery)"]
    end

    subgraph Stores["PostgreSQL & OpenFGA"]
        QUEUE[("permission_update_work (unchanged DDL)")]
        ROLES[("roles + user_roles + group_roles")]
        TUPLES[("authorization_tuples (seq_id, tenant, generated parts)")]
        FGA["OpenFGA (BatchCheck + contextual groups, Write, ReadAuthorizationModel)"]
    end

    EXT -->|"1. Route rule check (default tenant_enabled=false + contextual groups)"| EXTSVC
    EXTSVC --> FGA
    PROXY -->|"2. /api/v1/*"| REST
    REST -->|"grpc-gateway"| GRPC
    GRPC --> MGMT
    MGMT -->|"Verify STS TokenClaims + inspect model"| INSP
    MGMT -->|"Payload inspection (can_grant + perm + tenant + contextual groups)"| FGA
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
  - Define `RebacManagementService` in `api/proto/v1/management.proto` mapping HTTP routes under `/api/v1/*` (with optional `tenant` parameter on tenant-scoped RPCs defaulting to `claims.GetTenantId()`):
    - Roles: `ListRoles` (`GET /api/v1/roles`), `GetRole` (`GET /api/v1/roles/{role_id}`), `UpsertRole` (`PUT /api/v1/roles/{role_id}`), `DeleteRole` (`DELETE /api/v1/roles/{role_id}`).
    - Catalog: `ListAvailablePermissions` (`GET /api/v1/permissions`).
    - Role permissions (direct): `ListRolePermissions` (`GET /api/v1/roles/{role_id}/permissions`), `GrantRolePermissions` (`POST /api/v1/roles/{role_id}/permissions`), `RevokeRolePermissions` (`DELETE /api/v1/roles/{role_id}/permissions`, `body: "*"`).
    - User permissions (direct): `ListUserPermissions` (`GET /api/v1/users/{user_id}/permissions`), `GrantUserPermissions` (`POST /api/v1/users/{user_id}/permissions`), `RevokeUserPermissions` (`DELETE /api/v1/users/{user_id}/permissions`, `body: "*"`).
    - Group permissions (direct, read-only): `ListGroupPermissions` (`GET /api/v1/groups/{group_id}/permissions`). No `POST` or `DELETE` RPCs are exposed for direct group permissions.
    - User roles: `ListUserRoles` (`GET /api/v1/users/{user_id}/roles`), `AssignUserRole` (`POST /api/v1/users/{user_id}/roles`), `RemoveUserRole` (`DELETE /api/v1/users/{user_id}/roles/{role_id}`).
    - Group roles: `ListGroupRoles` (`GET /api/v1/groups/{group_id}/roles`), `AssignGroupRole` (`POST /api/v1/groups/{group_id}/roles`), `RemoveGroupRole` (`DELETE /api/v1/groups/{group_id}/roles/{role_id}`).
    - Operations: `GetOperation` (`GET /api/v1/operations/{operation_id}`).
  - Add `allow_delete_body=true` to `protoc-gen-openapiv2` options in `buf.gen.yaml` so batch natural-key `DELETE` endpoints generate valid Swagger v2 and OpenAPI v3 definitions.
  - Add `optional string tenant = 9;` to `PermissionUpdateEnvelope` in `api/proto/v1/messages.proto`.
  - Register `RebacManagementService` in `server/grpc` and wire `RegisterRebacManagementServiceHandler` in `server/rest/gateway.go` from `cmd/serve.go`.
- **Rationale**: Reuses the existing `buf` + `grpc-gateway` + `openapi/convert.go` pipeline, keeps `worker` free of network API surface, and keeps group permission writes routed through roles while allowing read-only inspection of direct `group#member` tuples (such as `tenant` grants).
- **Alternatives Considered**:
  - *Hosting on `worker` with `standalone`/`hybrid` modes*: Rejected because `serve` already owns external traffic, STS JWKS, Postgres, and OpenFGA clients.
  - *Exposing `POST`/`DELETE /api/v1/groups/{group_id}/permissions`*: Rejected because managed group access should flow through roles rather than direct resource grants on groups.
  - *Surrogate `{ent_id}` path parameter on `DELETE`*: Rejected because async writes have no surrogate row ID before worker processing and OpenFGA deletes by natural tuple key.

### Decision 2: `TokenClaims` Contextual Groups, Computed `can_grant`, Interim Group Gates, and Per-Decision `tenant_match`
- **Choice**:
  - Build on PR #149's `core.fga` (`group.member: [user]`, `role.assignee: [user with tenant_match, group#member with tenant_match]`, no `owner`), add `[user with tenant_match, role#assignee]` on `generic-asset` (`viewer`, `editor`) so direct resource grants obey session dormancy when requested, and add computed `define can_grant: <top_relation>` aliases (`core.fga` `generic-asset`: `editor`; `tenant-service.fga` `tenant`: `can_delete`; `support.fga` `support/feature`: `can_administer`).
  - Remove `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) and the broken `matchedRule.Tenant` check in `internal/service/authz/external.go`. Add optional `tenant_match: bool` (default `false`) to `rules.SeedRule` (`rules.yaml`) and `authorization_rule` so `ExternalAuthzService` passes `Context: {"tenant_enabled": matchedRule.TenantMatch, "user_tenant": claims.GetTenantId()}` — keeping `tenant_match` disabled across the board unless a route rule explicitly opts in (evaluating removal of `condition tenant_match` and cross-tenant resource access is tracked in #154).
  - Add `authz/model/services/authorization-service/rules.yaml` (`tenant_match: false` default) enforcing `can_access` on `service:authorization-service` and forwarding the STS JWT (`sub`, `tenant_id`, `groups`).
  - Verify the STS Bearer JWT in `RebacManagementService` via `ext_authz_service.jwk_set_url`, decode `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`), resolve `tenant` from the request's optional `tenant` field defaulting to `claims.GetTenantId()` (`""` when unset), validate/deduplicate `groups` with PR #149's fail-closed rules (`401` on invalid/excessive entries), and attach `(user:{sub}, member, group:{g})` contextual tuples to every management OpenFGA `BatchCheck` call.
  - Enforce handler-level OpenFGA `BatchCheck` (max 50 resource items per request) with per-decision `tenant_enabled`:
    - Resource grant/revoke (`POST`/`DELETE .../permissions`): caller `user:{sub}` MUST pass both `can_grant` and `permission_type` on every target `resource_type:resource_id` with `Context: {"tenant_enabled": tenant != "", "user_tenant": tenant}`.
    - Role & assignment admin gate (`PUT`/`DELETE /roles/{role_id}`, `POST`/`DELETE /roles/{role_id}/permissions`, `POST`/`DELETE /users/{user_id}/roles`, `POST`/`DELETE /groups/{group_id}/roles`, and `GET /users/{user_id}/...` when `user_id != sub`): evaluated with `tenant_enabled: false` — when `tenant != ""`, caller MUST pass `can_edit` on `tenant:{tenant}`; when `tenant == ""`, caller MUST pass `assignee` on `role:admin`.
    - Tenant user membership gate (`POST /users/{user_id}/permissions`, `POST /users/{user_id}/roles` when `tenant != ""`): target `user:{user_id}` MUST pass `can_view` on `tenant:{tenant}` (`tenant_enabled: false`).
    - Group assignment validation (`POST`/`DELETE /groups/{group_id}/roles`): validate `group_id` against PR #149's group identifier rules (`400` on invalid) and require an active `role_id` in target `tenant` (`403` otherwise); no OpenFGA target-group tenant-membership check in Phase 1 because groups are global UUIDv7 containers.
    - Phase 1 interim group read gate (`GET /groups/{group_id}/roles`, `GET /groups/{group_id}/permissions`): caller MUST pass `member` on `group:{group_id}` (evaluated against contextual `TokenClaims.groups` with `tenant_enabled: false`) OR pass the tenant/global admin gate (`can_edit` on `tenant:{tenant}` / `assignee` on `role:admin`). Tracked in #153 to replace this with explicit OpenFGA `group` resource access checks (`can_view`) once `type group` becomes a first-class resource type.
- **Rationale**: Reuses PR #149's ephemeral group contract without duplicating group storage, lets group-backed admins manage roles/permissions seamlessly, stays forward-compatible with #153's first-class `type group` model, and defers the broader `tenant_match` removal evaluation to #154.
- **Alternatives Considered**:
  - *Process-wide `MULTITENANCY_ENABLED` flag*: Rejected because forcing `tenant_enabled = true` globally breaks URL-scoped `/tenants/{tenant_id}` routes when `tenant_id` is empty or set to another tenant, and rejecting empty `tenant_id` blocks global/platform administration.
  - *Dropping `condition tenant_match` immediately in Phase 1*: Deferred to #154 so cross-tenant resource use cases and tuple migration impact can be evaluated separately.
  - *Blocking group-role API on full `type group` modeling*: Deferred to #153; the interim `member`-or-admin read gate is a forward-compatible subset of future `group#can_view`.

### Decision 3: Cached `ModelInspector` for Catalog, `can_grant` Filter Expansion, Validation, and `tenant_match`
- **Choice**: Introduce `internal/model/permissions/model_inspector.go` that loads `ReadAuthorizationModel(AuthorizationModelID)` once and caches the parsed type/relation graph for the process lifetime:
  1. **Assignable catalog (`GET /api/v1/permissions`)**: Returns relations that declare direct `[user]` or `[role#assignee]` type restrictions, excluding computed-only relations (`can_grant`).
  2. **Concentric & computed filter expansion (`permission_type`, `exact`)**: By default (`exact=false`), resolves same-object concentric union and `computedUserset` chains (`can_grant -> ['can_delete']`, `can_view -> ['can_view', 'can_edit', 'can_delete']`) into concrete stored relation arrays for SQL `t.relation = ANY(...)` queries; when `exact=true`, matches only literal stored `t.relation = $permission_type`.
  3. **Synchronous payload validation**: Rejects unknown `resource_type`s or non-assignable `permission_type`s with `InvalidArgument` (`400`) before queueing.
  4. **Model-aware `tenant_match` in `worker.Processor`**: Replaces embedded-only policy compilation with the live `ReadAuthorizationModel(AuthorizationModelID)` inspection, attaching `Condition{Name: "tenant_match", Context: {"tenant": env.GetTenant()}}` (`""` when global) when the target `(object_type, relation, subject_type, subject_relation)` declares `tenant_match` in the active model, and omitting `Condition` otherwise.
- **Rationale**: Eliminates hardcoded per-service relation maps, avoids embedded-vs-configured model drift in `worker`, powers filtered permission queries from SQL indexes, and writes conditioned tuples uniformly without a worker `multitenancy_enabled` flag.
- **Alternatives Considered**:
  - *OpenFGA `ListObjects` for UI permission queries*: Rejected as the primary path because `ListObjects` lacks cursor pagination and caps unsorted results at 1000 items.

### Decision 4: Asynchronous Queue Persistence & Soft-Delete Role Cleanup
- **Choice**:
  - Keep `permission_update_work` DDL completely untouched (`tenant` rides inside `PermissionUpdateEnvelope.tenant` in `payload`). Add `InsertReturningID(ctx, WorkRow) (string, error)` and `GetByID(ctx, id) (*OperationRecord, error)` to `PermissionWorkRepository`, using reserved service slug `"authorization-service"` and namespacing caller `Idempotency-Key` headers as `<tenant>:<key>` (defaulting `<key>` to a generated `UUIDv7` when omitted) so tenants cannot collide on `(service, idempotency_key)`.
  - Return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` (via `grpc.SetHeader` + `grpc-gateway` response modifier) containing `operation_id` and `status = "received"`. On `GET /api/v1/operations/{operation_id}`, verify `row.Service == "authorization-service"` and `decodedEnvelope.GetTenant() == callerTenant` (returning `404` otherwise).
  - On `DELETE /api/v1/roles/{role_id}`: in a single Postgres transaction, set `roles.deleted_at = now()`, read the role's current `user_roles`, `group_roles`, and `authorization_tuples` rows to build delete `PermissionOperation`s (placing user and group `assignee` deletes before resource permission deletes), and enqueue one cleanup work row in `permission_update_work`.
- **Rationale**: Soft-deleting `roles.deleted_at` immediately hides the role from `GET /api/v1/roles`, `GET /api/v1/users/{user_id}/roles`, and `GET /api/v1/groups/{group_id}/roles` (`WHERE r.deleted_at IS NULL`), while the worker cleans up OpenFGA tuples asynchronously without distributed transactions.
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
  - In `RecordProcessed`, scope `authorization_tuples` deletes by `tenant = $tenant` and synchronize both `(user:<uid>, assignee, role:<uuid>)` into `user_roles (user_id, role_id)` and `(group:<gid>#member, assignee, role:<uuid>)` into `group_roles (group_id, role_id)` whenever `<uuid>` parses as a UUID matching a row in `roles` (non-UUID platform roles such as `role:admin` continue mirroring into `authorization_tuples` without FK errors).
- **Rationale**: Eliminates ephemeral-group asymmetry between self and admin queries, avoids `UNION ALL` duplicate rows and cursor instability, prevents raw `role#assignee` rows from leaking into direct resource permissions, keeps `relation = ANY(...)` scans sort-free, and mirrors `user_roles` and `group_roles` uniformly without cross-table tenant drift.
- **Alternatives Considered**:
  - *Server-side 3-way `UNION ALL` expanding `user_roles` and caller `claims.Groups` in `GET /users/{user_id}/permissions`*: Rejected because admin queries for other users cannot see ephemeral JWT groups, producing inconsistent behavior and duplicate cursor rows.
  - *`OFFSET`/`LIMIT` pagination*: Rejected because linear offset scans degrade as tuple counts grow.

## Database Schema Modifications

New migration `migrations/00004_rebac_management_schema.sql`:

```sql
-- +goose Up
-- +goose StatementBegin
ALTER TABLE authorization_rule
    ADD COLUMN tenant_match BOOLEAN NOT NULL DEFAULT false;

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

DROP INDEX IF EXISTS idx_authorization_tuples_subject_userset;

CREATE INDEX idx_authz_tuples_subject_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, seq_id)
    INCLUDE (object_type, object_id, relation);

CREATE INDEX idx_authz_tuples_subject_type_seq
    ON authorization_tuples (tenant, subject_type, subject_id, user_set_subject_relation, object_type, seq_id)
    INCLUDE (relation, object_id);

CREATE INDEX idx_authz_tuples_object_seq
    ON authorization_tuples (tenant, object_type, object_id, relation, seq_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authz_tuples_object_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_type_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_seq;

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

ALTER TABLE authorization_rule
    DROP COLUMN IF EXISTS tenant_match;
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
- **[Risk] `condition tenant_match` friction on cross-tenant resource access (#154)** -> **Mitigation**: Keep `tenant_match` default-off (`tenant_enabled = false`) on route rules in Phase 1 and evaluate full removal in #154.
- **[Risk] Future `.fga` types using cross-object `from parent` (`tupleToUserset`) for `can_grant`** -> **Mitigation**: `ModelInspector` detects non-concentric `can_grant` definitions at startup and logs/rejects unsupported expressions until `ListObjects` fallback is needed.

## Migration Plan

1. Ensure PR #149 (`TokenClaims` contextual groups and `owner`-free `core.fga`) is merged and `hook-service` emits UUIDv7 group IDs.
2. Run `authorization-service migrate` to apply `00004_rebac_management_schema.sql` before rolling out updated binaries.
3. Compile and write the updated `.fga` model (`authz write-model`) and seed `authorization-service/rules.yaml` (`seed`).
4. Deploy updated `worker` and `serve` instances with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.
5. Roll back by redeploying the previous binary version and running `goose down` only if `roles`/`user_roles`/`group_roles` data can be discarded.
