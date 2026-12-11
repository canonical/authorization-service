# permission-update-ingestion Specification

## Purpose

Defines the permission-update ingestion modes (`platform`, `standalone`, and `hybrid`) for the listener component, enabling federated services to publish permission updates via Kafka topics, push them directly over an Ory Hydra JWT-authenticated gRPC endpoint, or operate both transports concurrently while preserving durable, idempotent persistence into the PostgreSQL work queue.

## Requirements

### Requirement: Configurable Listener Operating Modes
The `listen` command SHALL support three configurable operating modes—`platform`, `standalone`, and `hybrid`—defaulting to `platform` for backward compatibility.

#### Scenario: Running listener in default platform mode
- **WHEN** the `listen` command starts with no mode explicitly configured or with mode set to `platform`
- **THEN** the listener ensures federated Kafka topics exist (unless disabled via flag), starts the Kafka consumer and stats poller, and does not start the gRPC ingestion server

#### Scenario: Running listener in standalone mode
- **WHEN** the `listen` command starts with mode set to `standalone`
- **THEN** the listener starts the gRPC permission-update ingestion server and does not connect to Kafka, create Kafka topics, or poll Kafka statistics

#### Scenario: Running listener in hybrid mode
- **WHEN** the `listen` command starts with mode set to `hybrid`
- **THEN** the listener starts both the Kafka consumer pipeline and the gRPC permission-update ingestion server concurrently

### Requirement: Direct gRPC Permission Update Ingestion
The listener gRPC server SHALL expose a `PermissionIngestionService/IngestPermissionUpdate` RPC that validates incoming `PermissionUpdateEnvelope` messages against the federated service registry and durably persists them to the work queue.

#### Scenario: Ingesting a valid permission update over gRPC
- **WHEN** an authenticated caller invokes `IngestPermissionUpdate` with a well-formed `PermissionUpdateEnvelope` whose `service` is registered in the federated service registry
- **THEN** the listener persists the envelope in status `received` and returns `OK`

#### Scenario: Duplicate permission update over gRPC
- **WHEN** an authenticated caller invokes `IngestPermissionUpdate` with a `(service, idempotency_key)` pair that has already been ingested
- **THEN** the listener treats the request as an idempotent no-op without inserting a second row and returns `OK`

#### Scenario: Rejecting an unknown federated service over gRPC
- **WHEN** an authenticated caller invokes `IngestPermissionUpdate` with a `service` slug that is not registered in the federated service registry
- **THEN** the listener rejects the request with gRPC status `InvalidArgument` and does not persist the envelope

#### Scenario: Rejecting a malformed envelope over gRPC
- **WHEN** an authenticated caller invokes `IngestPermissionUpdate` with an empty `idempotency_key`, empty `operations`, or invalid tuple syntax
- **THEN** the listener rejects the request with gRPC status `InvalidArgument` and does not persist the envelope

### Requirement: Ory Hydra JWT Authentication for gRPC Ingestion
The listener gRPC ingestion endpoint SHALL authenticate incoming requests by verifying the Bearer JWT in the `authorization` metadata against the configured JWKS endpoint.

#### Scenario: Valid Bearer JWT provided
- **WHEN** a caller invokes `IngestPermissionUpdate` with an `authorization: Bearer <jwt>` metadata header signed by a key in the configured JWKS endpoint
- **THEN** authentication succeeds and the envelope is processed for ingestion

#### Scenario: Missing or non-Bearer authorization metadata
- **WHEN** a caller invokes `IngestPermissionUpdate` without an `authorization` metadata header or without a `Bearer ` token prefix
- **THEN** the listener rejects the request with gRPC status `Unauthenticated`

#### Scenario: Invalid or expired Bearer JWT
- **WHEN** a caller invokes `IngestPermissionUpdate` with a Bearer token whose signature verification fails or that is expired
- **THEN** the listener rejects the request with gRPC status `Unauthenticated`

### Requirement: Tenant Propagation in Permission Update Envelopes
`PermissionUpdateEnvelope` SHALL carry an optional `tenant` identifier (defaulting to `""` when unset) inside the queued `permission_update_work` payload from ingestion through worker execution without adding tenant columns to `permission_update_work`.

#### Scenario: Enqueueing an envelope with a tenant identifier
- **WHEN** `serve` or `listen` persists a `PermissionUpdateEnvelope` carrying `tenant = "300"`
- **THEN** `permission_update_work` stores the serialized envelope in `payload` without schema changes and supplies `tenant = "300"` when the worker decodes the claimed row

#### Scenario: Enqueueing a legacy envelope without a tenant field
- **WHEN** `listen` persists a `PermissionUpdateEnvelope` that omits `tenant`
- **THEN** ingestion succeeds and the worker decodes `tenant = ""` without breaking existing producers

### Requirement: Normalized Tuple Projection and Role Assignment Bookkeeping
When recording a processed work row, the worker SHALL persist `tenant` and generated subject/object parts in `authorization_tuples` and SHALL synchronize user and group `role` `assignee` operations with `user_roles (user_id, role_id)` and `group_roles (group_id, role_id)` in one transaction.

#### Scenario: Mirroring resource permission writes and deletes with decomposed columns
- **WHEN** the worker records a processed write or delete for `(role:<uuid>#assignee, can_edit, svc-x/contract:1)` under `tenant = "300"`
- **THEN** `authorization_tuples` upserts the row with `tenant = "300"` and generated `subject_type`, `subject_id`, `object_type`, and `object_id` columns (or deletes matching `(tenant, subject, user_set_subject_relation, relation, object)`)

#### Scenario: Synchronizing user_roles on user role assignment changes
- **WHEN** the worker records a processed write or delete for `(user:u1, assignee, role:<uuid>)` where `<uuid>` matches a row in `roles`
- **THEN** the bookkeeping transaction idempotently inserts into or deletes from `user_roles (user_id, role_id)` in lockstep with the authorization engine state

#### Scenario: Synchronizing group_roles on group role assignment changes
- **WHEN** the worker records a processed write or delete for `(group:<gid>#member, assignee, role:<uuid>)` where `<uuid>` matches a row in `roles`
- **THEN** the bookkeeping transaction idempotently inserts into or deletes from `group_roles (group_id, role_id)` in lockstep with the authorization engine state while never storing `user -> group` memberships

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
