# Design

## Context

Phase 1 (`rebac-management-api`) establishes the `roles`, `user_roles`, and normalized `authorization_tuples` tables (`migrations/00004_rebac_management_schema.sql`), `PermissionUpdateEnvelope.tenant`, `ModelInspector`, and the domain ReBAC management API on `serve`.

Today, `RuleSeeder` (`internal/service/rules/seeder.go`) parses `authz/model/services/*/rules.yaml` (`SeedFile`) and atomically replaces `authorization_rule` rows when `revision` advances, while `authz validate` cross-checks route tuples against the compiled OpenFGA model offline. Meanwhile, `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) carries only low-level `PermissionOperation` tuples, and `openFGAApplier.ApplyTuples` (`internal/service/worker/applier.go`) sends all writes and deletes in one unchunked `ClientWriteRequest` (which OpenFGA caps at 100 tuples).

See `proposal.md` for motivation and `specs/` for behavioral requirements.

## Goals / Non-Goals

**Goals:**
- Extend `SeedFile` (`rules.yaml`), `ValidateSeedFile`, `authz validate`, and `RuleSeeder` with an optional `backfill` section mapping service resource types to `actor_permission` and standard tenant roles (`admin`, `editor`, `viewer`).
- Add `ResourceLifecycleEvent` (`CREATED`, `DELETED`) to `PermissionUpdateEnvelope` and enforce scoped namespace isolation in `listen/validator.go`.
- Seed `system_role_templates` (`admin`, `editor`, `viewer`) and lazily materialize protected per-tenant `roles` rows (`is_system = true`) via `EnsureSystemRoles`.
- Expand `CREATED` and `DELETED` events inside `worker.Processor`, maintain `authorization_resources`, and chunk OpenFGA `Write` requests at `<= 100` tuples.
- Provide `cmd/backfill.go` (`authorization-service backfill --service <slug>`) to replay mappings across `authorization_resources` via `permission_update_work`.

**Non-Goals:**
- Supporting custom-role auto-assignment rules edited by tenants via `/api/v1/roles`.
- Running historical resource backfills synchronously inside `authorization-service seed`.

## Architecture & Data Flow

```mermaid
flowchart TD
    subgraph Seed["Offline Validation & Seeding (cmd/seed, cmd/authz)"]
        YAML["services/<slug>/rules.yaml (rules + backfill)"]
        VAL["seed validate + authz validate"]
        SEEDER["RuleSeeder (revision-gated tx)"]
    end

    subgraph Ingest["cmd/listen (Kafka + gRPC)"]
        ENV["PermissionUpdateEnvelope (tenant + resource_events)"]
        LVAL["listen.Validator (namespace check)"]
    end

    subgraph Worker["cmd/worker (Processor + Backfiller)"]
        PROC["worker.Processor"]
        ENS["EnsureSystemRoles (admin, editor, viewer)"]
        APP["openFGAApplier (chunked <= 100 tuples)"]
    end

    subgraph CLI["Operator Replay (cmd/backfill.go)"]
        BCLI["authorization-service backfill --service <slug>"]
    end

    subgraph Stores["PostgreSQL & OpenFGA"]
        BMAP[("authorization_backfill_mapping + _role")]
        ROLES[("system_role_templates + roles (is_system)")]
        RES[("authorization_resources")]
        QUEUE[("permission_update_work")]
        TUPLES[("authorization_tuples")]
        FGA["OpenFGA (Write)"]
    end

    YAML --> VAL
    YAML --> SEEDER --> BMAP
    ENV --> LVAL --> QUEUE
    BCLI -->|"Read live resources"| RES
    BCLI -->|"Enqueue chunked CREATED rows"| QUEUE
    QUEUE -->|"ClaimBatch"| PROC
    PROC --> ENS --> ROLES
    PROC -->|"Lookup service mapping"| BMAP
    PROC -->|"Chunked ApplyTuples"| APP --> FGA
    PROC -->|"RecordProcessed"| TUPLES
    PROC -->|"Upsert CREATED / Delete DELETED"| RES
```

## Decisions

### Decision 1: Static Federation `backfill` Block in `rules.yaml` (Model 1, Option 1A)
- **Choice**: Add an optional `backfill` slice to `rules.SeedFile` (`internal/model/rules/seed.go`, supporting both `snake_case` and `camelCase` keys like `SeedTuple`):
  ```yaml
  backfill:
    - object_resource_type: svc-x/contract
      actor_permission: can_delete
      role_permissions:
        admin:  can_delete
        editor: can_edit
        viewer: can_view
  ```
  - `ValidateSeedFile` verifies unique `object_resource_type` aligned with `f.Service`, at least one target (`actor_permission` or `role_permissions`), and `role_permissions` keys strictly in `{"admin", "editor", "viewer"}`.
  - `authz validate` verifies `object_resource_type` exists in the compiled OpenFGA model, `actor_permission` allows direct `[user]`, and each `role_permissions` value allows `[role#assignee]`.
  - `RuleSeeder` replaces `authorization_backfill_mapping` and `authorization_backfill_role_mapping` in the same revision-gated transaction as `ReplaceServiceRules`.
- **Rationale**: Keeps route enforcement and resource backfill rules co-versioned per service, fully checked offline in CI before merge, and free of runtime rule-engine state.
- **Alternatives Considered**:
  - *Model 2 — Tenant-customizable auto-assignment rules on custom roles*: Rejected because editing or adding a custom role rule in a tenant with tens of thousands of resources triggers large asynchronous re-materialization storms, complicates revocation semantics, and cannot be validated offline at PR time. Custom roles instead receive explicit resource grants via Phase 1's management API.
  - *Option 1B — Separate `backfill.yaml` per service*: Rejected because splitting a service's authorization declaration across two versioned YAML files risks revision skew between route checks and backfilled tuples.

### Decision 2: `system_role_templates` and Idempotent Per-Tenant `EnsureSystemRoles`
- **Choice**:
  - Seed `system_role_templates` (`admin`, `editor`, `viewer`) in SQL migration `00005` and add `is_system BOOLEAN NOT NULL DEFAULT false` to `roles`.
  - Implement `EnsureSystemRoles(ctx, tenant)` (`INSERT INTO roles (id, tenant, name, description, is_system) ... ON CONFLICT (tenant, name) WHERE deleted_at IS NULL DO NOTHING`) and invoke it on `GET /api/v1/roles` and at the start of `CREATED` resource-event processing in `worker.Processor` (plus during `seed` for `tenant = ""` when `MultitenancyEnabled=false`).
  - Update `RebacManagementService` (`UpsertRole` and `DeleteRole`) to return `FailedPrecondition` (`400`) if a caller attempts to delete a role with `is_system = true` or change its `name`.
- **Rationale**: Tenants arrive dynamically at runtime and require distinct role UUIDs (`role:<uuid>#assignee`) to prevent cross-tenant leakage in OpenFGA; idempotent lazy provisioning handles new tenants, brownfield tenants, and out-of-order events uniformly.
- **Alternatives Considered**:
  - *Seeding per-tenant `roles` rows only during `app seed`*: Rejected because future tenants do not exist when `seed` runs at deployment time.

### Decision 3: Additive `ResourceLifecycleEvent` in `messages.proto` & Namespace Validation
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
      string object = 2;          // "type:id" e.g. "svc-x/contract:1"
      optional string actor = 3;  // optional "user:<id>" creator on CREATED
    }
    ```
    Add `repeated ResourceLifecycleEvent resource_events = 10;` to `PermissionUpdateEnvelope`.
  - Update `listen.Validator` (`internal/service/listen/validator.go`) to require `len(operations) + len(resource_events) > 0`, validate `object` (`"type:id"`), optional `actor` (`"user:<id>"`), non-empty `tenant` on `resource_events` when `multitenancyEnabled=true`, and enforce that any 2-segment (`<ns>/<type>`) or 3-segment (`<tenant>/<ns>/<type>`) scoped `object` has `<ns> == env.service`.
- **Rationale**: Reuses `IngestPermissionUpdate` over gRPC, `permissions.<slug>` Kafka topics, and `permission_update_work` without introducing a second queue or breaking existing producers.
- **Alternatives Considered**:
  - *Separate Kafka topic and work table for resource events*: Rejected because ordering `CREATED` / `DELETED` events alongside direct `PermissionOperation` updates for the same service stays simpler in one queue.

### Decision 4: `worker.Processor` Backfill Expansion, `authorization_resources`, and `<= 100` Chunking
- **Choice**:
  - For each `CREATED` event in a claimed work row:
    1. Look up `(env.service, object_type)` in `authorization_backfill_mapping` (if missing -> permanent `unmapped_resource_type` failure).
    2. Call `EnsureSystemRoles(ctx, row.Tenant)` and fetch `(name -> role.id)` for `row.Tenant`.
    3. Emit `(actor, actor_permission, object)` when both `actor` and `actor_permission` are non-empty, plus `(role:<id>#assignee, permission, object)` for each mapped standard role, attaching `tenant_match` via Phase 1's `ModelInspector` where declared.
    4. Record the live resource `(row.Tenant, row.Service, object_type, object_id, actor)` in `authorization_resources` during `RecordProcessed`.
  - For each `DELETED` event:
    1. Query `authorization_tuples` for all rows matching `(tenant = row.Tenant, object = event.Object)`.
    2. Emit OpenFGA deletes for every matched tuple (creator, system roles, custom roles, and direct user grants) and remove matching rows from `authorization_tuples` and `authorization_resources` in `RecordProcessed`.
  - Update `openFGAApplier.ApplyTuples` (`internal/service/worker/applier.go`) to slice combined writes + deletes into sequential chunks of at most 100 items per `fga.Write` call (relying on `ON_DUPLICATE_WRITES_IGNORE` and `ON_MISSING_DELETES_IGNORE` for retry safety across partial chunk failures).
- **Rationale**: Keeps all tuple state in `authorization_tuples` and OpenFGA synchronized, cleans up manual UI grants automatically on resource deletion, and respects OpenFGA's hard 100-tuple write limit.
- **Alternatives Considered**:
  - *Putting expansion logic in `worker.Reaper`*: Rejected because `Reaper` only resets stuck `'processing'` rows; `Processor` owns envelope decoding and OpenFGA/DB application.

### Decision 5: Operator Replay CLI (`authorization-service backfill`)
- **Choice**: Add `cmd/backfill.go` (`authorization-service backfill --service <slug> [--tenant <tenant>] [--batch-size 25]`) loading `ComponentPostgres` and `ComponentLogging`. It streams matching rows from `authorization_resources` ordered by `(tenant, seq_id)` and inserts chunked `PermissionUpdateEnvelope` rows (`CREATED` events with deterministic idempotency keys incorporating mapping revision and batch cursor) into `permission_update_work`.
- **Rationale**: Decouples fast startup `seed` execution from potentially large historical re-backfills while reusing the worker pool, retry backoff, and metrics.
- **Alternatives Considered**:
  - *Writing directly to OpenFGA from the CLI*: Rejected because enqueueing into `permission_update_work` gets worker concurrency, retries, and `authorization_tuples` bookkeeping for free.

## Database Schema Modifications

New migration `migrations/00005_resource_event_backfiller.sql` (applied after `00004_rebac_management_schema.sql`):

```sql
-- +goose Up
-- +goose StatementBegin
CREATE TABLE system_role_templates (
    name        TEXT PRIMARY KEY,
    description TEXT NOT NULL
);

INSERT INTO system_role_templates (name, description) VALUES
    ('admin',  'Full administrative access across tenant resources'),
    ('editor', 'Read and modify access across tenant resources'),
    ('viewer', 'Read-only access across tenant resources');

ALTER TABLE roles
    ADD COLUMN is_system BOOLEAN NOT NULL DEFAULT false;

CREATE TABLE authorization_backfill_mapping (
    id                   UUID PRIMARY KEY,
    service_id           UUID NOT NULL REFERENCES federated_service (id) ON DELETE CASCADE,
    revision             TEXT NOT NULL,
    object_resource_type TEXT NOT NULL,
    actor_permission     TEXT,
    CONSTRAINT uq_backfill_mapping_service_type UNIQUE (service_id, object_resource_type)
);

CREATE TABLE authorization_backfill_role_mapping (
    id         UUID PRIMARY KEY,
    mapping_id UUID NOT NULL REFERENCES authorization_backfill_mapping (id) ON DELETE CASCADE,
    role_name  TEXT NOT NULL REFERENCES system_role_templates (name),
    permission TEXT NOT NULL,
    CONSTRAINT uq_backfill_role_mapping UNIQUE (mapping_id, role_name)
);

CREATE INDEX idx_backfill_role_mapping_mapping_id
    ON authorization_backfill_role_mapping (mapping_id);

CREATE TABLE authorization_resources (
    seq_id      BIGINT      GENERATED ALWAYS AS IDENTITY UNIQUE,
    tenant      TEXT        NOT NULL DEFAULT '',
    service     TEXT        NOT NULL,
    object_type TEXT        NOT NULL,
    object_id   TEXT        NOT NULL,
    actor       TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant, object_type, object_id)
);

CREATE INDEX idx_authorization_resources_service_seq
    ON authorization_resources (service, tenant, seq_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_authorization_resources_service_seq;
DROP TABLE IF EXISTS authorization_resources;

DROP INDEX IF EXISTS idx_backfill_role_mapping_mapping_id;
DROP TABLE IF EXISTS authorization_backfill_role_mapping;
DROP TABLE IF EXISTS authorization_backfill_mapping;

ALTER TABLE roles
    DROP COLUMN IF EXISTS is_system;

DROP TABLE IF EXISTS system_role_templates;
-- +goose StatementEnd
```

## Cross-Cutting Considerations

- **Security**: `listen.Validator` prevents cross-service namespace spoofing (`svc-x` cannot emit events for `billing/*`), and `Processor` resolves backfill mappings strictly by `(row.Service, object_type)`. System roles (`is_system = true`) cannot be deleted or renamed by tenant admins.
- **Performance & Scalability**: `EnsureSystemRoles` uses indexed conflict-free upserts; `openFGAApplier` bounds each OpenFGA `Write` at `<= 100` tuples; `cmd/backfill.go` streams via `seq_id` keyset pagination (`idx_authorization_resources_service_seq`).
- **Observability**: Extend worker and listener Prometheus metrics in `internal/metrics` with resource-event counters (`created`, `deleted`) and chunked OpenFGA write observations.

## Risks / Trade-offs

- **[Risk] Removing a role from `backfill` in a later `rules.yaml` revision leaves previously materialized tuples** -> **Mitigation**: Document that `cmd/backfill.go` adds/updates current mappings idempotently; removing obsolete relations across historical resources can be extended with a `--prune` mode if needed later.
- **[Risk] Mid-batch failure on chunk 2 of N in `openFGAApplier`** -> **Mitigation**: OpenFGA `Write` uses `ON_DUPLICATE_WRITES_IGNORE` and `ON_MISSING_DELETES_IGNORE`, so worker retry safely re-applies chunk 1 as a no-op and completes remaining chunks.
- **[Risk] Out-of-order `CREATED` and `DELETED` events from upstream producers** -> **Mitigation**: `Worker.processBatch` already sorts claimed rows by `EventTime` (`internal/service/worker/worker.go`), preserving producer event order within a batch.

## Migration Plan

1. Run `authorization-service migrate` to apply `00005_resource_event_backfiller.sql`.
2. Deploy updated `listen`, `worker`, and `serve` binaries.
3. Onboard `backfill` sections in service `rules.yaml` files (`authz validate` in CI, `seed` on deploy).
4. Run `authorization-service backfill --service <slug>` for brownfield services that already tracked resources.
