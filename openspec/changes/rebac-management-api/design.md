# Design

## Context

`cmd/serve.go` currently starts `server/grpc.Server` (`:9091`) with `ExternalAuthzService` (`envoy.service.auth.v3.Authorization`) and `server/rest.Gateway` (`:8070`) serving `GET /healthz`. `cmd/worker.go` runs the background `permission_update_work` queue loop (`worker.Worker` + `worker.Processor`), the stale-row `worker.Reaper`, and `GET /healthz`.

Two codebase gaps affect domain permission management today:
1. `worker.Processor.getTenantID` (`internal/service/worker/processor.go`) returns the `service` slug placeholder because `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) lacks a `tenant` field, and `Processor.buildTuples` attaches `tenant_match` unconditionally even when a model relation omits `with tenant_match`.
2. `authorization_tuples` (`migrations/00003_add_permission_update_work.sql`) stores monolithic `"type:id"` strings without `tenant`, monotonic cursor sequence IDs, or `roles` / `user_roles` tables.

See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Define `RebacManagementService` in `api/proto/v1/management.proto` and expose it on `cmd/serve.go` over both gRPC and `grpc-gateway` REST (`/api/v1/*`) with generated OpenAPI v2 and v3 specs.
- Keep one STS OIDC verifier (`ext_authz_service.jwk_set_url`) and enforce two-tier authorization: mesh route rules (`authz/model/services/authorization-service/rules.yaml`) plus handler-level OpenFGA `BatchCheck` payload inspection.
- Route all permission and role-assignment writes through `permission_update_work`, returning `202 Accepted` with `operation_id` (`UUIDv7`).
- Cache an in-memory `ModelInspector` from `ReadAuthorizationModel` to serve `GET /api/v1/permissions`, expand `permission_type=can_grant` for authorized search, validate writes synchronously, and drive model-aware `tenant_match` attachment in `worker.Processor`.
- Support keyset pagination (`seq_id > after`) across `roles`, `user_roles`, and `authorization_tuples`.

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
        EXTSVC["ExternalAuthzService (Check)"]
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
        QUEUE[("permission_update_work (+ tenant)")]
        ROLES[("roles + user_roles")]
        TUPLES[("authorization_tuples (seq_id, tenant, generated parts)")]
        FGA["OpenFGA (BatchCheck, Write, ReadAuthorizationModel)"]
    end

    EXT -->|"1. Route rule check"| EXTSVC
    EXTSVC --> FGA
    PROXY -->|"2. /api/v1/*"| REST
    REST -->|"grpc-gateway"| GRPC
    GRPC --> MGMT
    MGMT -->|"Verify STS JWT + inspect model"| INSP
    MGMT -->|"Payload inspection (can_grant + perm + tenant)"| FGA
    MGMT -->|"Read roles / permissions (seq_id > after)"| ROLES
    MGMT -->|"direct UNION ALL user_roles"| TUPLES
    MGMT -->|"Enqueue envelope (202 + operation_id)"| QUEUE
    LOOP -->|"ClaimBatch"| QUEUE
    LOOP -->|"ApplyTuples"| FGA
    LOOP -->|"RecordProcessed"| TUPLES
    LOOP -->|"Sync role#assignee"| ROLES
    REAP --> QUEUE
```

## Decisions

### Decision 1: Protobuf Contract (`management.proto`), `allow_delete_body`, and Hosting on `serve`
- **Choice**:
  - Define `RebacManagementService` in `api/proto/v1/management.proto` mapping HTTP routes under `/api/v1/*`:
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

### Decision 2: Single STS JWKS, Computed `can_grant` Alias, and Two-Tier Payload Inspection
- **Choice**:
  - Add computed `define can_grant: <top_relation>` aliases to assignable types in `authz/model/` (`core/core.fga` `generic-asset`: `editor`; `tenant-service.fga` `tenant`: `can_delete`; `support.fga` `support/feature`: `can_administer`), avoiding any `owner` concept or stored `owner` tuples.
  - Add `authz/model/services/authorization-service/rules.yaml` so mesh `ext_authz` enforces baseline access (`can_access` on `service:authorization-service`) and forwards the minted STS JWT (`sub`, `org`).
  - Verify the STS Bearer JWT in `RebacManagementService` using `ext_authz_service.jwk_set_url`. Set `tenant = claims.Org` when `MultitenancyEnabled=true` (rejecting empty `org` with `Unauthenticated`) and `tenant = ""` when `MultitenancyEnabled=false`.
  - Enforce handler-level OpenFGA `BatchCheck` (max 50 resource items per request) with context `{"tenant_enabled": MultitenancyEnabled, "user_tenant": tenant}`:
    - Resource grant/revoke (`POST`/`DELETE .../permissions`): caller `user:{sub}` MUST pass both `can_grant` and `permission_type` on every target `resource_type:resource_id`.
    - Role mutations (`PUT`/`DELETE /roles/{role_id}`, `POST`/`DELETE /roles/{role_id}/permissions`, `POST`/`DELETE /users/{user_id}/roles`): when `MultitenancyEnabled=true`, caller MUST also pass `can_edit` on `tenant:{tenant}`.
    - Cross-tenant user target (`POST /users/{user_id}/permissions`, `POST /users/{user_id}/roles`): when `MultitenancyEnabled=true`, target `user:{user_id}` MUST pass `can_view` on `tenant:{tenant}`.
    - Read privacy (`GET /users/{user_id}/permissions`, `GET /users/{user_id}/roles`): if `user_id != sub` and `MultitenancyEnabled=true`, caller MUST pass `can_edit` on `tenant:{tenant}`.
- **Rationale**: Prevents privilege escalation and cross-tenant leaks synchronously without adding an `owner` relation or a second JWKS provider.
- **Alternatives Considered**:
  - *Dedicated `owner` relation on every resource*: Rejected to avoid introducing a separate ownership model alongside `can_delete`/`can_administer`.
  - *Dual-JWKS (`UserAccount` vs `ServiceAccount`)*: Rejected because STS already normalizes both session cookies and M2M client tokens into STS JWTs.

### Decision 3: Cached `ModelInspector` for Catalog, `can_grant` Search, Validation, and `tenant_match`
- **Choice**: Introduce `internal/service/management/model_inspector.go` (shared or in `internal/model` / `internal/integration/openfga` helper) that loads `ReadAuthorizationModel(AuthorizationModelID)` once and caches the parsed type/relation graph for the process lifetime:
  1. **Assignable catalog (`GET /api/v1/permissions`)**: Returns relations that declare direct `[user]` or `[role#assignee]` type restrictions, excluding computed-only relations (`can_grant`).
  2. **Concentric & computed filter expansion (`permission_type`, `exact`)**: By default (`exact=false`), resolves same-object concentric union and `computedUserset` chains (`can_grant -> ['can_delete']`, `can_view -> ['can_view', 'can_edit', 'can_delete']`) into concrete stored relation arrays for SQL `t.relation = ANY(...)` queries; when `exact=true`, matches only literal stored `t.relation = $permission_type`.
  3. **Synchronous payload validation**: Rejects unknown `resource_type`s or non-assignable `permission_type`s with `InvalidArgument` (`400`) before queueing.
  4. **Model-aware `tenant_match` in `worker.Processor`**: Attaches `Condition{Name: "tenant_match", Context: {"tenant": row.Tenant}}` only when the target `(object_type, relation, subject_type)` declares `tenant_match` in the cached model.
- **Rationale**: Eliminates hardcoded per-service relation maps, powers authorized UI search from existing SQL indexes, and fixes unconditional `tenant_match` write failures against real OpenFGA servers.
- **Alternatives Considered**:
  - *OpenFGA `ListObjects` for every UI search*: Rejected as the primary path because `ListObjects` lacks cursor pagination and caps unsorted results at 1000 items.

### Decision 4: Asynchronous Queue Persistence & Soft-Delete Role Cleanup
- **Choice**:
  - Add `InsertReturningID(ctx, WorkRow) (string, error)` to `PermissionWorkRepository`, using reserved service slug `"authorization-service"` and caller-supplied `Idempotency-Key` header (defaulting to a generated `UUIDv7` when omitted).
  - Return HTTP `202 Accepted` (via `grpc.SetHeader` + `grpc-gateway` response modifier when an `operation_id` header/field is set) containing `operation_id` and `status = "received"`.
  - On `DELETE /api/v1/roles/{role_id}`: in a single Postgres transaction, set `roles.deleted_at = now()`, read the role's current `user_roles` and `authorization_tuples` rows to build delete `PermissionOperation`s, and enqueue one cleanup work row in `permission_update_work`.
- **Rationale**: Soft-deleting `roles.deleted_at` immediately hides the role from `GET /api/v1/roles` and `GET /api/v1/users/{user_id}/permissions` (`WHERE r.deleted_at IS NULL`), while the worker cleans up OpenFGA tuples asynchronously without distributed transactions.
- **Alternatives Considered**:
  - *Synchronous PG transaction bracketing OpenFGA `Write`*: Rejected for Phase 1 to avoid holding DB connections across network RPCs and split-brain commit edge cases.

### Decision 5: Normalized Tables, Generated Tuple Parts, and `seq_id` Keyset Pagination
- **Choice**:
  - Create `roles` (`id UUID PK`, `tenant`, `seq_id`, `name`, `description`, `deleted_at`) and `user_roles` (`seq_id`, `tenant`, `user_id`, `role_id UUID FK`).
  - Extend `authorization_tuples` with `seq_id BIGINT GENERATED ALWAYS AS IDENTITY`, `tenant TEXT NOT NULL DEFAULT ''`, and stored generated columns `subject_type`, `subject_id`, `object_type`, and `object_id` derived via `split_part` / `substr` on the first `:` delimiter.
  - Serve `GET /api/v1/users/{user_id}/permissions` via `UNION ALL` of direct user rows (`subject_type = 'user'`) and active role rows (`user_roles JOIN roles WHERE deleted_at IS NULL JOIN authorization_tuples WHERE subject_type = 'role' AND user_set_subject_relation = 'assignee'`), ordered by `t.seq_id ASC` with `t.seq_id > $after LIMIT $page_size`.
  - In `RecordProcessed`, synchronize `(user:<uid>, assignee, role:<uuid>)` writes/deletes into `user_roles` whenever `<uuid>` parses as a UUID matching a row in `roles` (non-UUID platform roles such as `role:admin` continue mirroring into `authorization_tuples` without FK errors).
- **Rationale**: Stored generated columns guarantee zero drift with `subject`/`object`, support native B-tree composite indexes, and keep `t.seq_id` strictly unique across the `UNION ALL` branches (`subject_type = 'user'` vs `'role'`, with unique `(tenant, user_id, role_id)`).
- **Alternatives Considered**:
  - *`OFFSET`/`LIMIT` pagination*: Rejected because linear offset scans degrade as tuple counts grow.

## Database Schema Modifications

New migration `migrations/00004_rebac_management_schema.sql`:

```sql
-- +goose Up
-- +goose StatementBegin
ALTER TABLE permission_update_work
    ADD COLUMN tenant TEXT NOT NULL DEFAULT '';

CREATE INDEX idx_permission_update_work_id_tenant
    ON permission_update_work (id, tenant);

CREATE TABLE roles (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY UNIQUE,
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
    seq_id     BIGINT      GENERATED ALWAYS AS IDENTITY UNIQUE,
    tenant     TEXT        NOT NULL DEFAULT '',
    user_id    TEXT        NOT NULL,
    role_id    UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT uq_user_roles_tenant_user_role UNIQUE (tenant, user_id, role_id)
);

CREATE INDEX idx_user_roles_tenant_user_seq
    ON user_roles (tenant, user_id, seq_id);

CREATE INDEX idx_user_roles_role_id
    ON user_roles (role_id);

ALTER TABLE authorization_tuples
    ADD COLUMN seq_id       BIGINT GENERATED ALWAYS AS IDENTITY UNIQUE,
    ADD COLUMN tenant       TEXT   NOT NULL DEFAULT '',
    ADD COLUMN subject_type TEXT   GENERATED ALWAYS AS (split_part(subject, ':', 1)) STORED,
    ADD COLUMN subject_id   TEXT   GENERATED ALWAYS AS (substr(subject, strpos(subject, ':') + 1)) STORED,
    ADD COLUMN object_type  TEXT   GENERATED ALWAYS AS (split_part(object, ':', 1)) STORED,
    ADD COLUMN object_id    TEXT   GENERATED ALWAYS AS (substr(object, strpos(object, ':') + 1)) STORED;

CREATE INDEX idx_authz_tuples_subject_seq
    ON authorization_tuples (tenant, subject_type, subject_id, seq_id);

CREATE INDEX idx_authz_tuples_subject_filter_seq
    ON authorization_tuples (tenant, subject_type, subject_id, object_type, relation, seq_id);

CREATE INDEX idx_authz_tuples_object_lookup
    ON authorization_tuples (tenant, object_type, object_id, relation);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authz_tuples_object_lookup;
DROP INDEX IF EXISTS idx_authz_tuples_subject_filter_seq;
DROP INDEX IF EXISTS idx_authz_tuples_subject_seq;

ALTER TABLE authorization_tuples
    DROP COLUMN IF EXISTS object_id,
    DROP COLUMN IF EXISTS object_type,
    DROP COLUMN IF EXISTS subject_id,
    DROP COLUMN IF EXISTS subject_type,
    DROP COLUMN IF EXISTS tenant,
    DROP COLUMN IF EXISTS seq_id;

DROP TABLE IF EXISTS user_roles;
DROP TABLE IF EXISTS roles;

DROP INDEX IF EXISTS idx_permission_update_work_id_tenant;
ALTER TABLE permission_update_work
    DROP COLUMN IF EXISTS tenant;
-- +goose StatementEnd
```

## Cross-Cutting Considerations

- **Security**: Never log raw Bearer JWTs. Enforce strict tenant isolation (`tenant = jwt.org`) on all SQL reads/writes and OpenFGA checks. Cap batch sizes at 50 items so each payload inspection fits within one OpenFGA `BatchCheck` call with explicit `context.WithTimeout`.
- **Performance & Scalability**: `ModelInspector` caches immutable OpenFGA model metadata in memory; `seq_id` keyset indexes deliver $O(\log N + \text{page\_size})$ pagination without sort spills.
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
