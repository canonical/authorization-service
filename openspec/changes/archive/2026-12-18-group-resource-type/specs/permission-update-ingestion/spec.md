# Spec Delta: permission-update-ingestion

## MODIFIED Requirements

### Requirement: Role Deletion Cleanup Convergence
When a role is soft-deleted, the worker SHALL remove all user assignments, group assignments, and resource grants (including `group:<id>` grants) for that role. Cleanup SHALL be bounded per OpenFGA request and SHALL resume until no role tuples remain. A write that races with role deletion SHALL NOT leave effective access after cleanup completes.

#### Scenario: Cleaning up a role that holds group permissions
- **WHEN** a soft-deleted role holds `(role:<uuid>#assignee, can_edit, group:<gid>)` alongside user assignments and other resource grants
- **THEN** the worker deletes the `role -> group` tuples from OpenFGA and removes all matching rows from `authorization_tuples`, `user_roles`, and `group_roles`

#### Scenario: Cleaning up a role with more tuples than one OpenFGA request allows
- **WHEN** a soft-deleted role has more assignments or grants than the OpenFGA per-request tuple limit
- **THEN** the worker applies bounded cleanup batches and continues until no tuples for the role remain

#### Scenario: Retrying cleanup after a partial failure
- **WHEN** a cleanup batch fails after earlier batches succeeded
- **THEN** retrying the cleanup is idempotent and completes the remaining deletes without restoring earlier tuples

#### Scenario: Write racing with role deletion
- **WHEN** a role write passes the deleted-role check, the role is soft-deleted, and the write is then applied to OpenFGA
- **THEN** subsequent cleanup removes the assignment or grant and the role-link projection does not retain it

## ADDED Requirements

### Requirement: Ephemeral Group Membership Persistence Guard
Ingestion (`listen`) and `worker` SHALL reject persisted `(group:*, member)` tuples. Both layers SHALL reject `PermissionOperation` or `ResourceLifecycleEvent` objects targeting `group:<id>` unless `<id>` is a canonical lowercase UUID. Both layers SHALL allow persisted `can_view`, `can_edit`, and `can_delete` tuples on `group:<uuid>`.

#### Scenario: Rejecting persisted group member tuple
- **WHEN** a producer submits a `PermissionOperation` writing or deleting `(user:u1, member, group:<uuid>)`
- **THEN** `listen` rejects the envelope as a permanent validation failure and `worker` rejects any queued tuple with `object = group:*` and `relation = member`

#### Scenario: Rejecting non-UUID group object on ingestion or worker
- **WHEN** a producer submits a `PermissionOperation` or `ResourceLifecycleEvent` targeting `group:<id>` where `<id>` is not a canonical lowercase UUID
- **THEN** `listen` rejects the envelope as a permanent validation failure and `worker` rejects any queued operation or resource event targeting a non-UUID `group` object

#### Scenario: Accepting persisted group management tuple
- **WHEN** a registered service or management API submits a `PermissionOperation` writing `(role:<uuid>#assignee, can_edit, group:<uuid>)` or `(user:u1, can_view, group:<uuid>)`
- **THEN** `listen` persists the envelope and `worker` applies the tuple to OpenFGA and mirrors it in `authorization_tuples`
