# rebac-management-api Specification

## Purpose

Defines the domain-level ReBAC management HTTP REST APIs hosted by `authorization-service serve` for inspecting roles, searching and managing role permissions (represented in JSON over underlying relationship tuples), managing user role assignments, and polling asynchronous write tasks.

Goals:
- Define the API contract in Protobuf (`api/proto/v1/rebac.proto`) to preserve code and OpenAPI generation, while exposing it **exclusively over HTTP** on `serve` (`server/rest.Gateway` via in-process `grpc-gateway` registration) and keeping `server/grpc.Server` limited to Envoy `ext_authz` and health checks.
- Keep `worker` focused solely on background queue processing, stale-row reaping, and `/healthz`.
- Use a task-based async-first write path that atomically persists mutations into a single `permission_update_work` row using **only its existing columns**, returning HTTP `202 Accepted` with `task_id` (`permission_update_work.id`) and `Location: /tasks/{task_id}`, and exposing `GET /tasks/{task_id}` to poll status (`received`, `processing`, `processed`, `failed`).
- Authenticate human/UI callers using the existing STS JWKS (`ext_authz_service.jwk_set_url`) without requiring new configuration options.
- Replace unused `owner` relations in `core.fga` with `manage` (`[user with tenant_match, role#assignee]`), `can_view` (`[user with tenant_match, role#assignee] or assignee or manage`), and `can_edit` / `can_delete` (`[user with tenant_match, role#assignee] or manage`, excluding `assignee` to prevent privilege self-escalation), enforcing fine-grained invocation and visibility without hardcoded `role:admin` checks.

Non-goals:
- Role creation, upsert, or deletion endpoints (`POST`/`PUT`/`DELETE /roles/{id}`); initial roles are provisioned directly by seeding tuples in OpenFGA.
- Exposing `RebacManagementService` on the gRPC server (`:9091`) or supporting M2M `ServiceAccount` callers in this phase.
- Raw OpenFGA proxy endpoints (`/tuples`, `/check`, `/model`, `ListObjects`, `ListUsers`) or any API additions on `worker`.

Key decisions:
- **Protobuf + in-process `grpc-gateway` HTTP-only exposure on `serve`**: Using `RegisterRebacManagementServiceHandlerServer` mounts the generated REST handlers directly onto `server/rest.Gateway` (`:8070`) without registering the service on `server/grpc.Server` (`:9091`), satisfying HTTP-only exposure while keeping typed Protobuf messages and automated OpenAPI generation. *Alternatives considered*: Registering on `server/grpc.Server` and proxying over loopback gRPC, rejected because gRPC exposure is not wanted while service accounts are out of scope.
- **`manage`-centric OpenFGA model in `core.fga` (removing `owner`, zero hardcoded `role:admin`)**: Defining `manage: [user with tenant_match, role#assignee]` (with `assignee: [user with tenant_match, group#member]`), `can_view` (`... or assignee or manage`), and `can_edit` / `can_delete` (`... or manage`) allows delegating role management to specific users or higher-level roles without `owner` or hardcoded `role:admin` checks in Go. *Alternatives considered*: Keeping `owner` alongside `manage` or hardcoding `role:admin`, rejected as unnecessary model surface and inflexible flat administration.
- **Task-based async writes reusing existing `permission_update_work` columns**: Mutations insert one batch row into `permission_update_work` (`id` -> `task_id`, `status` -> `received|processing|processed|failed`, `created_at`, `processing_started_at`, `processed_at`, `last_error_code`, `last_error_message`; optional `tenant` carried inside `PermissionUpdateEnvelope` in `payload`). *Alternatives considered*: Adding a dedicated tasks table or new columns on `permission_update_work`, rejected as redundant duplication.

Backward compatibility:
- Additive HTTP endpoints on `serve` and additive column/indexes on `authorization_tuples`. `owner` had zero references in `rules.yaml`, service `.fga` modules, or tests, and `authz validate` passes across all federated services.

## ADDED Requirements

### Requirement: Core OpenFGA Role Management Model Without Owner
The `core` OpenFGA module (`authz/model/core/core.fga`) SHALL remove `owner` from `type group` and `type role`, define `manage: [user with tenant_match, role#assignee]` on `type group`, `type role`, and `type generic-asset`, define `assignee: [user with tenant_match, group#member]` on `type role`, and define `can_view` (including `or assignee or manage`), `can_edit` (`or manage`), and `can_delete` (`or manage`) on `type role` such that `can_edit` and `can_delete` MUST NOT include `or assignee`.

#### Scenario: Manager user or managing role assignee has can_edit and can_view
- **WHEN** `user:alice` holds `manage` directly on `role:billing` (or is `assignee` of `role:iam-manager` which holds `manage` on `role:billing`) with matching tenant context
- **THEN** OpenFGA evaluates `can_view`, `can_edit`, and `can_delete` as allowed for `user:alice` on `role:billing`

#### Scenario: Role assignee has can_view but not can_edit
- **WHEN** `user:bob` is only an `assignee` of `role:billing` (directly or via `group#member`) and holds neither `manage` nor direct `can_edit`
- **THEN** OpenFGA evaluates `can_view` as allowed and `can_edit` as denied for `user:bob` on `role:billing`, preventing privilege self-escalation

### Requirement: HTTP-Only Exposure via In-Process REST Gateway and STS JWT Authentication
`serve` SHALL expose the ReBAC management endpoints exclusively over HTTP on `server/rest.Gateway` (`<SERVER_HOST>:<HTTP_PORT>`) without registering them on `server/grpc.Server`, and SHALL authenticate every request by verifying `Authorization: Bearer <jwt>` against `ext_authz_service.jwk_set_url`, extracting `sub` (and `org` when present).

#### Scenario: Valid STS Bearer JWT on HTTP endpoint
- **WHEN** a client sends an HTTP request to a ReBAC management endpoint on `serve` with a valid Bearer JWT signed by `ext_authz_service.jwk_set_url` containing a non-empty `sub` claim (and non-empty `org` when `multitenancyEnabled` is `true`)
- **THEN** authentication succeeds and `serve` evaluates authorization for `user:<sub>`

#### Scenario: Rejecting missing, malformed, or invalid Bearer JWT
- **WHEN** a client sends an HTTP request to any ReBAC management endpoint without `Authorization: Bearer <jwt>`, with an invalid or expired token, without `sub`, or (when `multitenancyEnabled` is `true`) without `org`
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` before reading or writing domain state

#### Scenario: ReBAC service is not exposed on the gRPC server
- **WHEN** a gRPC client invokes any `RebacManagementService` RPC against `serve`'s gRPC port (`<SERVER_HOST>:<GRPC_PORT>`)
- **THEN** the gRPC server rejects the call with gRPC status `Unimplemented`

### Requirement: Read-Only Role Discovery and Inspection
`serve` SHALL expose `GET /roles` and `GET /roles/{id}` over HTTP to inspect roles seeded in OpenFGA visible to the authenticated user, without exposing role creation, update, or deletion endpoints.

#### Scenario: Listing visible roles
- **WHEN** an authenticated user calls `GET /roles`
- **THEN** `serve` resolves the role IDs on which `user:<sub>` holds `can_view` in OpenFGA (`ListObjects` on type `role` with multitenancy context) and returns HTTP `200 OK` with the paginated list of visible roles

#### Scenario: Inspecting a single role with can_view permission
- **WHEN** an authenticated user calls `GET /roles/{id}` for a role on which `user:<sub>` holds `can_view` in OpenFGA
- **THEN** `serve` returns HTTP `200 OK` with the role details (`id` and associated metadata/counts)

#### Scenario: Denying role inspection without can_view
- **WHEN** an authenticated user calls `GET /roles/{id}` for a role on which `user:<sub>` does not hold `can_view` in OpenFGA
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` without leaking whether the role exists

### Requirement: Visibility-Scoped Permission Listing and Search
`serve` SHALL expose `GET /permissions` returning permissions as JSON representations of relationship tuples from `authorization_tuples`, supporting pagination (`page`, `page_size`) and fast filtering/search (`subject`, `relation`, `object`, `service`, `q`), scoped strictly to tuples the authenticated user is permitted to see.

#### Scenario: User lists own and visible-role permissions
- **WHEN** an authenticated user calls `GET /permissions` with optional filter/search parameters
- **THEN** `serve` resolves the roles on which `user:<sub>` holds `can_view` via OpenFGA `ListObjects(user:<sub>, can_view, role)` and queries `authorization_tuples` restricted to rows (within `jwt.org` when `multitenancyEnabled` is `true`) whose subject is `user:<sub>` or `role:<r>#assignee` (or whose object is `role:<r>`) for those visible roles, returning HTTP `200 OK`

#### Scenario: Invalid pagination parameters on permission listing
- **WHEN** an authenticated user invokes `GET /permissions` with `page < 1`, `page_size < 1`, or `page_size > 100`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request`

### Requirement: Role Permission Listing, Asynchronous Granting, and Asynchronous Revocation
`serve` SHALL expose `GET /roles/{role_id}/permissions`, `POST /roles/{role_id}/permissions`, and `DELETE /roles/{role_id}/permissions/{ent_id}`, representing each role permission as a tuple `(subject: "role:{role_id}#assignee", relation, object)` and queueing mutations into `permission_update_work`.

#### Scenario: Listing permissions granted to a role
- **WHEN** an authenticated user holding `can_view` on `role:{role_id}` calls `GET /roles/{role_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` with the paginated list of permissions (`id`, `relation`, `object`, `service`, `created_at`) from `authorization_tuples` where `subject = 'role:' || role_id` and `user_set_subject_relation = 'assignee'`

#### Scenario: Granting a list of permissions to a role asynchronously
- **WHEN** an authenticated user holding `can_edit` on `role:{role_id}` sends `POST /roles/{role_id}/permissions` with 1 to 50 valid `(relation, object)` permission items
- **THEN** `serve` atomically inserts a `permission_update_work` row containing `PERMISSION_OP_WRITE` operations for `(subject: "role:{role_id}#assignee", relation, object)` and returns HTTP `202 Accepted` with `task_id` (`permission_update_work.id`), `status: "received"`, and `Location: /tasks/{task_id}`

#### Scenario: Revoking a specific permission from a role asynchronously
- **WHEN** an authenticated user holding `can_edit` on `role:{role_id}` sends `DELETE /roles/{role_id}/permissions/{ent_id}` where `{ent_id}` matches an existing `authorization_tuples.id` for `role:{role_id}#assignee`
- **THEN** `serve` atomically inserts a `permission_update_work` row containing a `PERMISSION_OP_DELETE` operation for that tuple and returns HTTP `202 Accepted` with `task_id`, `status: "received"`, and `Location: /tasks/{task_id}`

#### Scenario: Denying role permission mutation without can_edit
- **WHEN** an authenticated user who does NOT hold `can_edit` on `role:{role_id}` (including an `assignee` without `manage`/`can_edit`) calls `POST /roles/{role_id}/permissions` or `DELETE /roles/{role_id}/permissions/{ent_id}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` without inserting into `permission_update_work`

#### Scenario: Revoking a non-existent permission ID from a role
- **WHEN** an authenticated user holding `can_edit` on `role:{role_id}` sends `DELETE /roles/{role_id}/permissions/{ent_id}` and `{ent_id}` does not exist under `role:{role_id}#assignee`
- **THEN** `serve` returns HTTP `404 Not Found`

### Requirement: User Role Assignment Listing, Asynchronous Assignment, and Asynchronous Removal
`serve` SHALL expose `GET /users/{user_id}/roles`, `POST /users/{user_id}/roles`, and `DELETE /users/{user_id}/roles/{role_id}`, mapping each user role assignment to `(subject: "user:{user_id}", relation: "assignee", object: "role:{role_id}")` and queueing mutations into `permission_update_work`.

#### Scenario: User lists own assigned roles
- **WHEN** an authenticated user calls `GET /users/{user_id}/roles` where `{user_id}` equals the caller's `sub`
- **THEN** `serve` returns HTTP `200 OK` with all roles assigned to `user:{user_id}` (within `jwt.org` when `multitenancyEnabled` is `true`)

#### Scenario: User lists another user's assigned roles filtered by can_view
- **WHEN** an authenticated user calls `GET /users/{user_id}/roles` where `{user_id}` differs from the caller's `sub`
- **THEN** `serve` intersects `user:{user_id}`'s assigned roles with the roles on which `user:<sub>` holds `can_view` in OpenFGA and returns HTTP `200 OK` containing only those visible role assignments

#### Scenario: Assigning a role to a user asynchronously
- **WHEN** an authenticated user holding `can_edit` on `role:{role_id}` sends `POST /users/{user_id}/roles` with `role_id`
- **THEN** `serve` atomically inserts a `permission_update_work` row with `PERMISSION_OP_WRITE` for `(subject: "user:{user_id}", relation: "assignee", object: "role:{role_id}")` and returns HTTP `202 Accepted` with `task_id`, `status: "received"`, and `Location: /tasks/{task_id}`

#### Scenario: Removing a role assignment from a user asynchronously
- **WHEN** an authenticated user holding `can_edit` on `role:{role_id}` sends `DELETE /users/{user_id}/roles/{role_id}`
- **THEN** `serve` atomically inserts a `permission_update_work` row with `PERMISSION_OP_DELETE` for `(subject: "user:{user_id}", relation: "assignee", object: "role:{role_id}")` and returns HTTP `202 Accepted` with `task_id`, `status: "received"`, and `Location: /tasks/{task_id}`

#### Scenario: Denying role assignment or removal without can_edit on target role
- **WHEN** an authenticated user who does NOT hold `can_edit` on `role:{role_id}` calls `POST /users/{user_id}/roles` (for `role_id`) or `DELETE /users/{user_id}/roles/{role_id}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` without inserting into `permission_update_work`

### Requirement: Task-Based Asynchronous Write Status Polling
`serve` SHALL expose `GET /tasks/{task_id}` over HTTP backed strictly by the existing columns of `permission_update_work` (`id`, `service`, `status`, `created_at`, `processing_started_at`, `processed_at`, `last_error_code`, `last_error_message`, `payload`) without introducing new task tables or columns, enabling callers to poll the status of an asynchronous write batch returned by `202 Accepted`.

#### Scenario: Polling an in-progress or completed task
- **WHEN** an authenticated user holding `can_edit` on the target `role` encoded in the task's `payload` calls `GET /tasks/{task_id}` for an existing ReBAC task (`service = 'authorization-service'`)
- **THEN** `serve` returns HTTP `200 OK` with `task_id`, `status` (`received`, `processing`, `processed`, or `failed`), `created_at`, `processing_started_at`, and `processed_at` (plus `error_code` and `error_message` populated when `status` is `failed`)

#### Scenario: Denying task polling to an unauthorized user
- **WHEN** an authenticated user calls `GET /tasks/{task_id}` for a task whose target `role` in `payload` does NOT grant `can_edit` to `user:<sub>`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden`

#### Scenario: Polling a non-existent or non-API task ID
- **WHEN** an authenticated user calls `GET /tasks/{task_id}` with an unknown UUID or a `permission_update_work` row not created by the ReBAC API (`service != 'authorization-service'`)
- **THEN** `serve` returns HTTP `404 Not Found`
