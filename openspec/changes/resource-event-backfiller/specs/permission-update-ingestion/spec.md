# Spec Delta

## ADDED Requirements

### Requirement: Resource Lifecycle Event Ingestion and Validation
The ingestion validator (`listen` over Kafka and gRPC) SHALL accept `PermissionUpdateEnvelope` messages containing `operations`, `resource_events` (`CREATED` or `DELETED`), or both, requiring at least one total entry and valid `"type:id"` syntax on each `object`.

#### Scenario: Ingesting a valid resource created or deleted event
- **WHEN** a registered service `svc-x` submits a `PermissionUpdateEnvelope` with `tenant = "300"` and a `CREATED` or `DELETED` `ResourceLifecycleEvent` for `svc-x/contract:1` (and empty `operations`)
- **THEN** `listen` validates and persists the envelope into `permission_update_work` in status `received`

#### Scenario: Combining resource lifecycle events and direct permission operations in one envelope
- **WHEN** a registered service `svc-x` submits a `PermissionUpdateEnvelope` containing both a `CREATED` `ResourceLifecycleEvent` for `svc-x/contract:1` and a `PermissionOperation` grant for `user:x`
- **THEN** `listen` validates and persists the envelope atomically into `permission_update_work`

#### Scenario: Rejecting malformed resource lifecycle events
- **WHEN** a producer submits an envelope with both `operations` and `resource_events` empty, an unspecified `ResourceEventOp`, or a malformed `object` string
- **THEN** `listen` rejects the envelope as a permanent validation failure without persisting a work row

### Requirement: Scoped Namespace Isolation on Ingested Objects
The ingestion validator SHALL reject any `PermissionOperation` or `ResourceLifecycleEvent` whose scoped `object` type (`<namespace>/<type>` or `<tenant>/<namespace>/<type>`) has a `<namespace>` different from `envelope.service`.

#### Scenario: Rejecting cross-service object writes or resource events
- **WHEN** service `svc-x` submits an operation or resource event targeting `billing/invoice:1`
- **THEN** `listen` rejects the envelope as a permanent validation failure (`InvalidArgument` over gRPC)
