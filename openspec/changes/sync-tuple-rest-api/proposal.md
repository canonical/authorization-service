# Proposal

## Why

Consumers and UIs need a domain-level ReBAC management HTTP API on `authorization-service serve` to inspect roles, manage role permissions, manage user role assignments, and poll async write tasks without exposing raw OpenFGA primitives, exposing management RPCs on the gRPC server, or modifying `worker`.

## What Changes

- Define `RebacManagementService` in Protobuf (`api/proto/v1/rebac.proto`) with `google.api.http` bindings and register it **only** on `server/rest.Gateway` via `grpc-gateway` in-process (`RegisterRebacManagementServiceHandlerServer`), regenerating OpenAPI (`openapi/api.swagger.json`, `openapi/api.yaml`) without exposing these RPCs on `server/grpc.Server`:
  - **Roles (read-only)**: `GET /roles`, `GET /roles/{id}` (seeded via OpenFGA tuples).
  - **Permissions (JSON tuple representations)**: `GET /permissions` (filterable/searchable), `GET /roles/{role_id}/permissions`, `POST /roles/{role_id}/permissions`, `DELETE /roles/{role_id}/permissions/{ent_id}`.
  - **Assignments**: `GET /users/{user_id}/roles`, `POST /users/{user_id}/roles`, `DELETE /users/{user_id}/roles/{role_id}`.
  - **Async Tasks**: `GET /tasks/{task_id}` polling batch status (`received`, `processing`, `processed`, `failed`).
- Queue mutations asynchronously into `permission_update_work` using **only its existing columns**, returning HTTP `202 Accepted` with `task_id` (`permission_update_work.id`) and `Location: /tasks/{task_id}`; keep `worker` dedicated to background queue processing, reaper, and `/healthz`.
- Update `authz/model/core/core.fga`: remove `owner`, define `manage: [user with tenant_match, role#assignee]`, expand `role#assignee` to `[user with tenant_match, group#member]`, and add `can_view` (`... or assignee or manage`) and `can_edit` / `can_delete` (`... or manage`, without `or assignee`) on `type role`.
- Authenticate HTTP requests using the existing STS JWKS (`ext_authz_service.jwk_set_url`), enforcing OpenFGA `can_view` / `can_edit` and `ListObjects(user:<sub>, can_view, role)` visibility without hardcoded `role:admin` (service accounts are out of scope for now).
- Add a PostgreSQL migration indexing `authorization_tuples` (plus nullable `tenant`), leaving `permission_update_work` untouched.

## Non-goals

- Role creation, update, or deletion APIs (`PUT`/`POST`/`DELETE /roles/{id}`).
- Exposing ReBAC management endpoints over gRPC or to `ServiceAccount` callers in this phase.
- Raw `/tuples`, `/check`, `/model` endpoints, or API changes on `worker`.

## Capabilities

### New Capabilities
- `rebac-management-api`: HTTP REST ReBAC management APIs on `serve` (via Protobuf + in-process `grpc-gateway`), `task_id`-based async batch polling over existing `permission_update_work` columns, STS JWT authentication, and OpenFGA `manage`/`can_view`/`can_edit` authorization.

## Impact

- **Affected packages**: `authz/model/core`, `api/proto/v1`, `api/v1`, `openapi`, `config`, `cmd`, `server/rest`, `migrations`, `internal/model/permissions`, `internal/repository`, `internal/service/rebac`, `internal/service/worker`, `internal/metrics`, `tests/integration`.
- **Backward compatibility**: Additive HTTP routes on `serve` and `authorization_tuples` indexes; `server/grpc`, `permission_update_work`, `worker`, and `config` schema remain compatible (`owner` in `core.fga` had zero references across `rules.yaml` and tests).

## Success Metrics

- 100% of unit, offline `authz validate`, and integration tests pass (`go test -race ./...` and integration suites).
- Authenticated users cannot view, mutate, or poll tasks outside their OpenFGA `can_view`/`can_edit` scope, and gRPC port `:9091` does not expose `RebacManagementService`.
