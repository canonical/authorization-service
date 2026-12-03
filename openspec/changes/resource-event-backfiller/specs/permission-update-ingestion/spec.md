# Spec Delta

## ADDED Requirements

### Requirement: Resource Lifecycle Event Ingestion and Validation
The ingestion validator (`listen` over Kafka and gRPC) SHALL accept `PermissionUpdateEnvelope` messages containing `operations`, `resource_events` (`CREATED` or `DELETED`), or both, requiring at least one total entry, valid `"type:id"` syntax on `object` and optional `actor` (`"user:<id>"`), and non-empty `tenant` when multitenancy is enabled for `resource_events`.

#### Scenario: Ingesting a valid resource created or deleted event
- **WHEN** a registered service `svc-x` submits a `PermissionUpdateEnvelope` with `tenant = "300"` and a `CREATED` or `DELETED` `ResourceLifecycleEvent` for `svc-x/contract:1` (and empty `operations`)
- **THEN** `listen` validates and persists the envelope into `permission_update_work` in status `received`

#### Scenario: Rejecting malformed resource lifecycle events
- **WHEN** a producer submits an envelope with both `operations` and `resource_events` empty, an unspecified `ResourceEventOp`, a malformed `object` or non-user `actor`, or an empty `tenant` on `resource_events` while multitenancy is enabled
- **THEN** `listen` rejects the envelope as a permanent validation failure without persisting a work row

### Requirement: Scoped Namespace Isolation on Ingested Objects
The ingestion validator SHALL reject any `PermissionOperation` or `ResourceLifecycleEvent` whose scoped `object` type (`<namespace>/<type>` or `<tenant>/<namespace>/<type>`) has a `<namespace>` different from `envelope.service`.

#### Scenario: Rejecting cross-service object writes or resource events
- **WHEN** service `svc-x` submits an operation or resource event targeting `billing/invoice:1`
- **THEN** `listen` rejects the envelope as a permanent validation failure (`InvalidArgument` over gRPC)
