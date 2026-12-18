# Proposal

## Why

The authorization model defines `group` only as an ephemeral JWT subject with a `member` relation. Management endpoints rely on interim tenant-admin and JWT-membership gates, so operators cannot grant per-group `can_view`, `can_edit`, or `can_delete` permissions or clean up deleted groups across OpenFGA and PostgreSQL.

## What Changes

- Extend core `type group` in `authz/model/services/hook-service/hook-service.fga` (registered in `authz/model/fga.mod`) with `can_delete`, `can_edit`, and `can_view` (`or member`), while keeping `core/core.fga` minimal (`define member: [user]`).
- Make persisted tuple validation relation-aware so ingestion and worker reject only persisted `(group:*, member)` tuples and allow persisted `can_view`, `can_edit`, and `can_delete` grants.
- Enable `group` in `ModelInspector` discovery, assignment validation, and SQL expansion while excluding contextual-only `member`.
- Allow `group` in `rules.yaml` `backfill` blocks and add a `group` `backfill` mapping in `authz/model/services/hook-service/rules.yaml`, keeping `/api/v0/authz/groups*` route rules unchanged for staged rollout.
- Update worker cleanup so role deletion removes `role -> group` grants and `DELETED group:<id>` removes both object-side and subject-side (`group:<id>#member`) tuples and `group_roles` rows.
- **BREAKING**: Replace interim `role:admin` and tenant OpenFGA gates on `/api/v1/groups/{group_id}/{roles,permissions}` with `can_view` and `can_edit` checks on `group:{group_id}`, and enforce strict `jwt.tenant_id` filtering (rejecting empty `jwt.tenant_id` or mismatched `?tenant=`).

## Non-goals

- Persisting `user -> group` memberships in PostgreSQL or OpenFGA.
- Adding `can_grant` or `can_manage_members` relations on `group`.
- Adding `POST` or `DELETE` on `/api/v1/groups/{group_id}/permissions`.
- Implementing role-permission attenuation on group-role assignment (`#160`) or hard-gating group ownership against `authorization_resources`.
- Flipping `hook-service` route rules before `hook-service` emits `group` lifecycle events.
- Removing legacy `support/group` from `support.fga`.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `rebac-management-api`: Authorize group endpoints directly on `group:{group_id}`, enforce strict `jwt.tenant_id` filtering, and expose manageable `group` relations (excluding `member`) in `/api/v1/permissions`.
- `permission-update-ingestion`: Enforce relation-aware `(group:*, member)` persistence rejection, clean up `role -> group` grants on role deletion, and clean up subject-side and object-side tuples on `DELETED group:<id>`.
- `resource-event-backfiller`: Allow `group` in `rules.yaml` `backfill` mappings owned by `hook-service`.

## Affected Packages

`authz/model/`, `internal/model/permissions/`, `internal/service/rules/`, `internal/service/listen/`, `internal/service/worker/`, `internal/service/management/`, `internal/repository/`, `tests/integration/`.

## Success Metrics

- Zero persisted `(group:*, member)` tuples pass ingestion or worker validation.
- 100% of `/api/v1/groups/{group_id}/{roles,permissions}` requests authorize against `group:{group_id}` and reject empty or mismatched `jwt.tenant_id`.
- Deleting `group:<id>` removes all object-side tuples, subject-side `group:<id>#member` tuples, and `group_roles` rows.
- Deleting `role:<id>` removes all `(role:<id>#assignee, can_*, group:<gid>)` tuples.
- Full verification (`make test`, `make test-int`, `go vet`, `golangci-lint`, `openspec validate --all --strict`) passes cleanly.
