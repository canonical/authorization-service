# Spec Delta

## ADDED Requirements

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
