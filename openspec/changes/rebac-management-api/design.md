# Design

## Context

`cmd/serve.go` currently starts `server/grpc.Server` (`:9091`) with `ExternalAuthzService` (`envoy.service.auth.v3.Authorization`) and `server/rest.Gateway` (`:8070`) serving `GET /healthz`. `cmd/worker.go` runs the background `permission_update_work` queue loop (`worker.Worker` + `worker.Processor`), the stale-row `worker.Reaper`, and `GET /healthz`.

Three codebase gaps affect domain permission management and tenancy today:
1. `worker.Processor.getTenantID` (`internal/service/worker/processor.go`) returns the `service` slug placeholder because `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) lacks a `tenant` field, and `Processor.buildTuples` attaches `tenant_match` unconditionally even when a model relation omits `with tenant_match`.
2. `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) wires `tenant_enabled` globally across all `ExternalAuthzService` route checks (`internal/service/authz/external.go:236-250`, failing on nil `matchedRule.Tenant` and breaking URL-scoped `/tenants/{tenant_id}` checks when `jwt.org` is empty or set to another org), while `core.fga` carries unused `owner` relations on `group` and `role` and omits `with tenant_match` on direct `[user]` resource relations.
3. `authorization_tuples` (`migrations/00003_add_permission_update_work.sql`) stores monolithic `"type:id"` strings without `tenant`, monotonic cursor sequence IDs, or `roles` / `user_roles` tables.

See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Define `RebacManagementService` in `api/proto/v1/management.proto` and expose it on `cmd/serve.go` over both gRPC and `grpc-gateway` REST (`/api/v1/*`) with generated OpenAPI v2 and v3 specs.
- Keep one STS OIDC verifier (`ext_authz_service.jwk_set_url`), remove unused `owner` relations from `core.fga`, drop process-wide `MULTITENANCY_ENABLED`, and disable `tenant_match` by default (`tenant_enabled = false`) so it activates strictly per decision (`tenant_match: true` on route rules or tenant-scoped resource grant checks).
- Route all permission and role-assignment writes through `permission_update_work` without altering its table schema, returning `202 Accepted` with `operation_id` (`UUIDv7`) and `Location: /api/v1/operations/{operation_id}`.
- Cache an in-memory `ModelInspector` from `ReadAuthorizationModel` to serve `GET /api/v1/permissions`, expand `permission_type=can_grant` and concentric filters, validate writes synchronously, and attach `tenant_match` on conditioned relations in `worker.Processor`.
- Support keyset pagination (`seq_id > after`) across `roles`, `user_roles`, and `authorization_tuples` with Index-Only Scan coverage under expanded `relation = ANY(...)` filters.

**Non-Goals:**
- Adding HTTP/gRPC servers, operating modes, or dual-JWKS configuration to `cmd/worker.go`.
- Ingesting `resource.created` lifecycle events or running role-template backfills (Phase 2).
- Calling OpenFGA `ListObjects` on concentric user/role types that SQL + `ModelInspector` already resolve deterministically.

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
        ROLES[("roles + user_roles (user_id, role_id)")]
        TUPLES[("authorization_tuples (seq_id, tenant, generated parts)")]
        FGA["OpenFGA (BatchCheck, Write, ReadAuthorizationModel)"]
    end

    EXT -->|"1. Route rule check (default tenant_enabled=false)"| EXTSVC
    EXTSVC --> FGA
    PROXY -->|"2. /api/v1/*"| REST
    REST -->|"grpc-gateway"| GRPC
    GRPC --> MGMT
    MGMT -->|"Verify STS JWT + inspect model"| INSP
    MGMT -->|"Payload inspection (can_grant + perm + tenant)"| FGA
    MGMT -->|"Read roles / permissions (seq_id > after)"| ROLES
    MGMT -->|"direct UNION ALL user_roles"| TUPLES
    MGMT -->|"Enqueue envelope (202 + Location)"| QUEUE
    LOOP -->|"ClaimBatch"| QUEUE
    LOOP -->|"ApplyTuples"| FGA
    LOOP -->|"RecordProcessed"| TUPLES
    LOOP -->|"Sync role#assignee"| ROLES
    REAP --> QUEUE
```

## Decisions

### Decision 1: Protobuf Contract (`management.proto`), `allow_delete_body`, and Hosting on `serve`
- **Choice**:
  - Define `RebacManagementService` in `api/proto/v1/management.proto` mapping HTTP routes under `/api/v1/*` (with optional `tenant` parameter on tenant-scoped RPCs defaulting to `claims.Org`):
    - Roles: `ListRoles` (`GET /api/v1/roles`), `GetRole` (`GET /api/v1/roles/{role_id}`), `UpsertRole` (`PUT /api/v1/roles/{role_id}`), `DeleteRole` (`DELETE /api/v1/roles/{role_id}`).
    - Catalog: `ListAvailablePermissions` (`GET /api/v1/permissions`).
    - Role permissions: `ListRolePermissions` (`GET /api/v1/roles/{role_id}/permissions`), `GrantRolePermissions` (`POST /api/v1/roles/{role_id}/permissions`), `RevokeRolePermissions` (`DELETE /api/v1/roles/{role_id}/permissions`, `body: "*"`).
    - User permissions & search: `ListUserPermissions` (`GET /api/v1/users/{user_id}/permissions`), `GrantUserPermissions` (`POST /api/v1/users/{user_id}/permissions`), `RevokeUserPermissions` (`DELETE /api/v1/users/{user_id}/permissions`, `body: "*"`).
    - User roles: `ListUserRoles` (`GET /api/v1/users/{user_id}/roles`), `AssignUserRole` (`POST /api/v1/users/{user_id}/roles`), `RemoveUserRole` (`DELETE /api/v1/users/{user_id}/roles/{role_id}`).
    - Operations: `GetOperation` (`GET /api/v1/operations/{operation_id}`).
  - Add `allow_delete_body=true` to `protoc-gen-openapiv2` options in `buf.gen.yaml` so batch natural-key `DELETE` endpoints generate valid Swagger v2 and OpenAPI v3 definitions.
  - Add `optional string tenant = 9;` to `PermissionUpdateEnvelope` in `api/proto/v1/messages.proto`.
  - Register `RebacManagementService` in `server/grpc` and wire `RegisterRebacManagementServiceHandler` in `server/rest/gateway.go` from `cmd/serve.go`.
- **Rationale**: Reuses the existing `buf` + `grpc-gateway` + `openapi/convert.go` pipeline and keeps `worker` free of network API surface.
- **Alternatives Considered**:
  - *Hosting on `worker` with `standalone`/`hybrid` modes*: Rejected because `serve` already owns external traffic, STS JWKS, Postgres, and OpenFGA clients.
  - *Surrogate `{ent_id}` path parameter on `DELETE`*: Rejected because async writes have no surrogate row ID before worker processing and OpenFGA deletes by natural tuple key.

### Decision 2: No `owner`, Computed `can_grant`, and Per-Decision `tenant_match` Enforcement
- **Choice**:
  - Remove `define owner` from `group` and `role` in `authz/model/core/core.fga`, add `[user with tenant_match, role#assignee]` on `generic-asset` (`viewer`, `editor`) so direct resource grants obey session dormancy when requested, and add computed `define can_grant: <top_relation>` aliases (`core.fga` `generic-asset`: `editor`; `tenant-service.fga` `tenant`: `can_delete`; `support.fga` `support/feature`: `can_administer`).
  - Remove `config.MultitenancyEnabled` (`MULTITENANCY_ENABLED`) and the broken `matchedRule.Tenant` check in `internal/service/authz/external.go`. Add optional `tenant_match: bool` (default `false`) to `rules.SeedRule` (`rules.yaml`) and `authorization_rule` so `ExternalAuthzService` passes `Context: {"tenant_enabled": matchedRule.TenantMatch, "user_tenant": claims.Org}` — keeping `tenant_match` disabled across the board unless a route rule explicitly opts in.
  - Add `authz/model/services/authorization-service/rules.yaml` (`tenant_match: false` default) enforcing `can_access` on `service:authorization-service` and forwarding the STS JWT (`sub`, `org`).
  - Verify the STS Bearer JWT in `RebacManagementService` via `ext_authz_service.jwk_set_url` and resolve `tenant` from the request's optional `tenant` field, defaulting to `claims.Org` (`""` when unset).
  - Enforce handler-level OpenFGA `BatchCheck` (max 50 resource items per request) with per-decision `tenant_enabled`:
    - Resource grant/revoke (`POST`/`DELETE .../permissions`): caller `user:{sub}` MUST pass both `can_grant` and `permission_type` on every target `resource_type:resource_id` with `Context: {"tenant_enabled": tenant != "", "user_tenant": tenant}`.
    - Role & assignment admin gate (`PUT`/`DELETE /roles/{role_id}`, `POST`/`DELETE /roles/{role_id}/permissions`, `POST`/`DELETE /users/{user_id}/roles`, and `GET /users/{user_id}/...` when `user_id != sub`): evaluated with `tenant_enabled: false` — when `tenant != ""`, caller MUST pass `can_edit` on `tenant:{tenant}`; when `tenant == ""`, caller MUST pass `assignee` on `role:admin`.
    - Tenant user membership gate (`POST /users/{user_id}/permissions`, `POST /users/{user_id}/roles` when `tenant != ""`): target `user:{user_id}` MUST pass `can_view` on `tenant:{tenant}` (`tenant_enabled: false`).
- **Rationale**: Eliminates the unused `owner` concept, closes single-tenant/global admin gaps with `role:admin`, and lets URL-scoped (`/tenants/{tenant_id}`), global (`support/*`), and `jwt.org`-bound singleton routes coexist in one deployment.
- **Alternatives Considered**:
  - *Process-wide `MULTITENANCY_ENABLED` flag*: Rejected because forcing `tenant_enabled = true` globally breaks URL-scoped `/tenants/{tenant_id}` routes when `jwt.org` is empty or set to another org, and rejecting empty `jwt.org` blocks global/platform administration.
  - *Dropping `condition tenant_match` altogether*: Rejected because federated collection routes without `{tenant_id}` in the URL still need opt-in `jwt.org` role dormancy at the Envoy edge.
  - *Dedicated `owner` relation or dual-JWKS*: Rejected to avoid a second ownership hierarchy and because STS already normalizes tokens.

### Decision 3: Cached `ModelInspector` for Catalog, `can_grant` Search, Validation, and `tenant_match`
- **Choice**: Introduce `internal/model/permissions/model_inspector.go` that loads `ReadAuthorizationModel(AuthorizationModelID)` once and caches the parsed type/relation graph for the process lifetime:
  1. **Assignable catalog (`GET /api/v1/permissions`)**: Returns relations that declare direct `[user]` or `[role#assignee]` type restrictions, excluding computed-only relations (`can_grant`).
  2. **Concentric & computed filter expansion (`permission_type`, `exact`)**: By default (`exact=false`), resolves same-object concentric union and `computedUserset` chains (`can_grant -> ['can_delete']`, `can_view -> ['can_view', 'can_edit', 'can_delete']`) into concrete stored relation arrays for SQL `t.relation = ANY(...)` queries; when `exact=true`, matches only literal stored `t.relation = $permission_type`.
  3. **Synchronous payload validation**: Rejects unknown `resource_type`s or non-assignable `permission_type`s with `InvalidArgument` (`400`) before queueing.
  4. **Model-aware `tenant_match` in `worker.Processor`**: Always attaches `Condition{Name: "tenant_match", Context: {"tenant": env.GetTenant()}}` (`""` when global) when the target `(object_type, relation, subject_type)` declares `tenant_match` in the cached model, and omits `Condition` otherwise.
- **Rationale**: Eliminates hardcoded per-service relation maps, powers authorized UI search from SQL indexes, and writes conditioned tuples uniformly without a worker `multitenancy_enabled` flag.
- **Alternatives Considered**:
  - *OpenFGA `ListObjects` for every UI search*: Rejected as the primary path because `ListObjects` lacks cursor pagination and caps unsorted results at 1000 items.

### Decision 4: Asynchronous Queue Persistence & Soft-Delete Role Cleanup
- **Choice**:
  - Keep `permission_update_work` DDL completely untouched (`tenant` rides inside `PermissionUpdateEnvelope.tenant` in `payload`). Add `InsertReturningID(ctx, WorkRow) (string, error)` and `GetByID(ctx, id) (*OperationRecord, error)` to `PermissionWorkRepository`, using reserved service slug `"authorization-service"` and namespacing caller `Idempotency-Key` headers as `<tenant>:<key>` (defaulting `<key>` to a generated `UUIDv7` when omitted) so tenants cannot collide on `(service, idempotency_key)`.
  - Return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` (via `grpc.SetHeader` + `grpc-gateway` response modifier) containing `operation_id` and `status = "received"`. On `GET /api/v1/operations/{operation_id}`, verify `row.Service == "authorization-service"` and `decodedEnvelope.GetTenant() == callerTenant` (returning `404` otherwise).
  - On `DELETE /api/v1/roles/{role_id}`: in a single Postgres transaction, set `roles.deleted_at = now()`, read the role's current `user_roles` and `authorization_tuples` rows to build delete `PermissionOperation`s, and enqueue one cleanup work row in `permission_update_work`.
- **Rationale**: Soft-deleting `roles.deleted_at` immediately hides the role from `GET /api/v1/roles` and `GET /api/v1/users/{user_id}/permissions` (`WHERE r.deleted_at IS NULL`), while the worker cleans up OpenFGA tuples asynchronously without distributed transactions.
- **Alternatives Considered**:
  - *Synchronous PG transaction bracketing OpenFGA `Write`*: Rejected for Phase 1 to avoid holding DB connections across network RPCs and split-brain commit edge cases.

### Decision 5: Normalized Tables, Generated Tuple Parts, and `seq_id` Keyset Pagination
- **Choice**:
  - Create `roles` (`seq_id`, `id UUID PK`, `tenant`, `name`, `description`, `deleted_at`) and `user_roles` (`seq_id`, `user_id`, `role_id UUID FK`, `PRIMARY KEY (user_id, role_id)` — omitting redundant `tenant` on `user_roles` since `role_id` already binds to `roles.tenant`).
  - Keep `00003`'s global tuple unique constraints on `authorization_tuples` (matching OpenFGA's single tuple space), drop the redundant `idx_authorization_tuples_subject_userset` index, and add `seq_id BIGINT GENERATED ALWAYS AS IDENTITY` (without redundant inline `UNIQUE`), `tenant TEXT NOT NULL DEFAULT ''`, stored generated columns `subject_type`, `subject_id`, `object_type`, and `object_id`, a colon-delimiter `CHECK` constraint, and `INCLUDE`-backed keyset indexes so `relation = ANY(...)` stays strictly ordered by `seq_id` as an Index-Only Scan.
  - Serve `GET /api/v1/users/{user_id}/permissions` via `UNION ALL` of direct resource rows (`subject_type = 'user' AND user_set_subject_relation IS NULL AND object_type != 'role' AND tenant = $tenant`) and active role rows (`user_roles JOIN roles WHERE tenant = $tenant AND deleted_at IS NULL JOIN authorization_tuples WHERE subject_type = 'role' AND user_set_subject_relation = 'assignee'`), ordered by `t.seq_id ASC` with `t.seq_id > $after LIMIT $page_size`.
  - In `RecordProcessed`, scope `authorization_tuples` deletes by `tenant = $tenant` and synchronize `(user:<uid>, assignee, role:<uuid>)` writes/deletes into `user_roles (user_id, role_id)` whenever `<uuid>` parses as a UUID matching a row in `roles` (non-UUID platform roles such as `role:admin` continue mirroring into `authorization_tuples` without FK errors).
- **Rationale**: Preserves the explicit `user_roles` mapping table without cross-table tenant drift, avoids `seq_id` index bloat, prevents raw `role#assignee` rows from leaking into direct resource permissions, and keeps `relation = ANY(...)` scans sort-free.
- **Alternatives Considered**:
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

DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;

ALTER TABLE authorization_rule
    DROP COLUMN IF EXISTS tenant_match;
-- +goose StatementEnd
```

## Cross-Cutting Considerations

- **Security**: Never log raw Bearer JWTs. Enforce explicit scope checks (`tenant:{tenant}` when `tenant != ""`, `role:admin` when `tenant == ""`) and per-decision `tenant_enabled` context on resource grants. Cap batch sizes at 50 items so each payload inspection fits within one OpenFGA `BatchCheck` call with explicit `context.WithTimeout`.
- **Performance & Scalability**: `ModelInspector` caches immutable OpenFGA model metadata in memory; `INCLUDE`-backed `seq_id` keyset indexes deliver $O(\log N + \text{page\_size})$ Index-Only Scans without sort spills even when concentric relations expand to `relation = ANY(...)`.
- **Observability**: Reuse `server/grpc` and `server/rest` request-ID, structured `slog` (`*Context`), and Prometheus middleware, adding management operation counters and latency histograms in `internal/metrics`.

## Risks / Trade-offs

- **[Risk] Eventual consistency between `202 Accepted` and read projections** -> **Mitigation**: Return `operation_id` on every queued mutation and expose `GET /api/v1/operations/{operation_id}` so UIs can confirm completion before refreshing state.
- **[Risk] Brief OpenFGA window after `DELETE /api/v1/roles/{role_id}` before worker runs** -> **Mitigation**: Soft-delete `roles.deleted_at` immediately for API reads and place `user:{uid} assignee role:{id}` deletes first in the queued cleanup envelope so role membership edges disappear immediately on apply.
- **[Risk] Future `.fga` types using cross-object `from parent` (`tupleToUserset`) for `can_grant`** -> **Mitigation**: `ModelInspector` detects non-concentric `can_grant` definitions at startup and logs/rejects unsupported expressions until `ListObjects` fallback is needed.

## Migration Plan

1. Run `authorization-service migrate` to apply `00004_rebac_management_schema.sql` before rolling out updated binaries.
2. Compile and write the updated `.fga` model (`authz write-model`) and seed `authorization-service/rules.yaml` (`seed`).
3. Deploy updated `worker` and `serve` instances with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.
4. Roll back by redeploying the previous binary version and running `goose down` only if `roles`/`user_roles` data can be discarded.
