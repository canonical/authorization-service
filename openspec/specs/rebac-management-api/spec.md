# rebac-management-api Specification

## Purpose

Defines the domain-level gRPC (`authorization.service.api.v1.RebacManagementService`) and HTTP REST (`/api/v1/*`) APIs on `serve` for managing roles, user-role assignments, group-role assignments, and resource permissions, with filtered direct permission queries, role-assignee listing, idempotent replay, and asynchronous operation tracking.

**Problem statement:**

Portal and service clients need domain APIs to manage roles, role memberships, and resource permissions without constructing raw OpenFGA tuples or parsing `.fga` DSL, while preserving fast cursor-paginated queries, caller attenuation on direct resource grants, and IAM-style delegation for role assignments (see #160).

**Goals:**

- Expose a uniform ReBAC management contract over gRPC and REST (`api/proto/v1/management.proto`) without leaking raw tuples or model DSL.
- Route all permission, user-role, and group-role mutations through `permission_update_work` (`202 Accepted`) to keep one write pipeline with `worker` (`openspec/specs/permission-update-ingestion/spec.md`).
- Enforce handler-level attenuation using the `can_edit` baseline directive (callers must hold `can_edit` and the requested `permission_type`, granting at most what they hold) with caller contextual `groups` injected.
- Serve `GET /api/v1/{users,roles,groups}/{id}/permissions` as direct-link cursor-paginated projections with concentric `permission_type` expansion and `exact=true`, while `/roles`, `/roles/{role_id}/users`, and `/roles/{role_id}/groups` expose stored role links.

**Non-Goals:**

- Persisting `user -> group` memberships in PostgreSQL or OpenFGA (kept ephemeral in STS `TokenClaims.groups` per PR #149).
- Exposing `POST` or `DELETE` on `/api/v1/groups/{group_id}/permissions`, or allowing reserved core primitives (`user`, `role`, `service`) or ephemeral `group#member` through `/api/v1/*/permissions`.
- Migrating legacy scoped `<service>/group` (`*/group`) types from member-only semantics to standardized `can_edit` relations (`#162`, `#163`).
- Deriving resource tenancy for direct user grants on tenant-ambiguous resources (#160).
- Adding `authz/model/services/authorization-service/rules.yaml` route rules (#159) or bootstrapping portal `can_access` grants (#158).
- Hosting management APIs on `worker`, introducing a second JWKS verifier, or Phase 2 resource-creation backfills (#138, #159).

**Architecture overview:**

`serve` verifies STS Bearer tokens, inspects payloads against OpenFGA (`BatchCheck` with contextual `groups`) and the cached `ModelInspector`, serves read projections from PostgreSQL (`roles`, `user_roles`, `group_roles`, `authorization_tuples`), and enqueues asynchronous mutations into `permission_update_work`. `worker` applies queued batches to OpenFGA and updates the PostgreSQL mirror (see `openspec/changes/archive/2026-12-09-rebac-management-api/design.md` and `openspec/specs/permission-update-ingestion/spec.md`).

**Key decisions and alternatives:**

- **Host on `serve` over `worker`**: `serve` already owns gRPC, REST, PostgreSQL, OpenFGA, and STS JWKS clients; hosting on `worker` was rejected to keep the queue processor headless.
- **Direct-links-only permission projections over server-side expansion**: Ephemeral JWT `groups` are absent from PostgreSQL, so server-side `UNION ALL` expansion produces asymmetric self-versus-admin results; direct-link Index-Only Scans keep queries exact while UIs compose role and group links (OpenFGA `ListObjects` was also rejected for lacking cursor pagination).
- **Ephemeral `user -> group`, persisted `group -> role` soft link**: PostgreSQL stores `group_roles (group_id, role_id)` in lockstep with OpenFGA `(group:{group_id}#member, assignee, role:{role_id})` tuples; persisting `user -> group` was rejected because STS owns group membership.
- **Direct group authorization and strict `jwt.tenant_id` scoping**: Group endpoints (`/api/v1/groups/{group_id}/{roles,permissions}`) authorize `can_view` or `can_edit` directly on `group:{group_id}` (including contextual `group#member` for `can_view`) and scope strictly to non-empty `jwt.tenant_id`, replacing Phase 1 interim tenant/`role:admin` gates.
- **Asynchronous queue writes with `Idempotency-Key` fingerprinting over synchronous dual writes**: Queueing atomic envelopes avoids holding database transactions across OpenFGA RPCs, while `request_hash` enables safe replay and `409 Conflict` mismatch detection.
- **`can_edit` baseline + caller attenuation over synthetic `can_grant` aliases**: Manageable resource types define `can_edit` as the baseline floor (`generic-asset` updated to `can_delete`/`can_edit`/`can_view`; non-standardized service modules tracked in #162 and #163), and callers grant at most the relations they hold; synthetic `can_grant` aliases were rejected because they add `.fga` boilerplate, double `BatchCheck` size, and block attenuated `can_edit` delegation.
- **Core primitive isolation + temporary `*/group` allowance**: Reserved core types (`user`, `role`, `service`) and ephemeral `group#member` are blocked from `/permissions` while manageable `group` relations (`can_delete`, `can_edit`, `can_view`) are exposed; legacy scoped `*/group` types (`support/group`) remain assignable via `/permissions` until migrated (#162, #163).
- **No `condition tenant_match` and natural-key revocation**: Per-decision `tenant_match` was rejected per PR #149 (#154) in favor of explicit `tenant` field-presence resolution and role UUID scoping; surrogate grant IDs were rejected in favor of natural-key `(resource_type, resource_id, permission_type)` revocations without target-user membership checks.

**Risks and mitigations:**

- **Eventual consistency after `202 Accepted`**: Read projections lag until `worker` finishes; clients poll `GET /api/v1/operations/{operation_id}` for `status = "completed"`.
- **Role soft-delete cleanup window**: `DELETE /api/v1/roles/{role_id}` hides the role from reads immediately while `worker` removes OpenFGA tuples in bounded resumable batches.
- **Legacy `*/group` permissions gap**: Scoped `*/group` types lack `can_edit` and check only the requested relation (`member`), leaving empty-group bootstrap and peer-member write limits unsolved until those service modules are migrated (#162, #163).
- **Non-standardized federated `.fga` modules**: Types that do not yet define `can_edit` (such as `support/feature`) are excluded from `/permissions` until migrated under #162 and #163.

**Backward compatibility:**

- Additive `/api/v1/*` endpoints and gRPC definitions preserve `/healthz`, `listen`, and `worker` behavior while removing `multitenancy_enabled` gating and standardizing `core.fga` `generic-asset` on `can_delete`, `can_edit`, and `can_view`.

## Requirements

### Requirement: Management API Hosting and Transport Parity
The `serve` command SHALL expose `RebacManagementService` on both the gRPC server and the HTTP REST gateway under `/api/v1/*` while keeping `GET /healthz` unauthenticated and `worker` free of management endpoints.

#### Scenario: Serving management endpoints over gRPC and REST on serve
- **WHEN** `authorization-service serve` starts with valid configuration
- **THEN** `serve` registers the ReBAC management RPCs on the gRPC server and mounts the `/api/v1/*` routes on the REST gateway alongside unauthenticated `GET /healthz`

#### Scenario: Worker exposes no management endpoints
- **WHEN** `authorization-service worker` runs
- **THEN** `worker` processes queued work rows and serves `GET /healthz` without exposing `/api/v1/*` routes

### Requirement: Management Initialization Scope
Only `serve` SHALL initialize the management service and read the authorization model for management operations. One-off commands that do not invoke management RPCs SHALL NOT fail when management initialization fails.

#### Scenario: Running authz check without management initialization
- **WHEN** an operator runs `authorization-service authz check` with valid external-authorization configuration and the management model cannot be read
- **THEN** the command still performs the external-authorization check

### Requirement: Published Management API Contract
The published OpenAPI contract SHALL declare bearer authentication, documented success responses, asynchronous `202 Accepted` responses, `Idempotency-Key` headers, and `Location` headers for management operations.

#### Scenario: Reading the published contract
- **WHEN** a client reads the generated OpenAPI document
- **THEN** each management operation declares bearer authentication and its success response, and each asynchronous mutation declares `Idempotency-Key`, `202 Accepted`, and `Location`

### Requirement: STS Bearer Token Authentication, Contextual Groups, and Tenant Scoping
Every `/api/v1/*` endpoint SHALL verify the `Bearer` JWT via STS JWKS and decode `sts.v1.TokenClaims`. Non-group endpoints SHALL resolve `tenant` by field presence (omitted uses `tenant_id`; `""` selects global). Group endpoints SHALL reject empty `jwt.tenant_id` or a mismatched `tenant` with `403`. `serve` SHALL lowercase and deduplicate UUID `groups` (max 100) into contextual `group:{uuid}#member` tuples.

#### Scenario: Rejecting missing, invalid, or malformed-group Bearer tokens
- **WHEN** a client calls any `/api/v1/*` endpoint without a `Bearer` token, with an expired or invalid token, with an empty `sub` claim, or with a malformed or non-UUID `groups` claim
- **THEN** `serve` rejects the request with HTTP `401 Unauthorized` / gRPC `Unauthenticated` before calling OpenFGA

#### Scenario: Defaulting target tenant from STS token tenant_id claim
- **WHEN** a client calls an `/api/v1/*` endpoint without an explicit `tenant` parameter and the verified token carries `tenant_id = "300"`
- **THEN** `serve` scopes the request to `tenant = "300"`

#### Scenario: Selecting global scope with an explicitly empty tenant
- **WHEN** a client with `tenant_id = "300"` supplies `tenant = ""` on a non-group endpoint
- **THEN** `serve` resolves the request to global scope and applies the global authorization gates

#### Scenario: Global or explicit tenant scoping without token tenant_id lock-in
- **WHEN** a client calls a non-group `/api/v1/*` endpoint with no `tenant_id` claim or supplies an explicit `tenant` parameter (`""` or `"400"`)
- **THEN** `serve` authenticates the caller and evaluates authorization gates against the resolved target `tenant`

#### Scenario: Rejecting empty token tenant or mismatched tenant on group endpoints
- **WHEN** a client calls `/api/v1/groups/{group_id}/{roles,permissions}` with an empty `jwt.tenant_id` or with an explicit `tenant` parameter differing from `jwt.tenant_id`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` before querying OpenFGA or PostgreSQL

#### Scenario: Authorizing a group-backed caller via contextual tuples
- **WHEN** a caller's verified token carries `groups = ["11111111-2222-4333-8444-555555555555"]`, OpenFGA stores `(group:11111111-2222-4333-8444-555555555555#member, assignee, role:{role_id})` granting admin or `can_edit` access, and no `user -> group` tuple exists in OpenFGA
- **THEN** `serve` attaches `(user:{sub}, member, group:11111111-2222-4333-8444-555555555555)` as a contextual tuple to its management `BatchCheck` calls and authorizes the request

### Requirement: Canonical Role Identifiers
Role IDs used in management requests and role-assignment tuples SHALL use the canonical lowercase UUID form. Non-canonical UUID spellings SHALL NOT alias a different OpenFGA role object.

#### Scenario: Rejecting a non-canonical role UUID
- **WHEN** a caller supplies an uppercase, raw-hex, braced, or URN-form UUID for a role
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Bounded Pagination
Every cursor-paginated endpoint SHALL default `page_size` to `50` and enforce a maximum `page_size` of `100`. Every paginated endpoint SHALL return opaque, versioned, endpoint-scoped `base64url` cursors in `next_cursor` and SHALL NOT accept raw integer sequence IDs. Values below `0`, values above `100`, malformed `after` cursors, or cursors from a different endpoint SHALL fail with HTTP `400 Bad Request` / gRPC `InvalidArgument`.

#### Scenario: Rejecting an oversized page
- **WHEN** a caller supplies `page_size > 100`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

#### Scenario: Returning and advancing an opaque cursor
- **WHEN** a caller lists a paginated endpoint with more rows than `page_size` and passes the returned `next_cursor` as `after` on the next request
- **THEN** `serve` returns an opaque `base64url` cursor on the first page and returns the next non-overlapping page on the follow-up request

#### Scenario: Rejecting a raw integer or cross-endpoint cursor
- **WHEN** a caller supplies a raw integer such as `after=42` or passes a cursor from `ListRoles` into `ListRoleUsers`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Idempotent Mutation Replay
Every asynchronous management mutation SHALL accept an `Idempotency-Key` header scoped to the caller, RPC, and target tenant. A retry with the same key and identical request body SHALL return the original operation, while a retry on the same RPC and tenant with a different request body SHALL fail with HTTP `409 Conflict` / gRPC `AlreadyExists`.

#### Scenario: Replaying an identical mutation
- **WHEN** a caller repeats an asynchronous mutation on the same RPC and target tenant with the same `Idempotency-Key` and identical request body
- **THEN** `serve` returns the original `operation_id` without enqueueing another work row

#### Scenario: Reusing a key for a different request body
- **WHEN** a caller reuses an `Idempotency-Key` on the same RPC and target tenant with a different request body
- **THEN** `serve` rejects the request with HTTP `409 Conflict` / gRPC `AlreadyExists` and leaves the original operation unchanged

### Requirement: Role Lifecycle Management
The service SHALL expose `GET /api/v1/roles`, `GET /api/v1/roles/{role_id}`, `PUT /api/v1/roles/{role_id}`, and `DELETE /api/v1/roles/{role_id}` within `tenant`. Reads require tenant read access; mutations require `can_edit` on `tenant:{tenant}` (or `assignee` on `role:admin` when `tenant == ""`). `DELETE` SHALL soft-delete non-system roles immediately with async cleanup and reject system roles (`is_system = true`) with HTTP `400`/`FailedPrecondition`.

#### Scenario: Upserting and reading a role
- **WHEN** an authorized caller sends `PUT /api/v1/roles/{role_id}` with a canonical UUID `role_id` and non-empty `name`
- **THEN** `serve` creates or updates the role within the target `tenant` and returns HTTP `200 OK` with the role details

#### Scenario: Rejecting duplicate role name in the same tenant scope
- **WHEN** an authorized caller sends `PUT /api/v1/roles/{role_id}` with a `name` that already belongs to another active role in the same `tenant`
- **THEN** `serve` rejects the request with HTTP `409 Conflict` / gRPC `AlreadyExists`

#### Scenario: Allowing identical role names in different tenants
- **WHEN** tenant `A` and tenant `B` each create a custom role named `support-agent` with distinct UUIDs
- **THEN** `serve` stores both roles without conflict and `GET /api/v1/roles` for each tenant returns only that tenant's roles using cursor pagination

#### Scenario: Denying role mutation by unauthorized caller
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (for `tenant != ""`) or lacking `assignee` on `role:admin` (for `tenant == ""`) invokes `PUT` or `DELETE /api/v1/roles/{role_id}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Soft-deleting a role and enqueueing cleanup
- **WHEN** an authorized caller invokes `DELETE /api/v1/roles/{role_id}` for an active role in the target `tenant`
- **THEN** `serve` marks the role deleted so subsequent `GET /api/v1/roles`, `GET /api/v1/roles/{role_id}/users`, `GET /api/v1/roles/{role_id}/groups`, `GET /api/v1/users/{user_id}/roles`, and `GET /api/v1/groups/{group_id}/roles` exclude it immediately, enqueues cleanup, and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: Role Assignee Listing
The service SHALL expose `GET /api/v1/roles/{role_id}/users` returning user IDs directly assigned to an active role in the target tenant. The service SHALL expose `GET /api/v1/roles/{role_id}/groups` returning canonical group UUIDs directly assigned to an active role in the target tenant. Both endpoints SHALL use cursor pagination (`after`, `page_size`). Reads SHALL require tenant read access and SHALL exclude soft-deleted roles and group-inherited user assignments.

#### Scenario: Listing users assigned to a role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` for an active role in the target tenant
- **THEN** `serve` returns HTTP `200 OK` with the directly assigned user IDs ordered by cursor sequence and a `next_cursor` when more results exist

#### Scenario: Listing groups assigned to a role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/groups` for an active role in the target tenant
- **THEN** `serve` returns HTTP `200 OK` with the directly assigned canonical group UUIDs ordered by cursor sequence and a `next_cursor` when more results exist

#### Scenario: Rejecting role-assignee listing for an unknown or deleted role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` or `GET /api/v1/roles/{role_id}/groups` for a role that does not exist, belongs to another tenant, or is soft-deleted
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`

### Requirement: Permission Catalog Discovery and Reserved Type Exclusion
The service SHALL expose `GET /api/v1/permissions` returning directly assignable permission types for resource types that define `can_edit` (including `group` and `role`) and for temporary `<service>/group` (`*/group`) types. The service SHALL exclude core primitives (`user`, `service`), role/group membership relations (`role#assignee`, `group#member`), types lacking `can_edit` (except `*/group`), and computed-only relations.

#### Scenario: Listing assignable permissions for standardized and temporary scoped-group types
- **WHEN** an authenticated caller invokes `GET /api/v1/permissions` (optionally filtered by `resource_type=group` or `resource_type=role`)
- **THEN** `serve` returns HTTP `200 OK` listing assignable permission types for `can_edit`-bearing types (including `tenant`, `generic-asset`, `group`, and `role` with `can_delete`, `can_edit`, and `can_view`) and temporary `*/group` types while omitting `role#assignee`, `group#member`, `user`, and `service`

#### Scenario: Rejecting core role, group, and service types on permission endpoints
- **WHEN** a caller submits `resource_type` set to `service` or `user`, or submits `(resource_type="role", permission_type="assignee")` or `(resource_type="group", permission_type="member")`, in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

#### Scenario: Granting manageable group permissions to a role or user
- **WHEN** an authorized caller holding `can_edit` and `can_view` on `group:{group_id}` submits `(resource_type="group", resource_id="{group_id}", permission_type="can_view")` with a canonical lowercase UUID `{group_id}` to `POST /api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` validates the payload, enqueues the write operation, and returns HTTP `202 Accepted`

#### Scenario: Granting manageable role permissions to a role or user
- **WHEN** an authorized caller holding `can_edit` and `can_view` on `role:{role_id}` submits `(resource_type="role", resource_id="{role_id}", permission_type="can_view")` with a canonical lowercase UUID `{role_id}` to `POST /api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` validates the payload, enqueues the write operation, and returns HTTP `202 Accepted`

#### Scenario: Rejecting non-UUID group resource ID on permission endpoints
- **WHEN** a caller submits `resource_type` set to `group` or `role` with a `resource_id` that is not a canonical lowercase UUID in `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Model Inspection Robustness
The service SHALL build its permission catalog and filter expansion from the configured authorization model (`OPENFGA_AUTHORIZATION_MODEL_ID`). Unsupported rewrite forms SHALL fail with HTTP `400 Bad Request` / gRPC `InvalidArgument` only when a management operation requires them, and unrelated relations SHALL NOT prevent `serve` startup.

#### Scenario: Starting with an unrelated tuple-to-userset relation
- **WHEN** the authorization model contains a `from` relation on a type or relation that management operations do not use
- **THEN** `serve` starts successfully and serves the management API

#### Scenario: Rejecting an unsupported rewrite used by a managed relation
- **WHEN** a managed relation uses intersection or difference semantics that cannot be represented as a direct-relation filter
- **THEN** the affected filter operation fails with HTTP `400 Bad Request` / gRPC `InvalidArgument` instead of returning an over-approximated result

#### Scenario: Expanding a group-only stored relation
- **WHEN** a concentric relation includes a stored relation whose direct subject type is `group#member`
- **THEN** permission-type expansion includes that stored relation

### Requirement: Baseline can_edit Floor and Caller Attenuation on Resource Grants
Before enqueueing `POST` or `DELETE` on `/api/v1/{roles,users}/{id}/permissions`, `serve` SHALL validate 1 to 50 assignable items for the subject kind. Direct user mutations SHALL enforce tenant read access (`TODO(#160)`), and grants SHALL verify target `can_view` on `tenant:{tenant}` when `tenant != ""`. Callers SHALL hold `can_edit` and `permission_type` on `can_edit` types, or `permission_type` on `*/group`.

#### Scenario: Editor grants equal or lower permissions via attenuation
- **WHEN** an authenticated caller with tenant read access holds `can_edit` (and therefore implied `can_view`, but not `can_delete`) on `generic-asset:1` and sends `POST /api/v1/users/{user_id}/permissions` for an eligible `user_id` (holding `can_view` on `tenant:{tenant}` when `tenant != ""`) with `(generic-asset, 1, can_edit)` or `(generic-asset, 1, can_view)`
- **THEN** `serve` enqueues the write operation into `permission_update_work` and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Denying escalation above the caller's own permission
- **WHEN** a caller holds `can_edit` but lacks `can_delete` (or another higher-priority relation) on `generic-asset:1` and attempts to grant or revoke `can_delete` on `generic-asset:1`
- **THEN** `serve` rejects the entire request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying grants and revocations when caller holds only below-baseline access
- **WHEN** a caller holds only `can_view` (lacking baseline `can_edit`) on `generic-asset:1` and attempts to grant or revoke `can_view` on `generic-asset:1`
- **THEN** `serve` rejects the entire request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying grant to a user or role outside a non-empty tenant
- **WHEN** `tenant != ""` and a caller attempts to grant permissions to a `role_id` not active in `tenant` or a `user_id` lacking `can_view` on `tenant:{tenant}`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Revoking permissions after the target user leaves the tenant
- **WHEN** a caller holding `can_edit` and the target `permission_type` revokes direct permissions from a `user_id` that no longer has `can_view` on `tenant:{tenant}`
- **THEN** `serve` validates the caller and payload, enqueues the revocation, and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Denying role permission mutation by non-admin caller
- **WHEN** a caller lacking `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or lacking `assignee` on `role:admin` (when `tenant == ""`) invokes `POST` or `DELETE /api/v1/roles/{role_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Denying direct user permission mutation without tenant read access
- **WHEN** a caller lacking `can_view` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`) invokes `POST` or `DELETE /api/v1/users/{user_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Rejecting empty, oversized, or non-assignable permission payloads
- **WHEN** a caller submits 0 items, more than 50 items, an unknown or unstandardized `resource_type`, a core primitive (`role`, `group`, `service`, `user`), or a relation not assignable to the subject kind
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

### Requirement: Role Permission Listing and Natural-Key Revocation
The service SHALL expose `GET /api/v1/roles/{role_id}/permissions` with cursor pagination (`after`, `page_size`) and filters (`resource_type`, `resource_id`, `permission_type`, `exact`), expanding `permission_type` across implied concentric relations unless `exact=true`, and `DELETE /api/v1/roles/{role_id}/permissions` for 1 to 50 natural-key items. Reads SHALL require tenant read access before role lookup.

#### Scenario: Filtering and paginating permissions granted to a role
- **WHEN** an authenticated caller with tenant read access invokes `GET /api/v1/roles/{role_id}/permissions` for an active role in the target tenant with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters
- **THEN** `serve` returns HTTP `200 OK` with matching permissions ordered by cursor sequence with `next_cursor`

#### Scenario: Hiding role existence from an unauthorized caller
- **WHEN** a caller without tenant read access invokes `GET /api/v1/roles/{role_id}/permissions`
- **THEN** `serve` returns HTTP `403 Forbidden` / gRPC `PermissionDenied` without revealing whether the role exists

#### Scenario: Revoking role permissions by natural key
- **WHEN** an authorized caller invokes `DELETE /api/v1/roles/{role_id}/permissions` with 1 to 50 valid `(resource_type, resource_id, permission_type)` items that pass baseline `can_edit` and attenuation checks
- **THEN** `serve` enqueues the delete operations and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

### Requirement: Direct User Permission Listing and Filtering
The service SHALL expose `GET /api/v1/users/{user_id}/permissions` returning cursor-paginated direct `user:{user_id}` resource grants (excluding `role` `assignee` rows) in the target `tenant` without expanding roles or groups. It SHALL support `resource_type`, `resource_id`, `permission_type` (expanding concentric relations such as `can_edit` across applicable types unless `exact=true`), and `exact` filters.

#### Scenario: User lists own direct permissions
- **WHEN** a caller with `sub == user_id` invokes `GET /api/v1/users/{user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` containing direct resource permissions stored for `user:{user_id}` within the target `tenant`, ordered by cursor sequence with `next_cursor`

#### Scenario: Filtering grantable direct user permissions via can_edit with resource_type
- **WHEN** a caller invokes `GET /api/v1/users/{user_id}/permissions?resource_type=generic-asset&permission_type=can_edit`
- **THEN** `serve` expands `can_edit` to `can_edit` and higher concentric relations (such as `can_delete`) on `generic-asset` and returns matching direct grants

#### Scenario: Filtering grantable direct user permissions via can_edit without resource_type
- **WHEN** a caller invokes `GET /api/v1/users/{user_id}/permissions?permission_type=can_edit`
- **THEN** `serve` resolves `can_edit` across all resource types defining `can_edit` and returns matching direct grants

#### Scenario: Implied concentric relation match versus exact filter mode
- **WHEN** a user holds direct stored `can_delete` on `generic-asset:1` and invokes `GET /api/v1/users/{user_id}/permissions?resource_type=generic-asset&permission_type=can_view`
- **THEN** `serve` returns `generic-asset:1` by default and omits it when `exact=true` is set

#### Scenario: Non-admin caller denied when reading another user's permissions
- **WHEN** a caller invokes `GET /api/v1/users/{other_user_id}/permissions` where `other_user_id != sub` and lacks `can_edit` on `tenant:{tenant}` (when `tenant != ""`) or `assignee` on `role:admin` (when `tenant == ""`)
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Admin reads another user's direct permissions
- **WHEN** an authorized tenant or platform admin invokes `GET /api/v1/users/{other_user_id}/permissions`
- **THEN** `serve` returns HTTP `200 OK` with `other_user_id`'s direct resource permissions within the target `tenant`

### Requirement: Read-Only Direct Group Permission Listing
The service SHALL expose read-only `GET /api/v1/groups/{group_id}/permissions` scoped strictly to `jwt.tenant_id` with `resource_type`, `resource_id`, `permission_type`, and `exact` filters. It SHALL return cursor-paginated direct `group:{group_id}#member` grants, excluding `role` `assignee` rows. Reads SHALL require `can_view` on `group:{group_id}` and reject empty or mismatched tenants. `POST` and `DELETE` SHALL NOT be exposed.

#### Scenario: Filtering and paginating direct permissions granted to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_view` on `group:{group_id}` (directly, via an assigned role, or via contextual `member`) invokes `GET /api/v1/groups/{group_id}/permissions` with optional `resource_type`, `resource_id`, `permission_type`, `exact`, `after`, and `page_size` parameters and no conflicting `tenant` parameter
- **THEN** `serve` returns HTTP `200 OK` with direct `group:{group_id}#member` resource permissions in tenant `"300"` (excluding `role` `assignee` rows) ordered by cursor sequence with `next_cursor`

#### Scenario: Denying unauthorized caller on direct group permissions
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who lacks `can_view` on `group:{group_id}` invokes `GET /api/v1/groups/{group_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Denying direct-grant tenant admin without group permission
- **WHEN** a caller holds a direct `can_delete` or `can_edit` grant on `tenant:"300"` without holding the tenant `admin` system role or `can_view` on `group:{group_id}` and invokes `GET /api/v1/groups/{group_id}/permissions`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` because direct tenant grants do not inherit group permissions (`#179` tracks the open parent-tenant question; tenant admins must hold the tenant `admin` role)

#### Scenario: Rejecting missing jwt.tenant_id or mismatched tenant parameter on group permissions
- **WHEN** a caller invokes `GET /api/v1/groups/{group_id}/permissions` with an empty `jwt.tenant_id` or with `?tenant="400"` while `jwt.tenant_id = "300"`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` before querying PostgreSQL

#### Scenario: Rejecting non-canonical group_id on group permission read
- **WHEN** a caller invokes `GET /api/v1/groups/{group_id}/permissions` with a `group_id` that is not a canonical lowercase UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: User Role Assignment Management
The service SHALL expose `GET /api/v1/users/{user_id}/roles`, `POST /api/v1/users/{user_id}/roles`, and `DELETE /api/v1/users/{user_id}/roles/{role_id}` within the target `tenant`. Assignment and removal SHALL verify an active role and require `can_edit` on `tenant:{tenant}` (or `assignee` on `role:admin` when `tenant == ""`). Only assignment SHALL verify `can_view` on `tenant:{tenant}` for `user_id` when `tenant != ""`; removal SHALL NOT require current tenant membership.

#### Scenario: Assigning an active role to a user
- **WHEN** an authorized admin invokes `POST /api/v1/users/{user_id}/roles` with `role_id` belonging to an active role in the target `tenant` for an eligible `user_id`
- **THEN** `serve` enqueues the role assignment operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a user
- **WHEN** an authorized admin invokes `DELETE /api/v1/users/{user_id}/roles/{role_id}` for an active role in the target `tenant`
- **THEN** `serve` enqueues the role assignment removal and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment after the user leaves the tenant
- **WHEN** an authorized admin invokes `DELETE /api/v1/users/{user_id}/roles/{role_id}` for an active role and the target user no longer has `can_view` on `tenant:{tenant}`
- **THEN** `serve` enqueues the removal and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Listing active persisted roles assigned to a user
- **WHEN** a caller (`sub == user_id` or authorized admin) invokes `GET /api/v1/users/{user_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles persisted in `user_roles` for `user_id` in the target `tenant`

### Requirement: Group Role Assignment Management
`serve` SHALL expose `GET`, `POST`, `DELETE` on `/api/v1/groups/{group_id}/roles` scoped to `jwt.tenant_id` and reject empty or mismatched tenants. Reads SHALL require `can_view` on `group:{group_id}`. Writes SHALL require `can_edit` on `group:{group_id}` and an active `role_id` in `jwt.tenant_id`. `serve` SHALL NOT yet restrict which active role a `can_edit` holder assigns or removes (`#160`), so a tenant `editor` or direct grantee can assign `admin` or remove roles.

#### Scenario: Assigning an active role to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_edit` on `group:{group_id}` (such as a tenant `editor` or direct grantee) invokes `POST /api/v1/groups/{group_id}/roles` with a valid `group_id` and an active `role_id` in tenant `"300"` (including the tenant `admin` role until `#160`)
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` write operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Removing a role assignment from a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_edit` on `group:{group_id}` invokes `DELETE /api/v1/groups/{group_id}/roles/{role_id}` with a valid `group_id` and an active `role_id` in tenant `"300"`
- **THEN** `serve` enqueues the `(group:{group_id}#member, assignee, role:{role_id})` delete operation and returns HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` and `operation_id`

#### Scenario: Rejecting malformed group_id on group assignment
- **WHEN** a caller invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles` with a `group_id` that is not a canonical lowercase UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument` before accessing the work queue

#### Scenario: Denying group role mutation by unauthorized caller or inactive role
- **WHEN** a caller lacking `can_edit` on `group:{group_id}`, or targeting a `role_id` not active in `jwt.tenant_id`, invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

#### Scenario: Group member or admin lists active roles assigned to a group
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who holds `can_view` on `group:{group_id}` (directly, via an assigned role, or via contextual `member`) invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` returns HTTP `200 OK` with cursor-paginated active roles assigned to `group_id` in tenant `"300"`

#### Scenario: Non-member non-admin caller denied when listing group roles
- **WHEN** an authenticated caller with `jwt.tenant_id = "300"` who lacks `can_view` on `group:{group_id}` invokes `GET /api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied`

#### Scenario: Denying direct-grant tenant admin without group edit permission
- **WHEN** a caller holds a direct `can_delete` or `can_edit` grant on `tenant:"300"` without holding the tenant `admin` system role or `can_edit` on `group:{group_id}` and invokes `POST` or `DELETE` on `/api/v1/groups/{group_id}/roles`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` because direct tenant grants do not inherit group permissions (`#179` tracks the open parent-tenant question; tenant admins must hold the tenant `admin` role)

#### Scenario: Rejecting empty jwt.tenant_id or mismatched tenant parameter on group roles
- **WHEN** a caller invokes `GET`, `POST`, or `DELETE` on `/api/v1/groups/{group_id}/roles` with an empty `jwt.tenant_id` or with a `tenant` parameter differing from `jwt.tenant_id`
- **THEN** `serve` rejects the request with HTTP `403 Forbidden` / gRPC `PermissionDenied` and enqueues nothing

### Requirement: Asynchronous Operation Status Inspection
Every queued management mutation SHALL return HTTP `202 Accepted` with `Location: /api/v1/operations/{operation_id}` (or `?tenant={tenant}` when cross-tenant), `operation_id`, and `status = "received"`. `GET /api/v1/operations/{operation_id}` SHALL allow the operation creator or a caller with tenant read access, returning `status` (`received`, `processing`, `completed`, `failed`) and `error` (when `failed`), or `404 Not Found` otherwise.

#### Scenario: Polling an operation queued in the target tenant
- **WHEN** the operation creator or an authenticated caller with tenant read access invokes `GET /api/v1/operations/{operation_id}` for a management operation whose envelope `tenant` matches the caller's target `tenant`
- **THEN** `serve` returns HTTP `200 OK` with `operation_id`, `status`, timestamps, and `error` only when `status` is `failed`

#### Scenario: Completed operation does not expose a stale error
- **WHEN** an operation fails transiently, retries, and completes successfully
- **THEN** `serve` returns `status = "completed"` and an empty `error` field

#### Scenario: Hiding operations from unauthorized callers, other tenants, or unknown IDs
- **WHEN** an authenticated caller who is neither the operation creator nor authorized to read the target `tenant` invokes `GET /api/v1/operations/{operation_id}`, or invokes it for a nonexistent ID, a non-management work row, or a different `tenant`
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`

### Requirement: Canonical Group Identifiers
The `group_id` path parameter on group endpoints SHALL use the canonical lowercase UUID form. Non-canonical UUID spellings SHALL NOT alias a different OpenFGA group object.

#### Scenario: Rejecting a non-canonical group_id path parameter
- **WHEN** a caller invokes a group endpoint with a `group_id` that is an uppercase, braced, URN, or unhyphenated UUID
- **THEN** `serve` rejects the request with HTTP `400 Bad Request` / gRPC `InvalidArgument`

### Requirement: Authorization Service OpenFGA Module and URI-Scoped Route Rules
`authorization-service.fga` SHALL extend core `type role` with `can_delete`, `can_edit`, and `can_view` (`or assignee`). `authorization-service/rules.yaml` SHALL protect the 12 URI-scoped role and group endpoints using `role:{role_id}` and `group:{group_id}` checks without `can_access service:portal` or static `role:admin` rules. Role creation (`PUT /api/v1/roles/{role_id}`) and `GET /api/v1/operations/{operation_id}` SHALL remain excluded until `#193` lands.

#### Scenario: Authorizing URI-scoped role and group routes through ext_authz
- **WHEN** Envoy `ext_authz` evaluates any of the 8 role routes (`/api/v1/roles/{role_id}*`, `DELETE /api/v1/users/{user_id}/roles/{role_id}`) or 4 group routes (`/api/v1/groups/{group_id}*`)
- **THEN** `ext_authz` resolves `can_view`, `can_edit`, or `can_delete` directly on `role:{role_id}` or `group:{group_id}` according to the HTTP method

#### Scenario: Failing closed on excluded non-public routes
- **WHEN** Envoy `ext_authz` evaluates `PUT /api/v1/roles/{role_id}` or `GET /api/v1/operations/{operation_id}` before `#193` lands
- **THEN** `ext_authz` finds no matching route rule and denies the request fail-closed
