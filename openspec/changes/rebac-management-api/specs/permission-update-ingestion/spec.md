# Spec Delta

## ADDED Requirements

### Requirement: Tenant Propagation in Permission Update Envelopes
`PermissionUpdateEnvelope` and the `permission_update_work` queue SHALL preserve an optional `tenant` identifier (defaulting to `""` when unset) from ingestion through asynchronous worker execution.

#### Scenario: Enqueueing an envelope with a tenant identifier
- **WHEN** `serve` or `listen` persists a `PermissionUpdateEnvelope` carrying `tenant = "300"`
- **THEN** `permission_update_work` stores `tenant = "300"` alongside the row and supplies `tenant = "300"` to the worker when the row is claimed

#### Scenario: Enqueueing a legacy envelope without a tenant field
- **WHEN** `listen` persists a `PermissionUpdateEnvelope` that omits `tenant`
- **THEN** ingestion succeeds with `tenant = ""` without breaking existing producers

### Requirement: Model-Aware Tenant Condition Attachment
When multitenancy is enabled, the worker SHALL attach `tenant_match` (`{"tenant": "<envelope.tenant>"}`) only to write operations whose target `(object_type, relation, subject_type)` declares `tenant_match` in the active authorization model, and SHALL omit conditions on relations that do not declare `tenant_match`.

#### Scenario: Attaching tenant_match on conditioned relations
- **WHEN** multitenancy is enabled and the worker processes a write for `user:u1` `assignee` `role:<uuid>` with `tenant = "300"`
- **THEN** the worker writes the tuple to the authorization engine with `Condition{Name: "tenant_match", Context: {"tenant": "300"}}`

#### Scenario: Omitting tenant_match on unconditioned resource relations
- **WHEN** multitenancy is enabled and the worker processes a write for `user:u1` `can_edit` `svc-x/contract:1` where `can_edit` does not declare `tenant_match`
- **THEN** the worker writes the tuple to the authorization engine without a `Condition` so the engine accepts the write

### Requirement: Normalized Tuple Projection and Role Assignment Bookkeeping
When recording a processed work row, the worker SHALL persist `tenant`, decomposed `subject_type`, `subject_id`, `object_type`, and `object_id` fields in `authorization_tuples`, and SHALL synchronize `role` `assignee` user operations with the `user_roles` table in the same database transaction.

#### Scenario: Mirroring resource permission writes and deletes with decomposed columns
- **WHEN** the worker records a processed write or delete for `(role:<uuid>#assignee, can_edit, svc-x/contract:1)` under `tenant = "300"`
- **THEN** `authorization_tuples` upserts or deletes the row with `tenant = "300"`, `subject_type = "role"`, `subject_id = "<uuid>"`, `user_set_subject_relation = "assignee"`, `object_type = "svc-x/contract"`, `object_id = "1"`, and `relation = "can_edit"`

#### Scenario: Synchronizing user_roles on role assignment changes
- **WHEN** the worker records a processed write or delete for `(user:u1, assignee, role:<uuid>)` under `tenant = "300"`
- **THEN** the bookkeeping transaction idempotently inserts into or deletes from `user_roles (tenant, user_id, role_id)` in lockstep with the authorization engine state
