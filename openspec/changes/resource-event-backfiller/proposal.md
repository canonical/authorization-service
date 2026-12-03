# Proposal

## Why

Federated services create and delete tenant resources at runtime, and standard tenant roles (`admin`, `editor`, `viewer`) plus the creating actor need automatic permissions on every resource without coupling leaf services to internal role identifiers. Building Phase 2 on top of `rebac-management-api` lets services emit high-level resource events that the worker expands across database projections and OpenFGA.

## What Changes

- Support an optional `backfill` section in federated `rules.yaml` files mapping resource types to `actor_permission` and standard tenant roles (`admin`, `editor`, `viewer`), validated offline by `seed validate` and `authz validate` and seeded atomically by `seed`.
- Extend `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) with additive `ResourceLifecycleEvent` (`CREATED` and `DELETED`) entries and enforce service-namespace ownership during ingestion.
- Provision system-managed standard roles (`admin`, `editor`, `viewer`, `is_system = true`) per tenant idempotently on role listing and worker processing, and protect system roles from rename or deletion via `/api/v1/roles/{role_id}`.
- Expand `CREATED` events in `worker.Processor` into creator and standard-role permissions, track live resources in `authorization_resources`, purge all permissions on `DELETED` events, and chunk OpenFGA writes into batches of at most 100 tuples.
- Add `authorization-service backfill --service <slug>` to enqueue chunked backfill work rows for existing resources when a service updates its `backfill` rules.

## Non-goals

- Tenant-defined custom role auto-assignment rules (Model 2; custom roles receive explicit resource grants only).
- Automatic historical backfill execution inside `authorization-service seed`.
- Cross-service tuple writes outside a federated service's own resource namespace.

## Capabilities

### New Capabilities
- `resource-event-backfiller`: System role provisioning, resource lifecycle expansion (`CREATED` and `DELETED`) in the worker, live resource catalog tracking, and CLI backfill replay.

### Modified Capabilities
- `authz-model-and-rules-validation`: Offline syntax, standard-role allowlist, namespace, and OpenFGA model cross-validation for optional `backfill` mappings in `rules.yaml`.
- `permission-update-ingestion`: Ingestion and service-namespace validation of `ResourceLifecycleEvent` items alongside tuple operations in `PermissionUpdateEnvelope`.

## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `migrations`, `cmd`, `config`, `internal/model/rules`, `internal/model/permissions`, `internal/repository`, `internal/service/rules`, `internal/service/listen`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Optional `backfill` YAML blocks and additive protobuf fields preserve compatibility with existing `rules.yaml` files and ingestion producers.

## Success Metrics

- 100% of unit, CLI validation, and testcontainers integration tests pass with race detection enabled.
- `CREATED` events populate both OpenFGA and `authorization_tuples` for the actor and tenant `admin`, `editor`, and `viewer` roles, and `DELETED` events leave zero orphan tuples.
- Batches exceeding 100 expanded tuples succeed via chunked idempotent OpenFGA writes.
