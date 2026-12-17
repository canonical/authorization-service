# Proposal

## Why

Federated services create and delete tenant resources at runtime, and standard tenant roles (`admin`, `editor`, `viewer`) need automatic permissions on every new resource without coupling leaf services to internal role UUIDs. Modeling platform `role_types` with a many-to-many `role_role_types` link supports role-only backfilling now while preparing for GCP-IAM-style custom role composition later.

## What Changes

- Introduce first-class `role_types` (`admin`, `editor`, `viewer`) and a `role_role_types` junction table linking tenant `roles` to one or more `role_types`.
- Expose read-only `GET /api/v1/role-types` and `GET /api/v1/role-types/{slug}` discovery endpoints on `serve`, plus `is_system` and `role_types` metadata on role responses.
- Support an optional `backfill` block in federated `rules.yaml` files mapping each `object_resource_type` to `role_types` relation lists (`admin`, `editor`, `viewer`), validated offline for single-service ownership and `role#assignee` compatibility, and seeded atomically into `role_type_mappings`.
- Extend `PermissionUpdateEnvelope` (`api/proto/v1/messages.proto`) with additive `ResourceLifecycleEvent` (`CREATED` and `DELETED`) entries (`op`, `object`) without `actor`, single-user, or group backfilling.
- Materialize protected per-tenant system roles (`is_system = true`) idempotently during worker `CREATED` processing while keeping `GET /api/v1/roles` read-only.
- Expand `CREATED` events in `worker.Processor` across `roles -> role_role_types -> role_types -> role_type_mappings` into OpenFGA (without `tenant_match`) and `authorization_tuples`, track resources in `authorization_resources`, purge all object-side tuples on `DELETED`, and chunk OpenFGA writes at `<= 100` tuples.
- Add `authorization-service backfill --service <slug>` to enqueue chunked backfill work for tracked resources in `authorization_resources`.

## Capabilities

### New Capabilities
- `resource-event-backfiller`: First-class `role_types`, `role_role_types` composition, read-only role-type catalog endpoints, resource lifecycle expansion for roles only, live resource catalog tracking, and CLI backfill replay.

### Modified Capabilities
- `authz-model-and-rules-validation`: Offline syntax, single-service type ownership, `role_types` validation, and `role#assignee` OpenFGA cross-validation for `backfill` blocks in `rules.yaml`.
- `permission-update-ingestion`: Ingestion and service-namespace validation of `ResourceLifecycleEvent` (`op`, `object`) alongside `PermissionOperation` entries in `PermissionUpdateEnvelope`.

## Impact

- **Affected packages**: `api/proto/v1`, `api/v1`, `openapi`, `migrations`, `cmd`, `config`, `internal/model/rules`, `internal/model/permissions`, `internal/repository`, `internal/service/rules`, `internal/service/listen`, `internal/service/management`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Optional `backfill` YAML blocks, read-only `/api/v1/role-types` routes, and additive protobuf fields preserve compatibility with existing `rules.yaml` files and ingestion producers.

## Non-goals

- Backfilling single-user (`actor`) or group permissions on `CREATED` events (use `PermissionOperation` instead).
- Exposing REST or gRPC write APIs for `role_types`, `role_type_mappings`, or `role_role_types` composition.
- Allowing two federated services to own backfill mappings for the same `object_resource_type`.

## Success Metrics

- 100% of unit, CLI validation, and testcontainers integration tests pass with `-race`.
- `CREATED` events materialize `(role:<uuid>#assignee, <relation>, <object>)` tuples across OpenFGA and `authorization_tuples`, and `DELETED` events leave zero orphan tuples.
- Batches exceeding 100 expanded tuples succeed via chunked idempotent OpenFGA writes.
