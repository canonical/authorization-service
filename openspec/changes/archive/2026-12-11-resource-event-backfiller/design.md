# Design

## Context

Phase 1 (`rebac-management-api`) adds `roles`, `user_roles`, `group_roles`, and normalized `authorization_tuples` (`migrations/00004_rebac_management_schema.sql`), `PermissionUpdateEnvelope.tenant`, `ModelInspector`, and `RebacManagementService` on `serve`. PR #149 also removed `condition tenant_match` from `core.fga` and `worker.Processor`, because roles are UUID-scoped per tenant.

Currently, `RuleSeeder` (`internal/service/rules/seeder.go`) replaces route rules when `revision` advances, `PermissionUpdateEnvelope` carries only low-level `PermissionOperation` tuples, and `openFGAApplier.ApplyTuples` (`internal/service/worker/applier.go`) sends one unchunked OpenFGA `Write` request (capped at 100 tuples). See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Model `role_types` (`admin`, `editor`, `viewer`, extensible later to `<service>/<role-type>`) and a `role_role_types` junction table (`1 role -> N role_types`) for future GCP-IAM-style role composition without schema churn.
- Expose read-only `GET /api/v1/role-types` and `GET /api/v1/role-types/{slug}` discovery endpoints on `serve`, plus `is_system` and `role_types` on role responses.
- Extend `SeedFile` (`rules.yaml`), `ValidateSeedFile`, `authz validate`, and `RuleSeeder` with an optional `backfill` section mapping each owned `object_resource_type` to `role_types` relation lists.
- Add `ResourceLifecycleEvent` (`CREATED`, `DELETED`, `{op, object}`) to `PermissionUpdateEnvelope` for roles-only expansion (`worker.Processor`) and chunk OpenFGA writes at `<= 100` tuples.
- Track live resources in `authorization_resources` and provide `cmd/backfill.go` (`authorization-service backfill --service <slug>`).

**Non-Goals:**
- Backfilling single-user (`actor`) or group permissions on `CREATED` events.
- Exposing `POST`, `PUT`, or `DELETE` APIs for `role_types`, `role_type_mappings`, or `role_role_types` in Phase 2.
- Attaching `tenant_match` conditions on OpenFGA writes.

## Architecture & Data Flow

```mermaid
flowchart TD
    subgraph Seed["Offline Validation & Seeding (cmd/seed, cmd/authz)"]
        YAML["services/<slug>/rules.yaml (rules + backfill.role_types)"]
        VAL["seed validate + authz validate (1 owner/type, role#assignee)"]
        SEEDER["RuleSeeder (revision-gated tx)"]
    end

    subgraph Serve["Read-Only Catalog & Role Protection (cmd/serve)"]
        MGT["RebacManagementService"]
        ENS_API["EnsureSystemRoles (lazy on GET /roles)"]
    end

    subgraph Ingest["cmd/listen (Kafka + gRPC)"]
        ENV["PermissionUpdateEnvelope (tenant + resource_events{op, object})"]
        LVAL["listen.Validator (namespace check)"]
    end

    subgraph Worker["cmd/worker (Processor + Applier)"]
        PROC["worker.Processor (roles-only join)"]
        ENS_W["EnsureSystemRoles (admin, editor, viewer)"]
        APP["openFGAApplier (chunked <= 100 tuples)"]
    end

    subgraph CLI["Operator Replay (cmd/backfill.go)"]
        BCLI["authorization-service backfill --service <slug>"]
    end

    subgraph Stores["PostgreSQL & OpenFGA"]
        RT[("role_types + role_role_types")]
        RTM[("role_type_mappings")]
        ROLES[("roles (is_system)")]
        RES[("authorization_resources")]
        QUEUE[("permission_update_work")]
        TUPLES[("authorization_tuples")]
        FGA["OpenFGA (Write, unconditioned)"]
    end

    YAML --> VAL
    YAML --> SEEDER --> RTM
    MGT -->|"GET /role-types"| RT
    MGT -->|"GET /role-types"| RTM
    MGT --> ENS_API --> ROLES
    ENV --> LVAL --> QUEUE
    BCLI -->|"Read live resources"| RES
    BCLI -->|"Enqueue chunked CREATED rows"| QUEUE
    QUEUE -->|"ClaimBatch"| PROC
    PROC --> ENS_W --> ROLES
    ROLES -->|"Link via role_role_types"| RT
    PROC -->|"JOIN roles -> role_role_types -> role_types -> role_type_mappings"| RTM
    PROC -->|"Chunked ApplyTuples"| APP --> FGA
    PROC -->|"RecordProcessed"| TUPLES
    PROC -->|"Upsert CREATED / Delete DELETED"| RES
```

## Decisions

### Decision 1: First-Class `role_types` and `role_role_types` (1-to-N) Instead of Name-Keyed Templates
- **Choice**:
  - Create `role_types` (`id UUID PK`, `slug TEXT UNIQUE`, `service_id UUID NULL REFERENCES federated_service (id) ON DELETE CASCADE`, `description TEXT`, `is_builtin BOOLEAN NOT NULL DEFAULT false`) and seed `admin`, `editor`, and `viewer` (`service_id = NULL`, `is_builtin = true`).
  - Create `role_role_types` (`role_id UUID REFERENCES roles (id) ON DELETE CASCADE`, `role_type_id UUID REFERENCES role_types (id) ON DELETE RESTRICT`, `PRIMARY KEY (role_id, role_type_id)`).
  - Add `is_system BOOLEAN NOT NULL DEFAULT false` to `roles`.
  - `EnsureSystemRoles(ctx, tenant)` inserts missing built-in system roles (`ON CONFLICT (tenant, name) WHERE deleted_at IS NULL DO NOTHING`) and links each role to its matching `role_type` in `role_role_types` (`ON CONFLICT DO NOTHING`) inside one transaction. Invoke `EnsureSystemRoles` before worker `CREATED` expansion while keeping `GET /api/v1/roles` and `seed` free of tenant role provisioning.
  - Update `RebacManagementService` (`UpsertRole`, `DeleteRole`) to return `FailedPrecondition` (`400`) when deleting or renaming a role with `is_system = true`.
- **Rationale**: Links tenant `roles` to `role_types` through a many-to-many table from day one. Phase 1 binds one built-in `role_type` per system role; future phases can allow federated services to register `<service>/<role-type>` bundles (`service_id != NULL`) and allow custom roles to combine multiple `role_types` like GCP IAM with zero schema migration or worker query changes.
- **Alternatives Considered**:
  - *Single `roles.role_type_id` FK column*: Rejected because a single FK prevents one custom role from composing multiple service `role_types` later.
  - *Name-only `system_role_templates` without `role_role_types`*: Rejected because it hardcodes 3 global names across schema, validation, and worker joins.

### Decision 2: Roles-Only `backfill` Block in `rules.yaml` and Single-Owner `role_type_mappings`
- **Choice**:
  - Add an optional `backfill` slice to `rules.SeedFile` (`internal/model/rules/seed.go`, supporting `snake_case` and `camelCase` keys):
    ```yaml
    backfill:
      - object_resource_type: support/ticket
        role_types:
          admin:
            - can_delete
          editor:
            - can_edit
          viewer:
            - can_view
    ```
  - Omit `actor_permission` and single-user/group mappings entirely.
  - `ValidateSeedFile` verifies unique `object_resource_type` aligned with `f.Service`, at least one `role_types` entry, non-empty relation lists with unique relation names per `(object_resource_type, role_type)`, and `role_types` keys in `{"admin", "editor", "viewer"}` for Phase 2.
  - `authz validate` verifies: (1) every mapped `object_resource_type` exists in the compiled model, (2) every listed relation exists on that type and accepts `[role#assignee]`, and (3) across all loaded `services/*/rules.yaml` files, no two services declare `backfill` mappings for the same `object_resource_type` (protecting unscoped shared types such as `tenant`).
  - Store seeded rules in one flat `role_type_mappings` table (`id`, `service_id`, `revision`, `object_resource_type`, `role_type_id`, `relation`) with `UNIQUE (object_resource_type, role_type_id, relation)` so database constraints enforce single-service ownership of any `object_resource_type` at seed time too.
- **Rationale**: Single-owner `object_resource_type` prevents service A from overwriting or deleting tuples on unscoped types (e.g., `tenant`) owned by service B, while list-valued relations per `role_type` support multiple grants per role type without arbitrary string templates.
- **Alternatives Considered**:
  - *Free-form object/subject template expressions (`object: ...`, `user: ...`)*: Rejected to prevent cross-object or non-role tuple injection via YAML.
  - *Keeping `actor` / `actor_permission` in `backfill`*: Rejected because producers needing creator grants can emit standard `PermissionOperation` items alongside `ResourceLifecycleEvent` in the same `PermissionUpdateEnvelope`.

### Decision 3: Read-Only `/api/v1/role-types` Catalog Endpoints on `serve`
- **Choice**:
  - Extend `RebacManagementService` (`api/proto/v1/management.proto`, exposed on gRPC + REST gateway) with:
    - `GET /api/v1/role-types` (`ListRoleTypes`: lists `role_types` with optional `service` or `resource_type` filters and their seeded `role_type_mappings` entries).
    - `GET /api/v1/role-types/{slug}` (`GetRoleType`: returns one `role_type` and its mapped `(object_resource_type, relation)` rules; returns `404` when absent).
  - Add `bool is_system` and `repeated string role_types` to `Role` messages returned by `ListRoles` and `GetRole`.
  - Allow any authenticated STS caller to read `/api/v1/role-types*` (matching `GET /api/v1/permissions`); omit write RPCs so `seed` remains the sole writer of mappings.
- **Rationale**: Avoids dual-writer conflicts between `seed` and runtime REST writes while giving portal UIs and operators visibility into role types and their per-resource permission rules.
- **Alternatives Considered**:
  - *Exposing `POST`/`PUT`/`DELETE /api/v1/role-types` alongside `rules.yaml` seeding*: Rejected for Phase 2 to avoid conflicting sources of truth until dynamic role-type authoring has a dedicated lifecycle.

### Decision 4: Additive `ResourceLifecycleEvent` (`op`, `object`) in `messages.proto`
- **Choice**:
  - Extend `api/proto/v1/messages.proto` additively:
    ```protobuf
    enum ResourceEventOp {
      RESOURCE_EVENT_OP_UNSPECIFIED = 0;
      RESOURCE_EVENT_OP_CREATED = 1;
      RESOURCE_EVENT_OP_DELETED = 2;
    }

    message ResourceLifecycleEvent {
      ResourceEventOp op = 1;
      string object = 2; // "type:id" e.g. "support/ticket:1"
    }
    ```
    Add `repeated ResourceLifecycleEvent resource_events = 10;` to `PermissionUpdateEnvelope`.
  - Update `listen.Validator` (`internal/service/listen/validator.go`) to require `len(operations) + len(resource_events) > 0`, validate `object` (`"type:id"` with non-empty parts), and enforce `<namespace> == env.service` whenever `object`'s type uses 2-segment (`<ns>/<type>`) or 3-segment (`<tenant>/<ns>/<type>`) scoping (unscoped types like `tenant` pass ingestion namespace checks and are checked against `role_type_mappings` ownership in the worker).
- **Rationale**: Preserves one ordered queue per service (`permission_update_work`) and lets producers combine `PermissionOperation` and `ResourceLifecycleEvent` entries atomically when needed.
- **Alternatives Considered**:
  - *Separate Kafka topic and work table*: Rejected because mixing `CREATED` / `DELETED` with manual grants in one queue preserves event ordering.

### Decision 5: Worker Roles-Only Expansion, `authorization_resources`, and `<= 100` Chunking
- **Choice**:
  - For each `CREATED` event in a claimed work row:
    1. Verify `(row.Service, object_type)` exists in `role_type_mappings` (if unmapped -> log a warning, increment `created_unmapped_skipped`, skip expansion without recording in `authorization_resources`, and continue applying bundled operations; tracked in #182).
    2. Call `EnsureSystemRoles(ctx, env.GetTenant())`.
    3. Join `roles -> role_role_types -> role_types -> role_type_mappings` for `(r.tenant = env.GetTenant(), r.deleted_at IS NULL, m.service_id, m.object_resource_type = object_type)`, deduplicate `(role:<r.id>#assignee, m.relation, event.Object)` (capped at 10,000 expanded writes per row), and emit unconditioned OpenFGA writes (aligned with PR #149's `tenant_match` removal).
    4. Upsert `(env.GetTenant(), row.Service, object_type, object_id)` into `authorization_resources` inside `RecordResourceProcessed`.
  - For each `DELETED` event:
    1. Verify `row.Service` owns `object_type` in `role_type_mappings` (or delete when `authorization_resources` records `(tenant, service, object_type, object_id)` owned by `row.Service`; reject cross-service deletes as permanent `unauthorized_resource_type` failure).
    2. Drain OpenFGA directly via `ReadObjectTuples` in bounded 100-tuple pages (up to 1,000 pages per claim, yielding `object_delete_incomplete`), deleting every tuple whose object is `event.Object` across all tenant labels (both backfilled role tuples and manual UI grants), mirroring each deleted page, and running a final `DeleteObjectTuples` mirror sweep once OpenFGA returns empty (subject-side cleanup tracked in #183).
    3. Delete matching rows from `authorization_resources` in `RecordResourceProcessed`.
  - Update `openFGAApplier.ApplyTuples` (`internal/service/worker/applier.go`) to execute sequential chunks of at most 100 combined write + delete operations using `ON_DUPLICATE_WRITES_IGNORE` and `ON_MISSING_DELETES_IGNORE`.
- **Rationale**: Draining OpenFGA directly via `ReadObjectTuples` matches `processRoleCleanup` so tuples applied before a prior bookkeeping failure are still removed, preserves single-service ownership across scoped and unscoped types, and stays idempotent across retries.
- **Alternatives Considered**:
  - *Filtering `DELETED` tuple cleanup by `authorization_tuples.service = row.Service`*: Rejected because Phase 1 manual UI grants are recorded under `service = "authorization-service"` and would remain orphaned on resource deletion.

### Decision 6: Operator Replay CLI (`authorization-service backfill`)
- **Choice**: Add `cmd/backfill.go` (`authorization-service backfill --service <slug> [--tenant <tenant>] [--batch-size 25]`) loading `ComponentPostgres` and `ComponentLogging`. It streams `(tenant, object_type, object_id)` from `authorization_resources` ordered by `(tenant, seq_id)` and enqueues chunked `PermissionUpdateEnvelope` rows (`CREATED` events with deterministic idempotency keys incorporating mapping revision and batch cursor) into `permission_update_work`.
- **Rationale**: Keeps `seed` fast and lets operators replay updated `backfill` mappings through the worker queue (subject to the accepted async races below).
- **Alternatives Considered**:
  - *Synchronous OpenFGA writes from CLI*: Rejected to keep all writes flowing through worker retries and `authorization_tuples` bookkeeping.

## Database Schema Modifications

New migration `migrations/00005_resource_event_backfiller.sql` (applied after `00004_rebac_management_schema.sql`):

```sql
-- +goose Up
-- +goose StatementBegin
CREATE TABLE role_types (
    id          UUID        PRIMARY KEY,
    slug        TEXT        NOT NULL UNIQUE,
    service_id  UUID        REFERENCES federated_service (id) ON DELETE CASCADE,
    description TEXT        NOT NULL DEFAULT '',
    is_builtin  BOOLEAN     NOT NULL DEFAULT false,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

INSERT INTO role_types (id, slug, service_id, description, is_builtin) VALUES
    ('00000000-0000-7000-8000-000000000001', 'admin',  NULL, 'Full administrative access across tenant resources', true),
    ('00000000-0000-7000-8000-000000000002', 'editor', NULL, 'Read and modify access across tenant resources', true),
    ('00000000-0000-7000-8000-000000000003', 'viewer', NULL, 'Read-only access across tenant resources', true);

ALTER TABLE roles
    ADD COLUMN is_system BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE role_role_types (
    role_id      UUID        NOT NULL REFERENCES roles (id) ON DELETE CASCADE,
    role_type_id UUID        NOT NULL REFERENCES role_types (id) ON DELETE RESTRICT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (role_id, role_type_id)
);

CREATE INDEX idx_role_role_types_type_id
    ON role_role_types (role_type_id, role_id);

CREATE TABLE role_type_mappings (
    id                   UUID        PRIMARY KEY,
    service_id           UUID        NOT NULL REFERENCES federated_service (id) ON DELETE CASCADE,
    revision             TEXT        NOT NULL,
    object_resource_type TEXT        NOT NULL,
    role_type_id         UUID        NOT NULL REFERENCES role_types (id) ON DELETE RESTRICT,
    relation             TEXT        NOT NULL,
    CONSTRAINT uq_role_type_mappings_owner_rule UNIQUE (object_resource_type, role_type_id, relation)
);

CREATE INDEX idx_role_type_mappings_service_type
    ON role_type_mappings (service_id, object_resource_type);

CREATE TABLE authorization_resources (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY,
    tenant      TEXT        NOT NULL DEFAULT '',
    service     TEXT        NOT NULL,
    object_type TEXT        NOT NULL,
    object_id   TEXT        NOT NULL,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (service, object_type, object_id, tenant)
);

CREATE INDEX idx_authorization_resources_service_seq
    ON authorization_resources (service, tenant, seq_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authorization_resources_service_seq;
DROP TABLE IF EXISTS authorization_resources;

DROP INDEX IF EXISTS idx_role_type_mappings_service_type;
DROP TABLE IF EXISTS role_type_mappings;

DROP INDEX IF EXISTS idx_role_role_types_type_id;
DROP TABLE IF EXISTS role_role_types;

ALTER TABLE roles
    DROP COLUMN IF EXISTS is_system;

DROP TABLE IF EXISTS role_types;
-- +goose StatementEnd
```

## Cross-Cutting Considerations

- **Security**: Reserved container and core types (`tenant`, `user`, `group`, `role`, `service`) are rejected in `backfill`. Single-service ownership on `role_type_mappings.object_resource_type` (enforced by `ValidateCrossFileBackfillOwnership` and `SeedAll`/`VerifyBackfillOwnership`) plus `service` in `authorization_resources` PK prevent one federated service from backfilling or deleting resources owned by another service, including unscoped shared types like `generic-asset`. System roles (`is_system = true`) cannot be deleted, renamed, or shadowed by custom roles via `/api/v1/roles/{role_id}`.
- **Performance & Scalability**: `EnsureSystemRoles` uses conflict-free upserts during worker `CREATED` processing while `GET /api/v1/roles` stays read-only; `worker.Processor` executes one indexed join across `roles -> role_role_types -> role_types -> role_type_mappings`; `worker.Processor` caps expanded work rows at 10,000 tuples and applies `<= 100`-tuple chunks with per-chunk Postgres mirroring; `cmd/backfill.go` streams via `seq_id` keyset pagination (`idx_authorization_resources_service_seq` / `idx_authorization_resources_service_only_seq`).
- **Observability**: Extend worker and listener Prometheus metrics in `internal/metrics` with resource-event counters (`created`, `deleted`, `created_unmapped_skipped`) and chunked OpenFGA write observations.

## Risks / Trade-offs

- **[Risk] Removing a relation from `backfill` in a later `rules.yaml` revision leaves previously materialized tuples** -> **Mitigation**: Document that `cmd/backfill.go` adds current mappings idempotently; pruning obsolete relations from historical resources can be added via a `--prune` mode later.
- **[Risk] Mid-batch failure on chunk k of N in `worker.Processor`** -> **Mitigation**: Each committed `<= 100`-tuple OpenFGA chunk is mirrored into PostgreSQL (`MirrorResourceChunk`) before sending the next chunk, and OpenFGA `Write` uses `ON_DUPLICATE_WRITES_IGNORE` / `ON_MISSING_DELETES_IGNORE`.
- **[Risk] Unscoped object IDs colliding across tenants in OpenFGA's single tuple space** -> **Mitigation**: OpenFGA stores `(subject, relation, object)` without a tenant partition key; services must emit globally unique object IDs (such as UUIDs) for tenant-scoped resources.
- **[Risk] Accepted async races across separate work rows** -> **Accepted in Phase 2 (known limitation)**:
  1. **Replay after a delete**: `cmd/backfill.go` reads `svc-x/doc:7` before the service emits `DELETED`. If `DELETED` processes first, the replayed `CREATED` writes role grants back and re-inserts the `authorization_resources` row.
  2. **Retried `CREATED` after `DELETED`**: A live `CREATED` retried after its `DELETED` was already processed similarly re-adds role grants and re-inserts the resource row.
  3. **Retried `WRITE` after `DELETED`**: A concurrent or retried `WRITE` processed after `DELETED` survives cleanup because `DELETED` drained OpenFGA before that write landed.
- **[Risk] Backfilled and manual role grants share `authorization_tuples` without a provenance column** -> **Mitigation**: Documented in `spec.md`; the alternative parent-tenant (`from tenant`) model is tracked in GitHub issue #179.
- **[Risk] Out-of-order `CREATED` and `DELETED` events in one envelope or batch** -> **Mitigation**: Intra-envelope events fold in order per object in `Processor.buildTuplePlan`, and `Worker.processBatch` sorts claimed rows by `EventTime`.

## Migration Plan

1. Run `authorization-service migrate` to apply `00005_resource_event_backfiller.sql`.
2. Deploy updated `serve`, `listen`, and `worker` binaries.
3. Onboard `backfill` sections in service `rules.yaml` files (`authz validate` in CI, `seed` on deploy).
4. Run `authorization-service backfill --service <slug>` for services with tracked resources in `authorization_resources`.
