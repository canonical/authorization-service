# Design: Standardize `type group` as a First-Class Resource Type

## Context

See `proposal.md` for motivation and scope.

Today `authz/model/core/core.fga` defines `type group` with a single relation, `define member: [user]`. Group membership comes from STS `TokenClaims.groups` and is injected per request as ephemeral contextual tuples `(user:{sub}, member, group:{group_id})`. Four hardcoded guards treat `group` as a non-resource primitive:

1. `permissions.ValidatePersistedObject` (`internal/model/permissions/work.go:112`) rejects every persisted tuple whose `object` begins with `group:`.

2. `ModelInspector.isReservedCoreType` (`internal/model/permissions/model_inspector.go`) hides `group` from `/api/v1/permissions` and rejects `group` in `/api/v1/*/permissions`.
3. `disallowedBackfillTypes` (`internal/service/rules/seeder.go`) rejects `group` in `rules.yaml` `backfill` blocks.
4. `roleGrantObjectTypes` (`internal/service/worker/applier.go`) skips `t == "group"`, so soft-deleting a role skips OpenFGA reads for `role -> group` grants.

On the management API, `/api/v1/groups/{group_id}/{roles,permissions}` uses interim gates (`requireGroupRead` and `requireAdmin`) that check `tenant:{tenant}` or `role:admin` instead of `group:{group_id}` and allow `?tenant=` to override `jwt.tenant_id`.

## Goals / Non-Goals

**Goals:**

- Keep `core/core.fga` minimal (`define member: [user]`) and extend `type group` in `hook-service.fga` with standard concentric `can_delete`, `can_edit`, and `can_view` (`or member`) relations.
- Keep `user -> group` membership strictly ephemeral while allowing persisted `can_view`, `can_edit`, and `can_delete` grants on `group:<id>`.
- Authorize `/api/v1/groups/{group_id}/{roles,permissions}` directly on `group:{group_id}` and isolate queries strictly to `jwt.tenant_id`.
- Enable `hook-service` to own `group` backfill mappings and ensure `DELETED group:<id>` and `DELETE /api/v1/roles/{role_id}` converge cleanly across OpenFGA and PostgreSQL.

**Non-Goals:**

- Changing STS JWT claims or persisting `user -> group` tuples.
- Adding `can_grant`, `can_manage_members`, or write endpoints on `/api/v1/groups/{group_id}/permissions`.
- Implementing role-permission attenuation on group-role assignment (`#160`) or hard-gating group ownership against `authorization_resources`.
- Switching `hook-service/rules.yaml` route rules from `role:admin` before `hook-service` emits group lifecycle events.
- Adding cross-tenant backoffice APIs.

## Architecture Overview

```mermaid
flowchart LR
    Client["Client (STS JWT: sub, tenant_id, groups)"]
    GW["API Gateway (/api/v1/groups*)"]
    Hook["hook-service\n(rewritten to /api/v0/authz/groups*)\nOwns group CRUD & membership"]
    Serve["authorization-service serve\n(/api/v1/groups/{id}/roles & /permissions)\nOwns group#member -> role associations"]
    Worker["authorization-service worker\nBackfill + role/group cleanup"]
    FGA["OpenFGA\ncore: group#member (contextual)\nhook-service.fga: extend type group\n(can_delete -> can_edit -> can_view or member)"]
    PG["PostgreSQL\nroles, group_roles,\nauthorization_tuples,\nauthorization_resources"]

    Client --> GW
    GW -- "Group CRUD & user membership" --> Hook
    GW -- "Group role links & permission read" --> Serve
    Hook -- "CREATED / DELETED group:<id>" --> Worker
    Serve -- "Check can_view / can_edit on group:<id>\n+ contextual (user:sub, member, group:g)" --> FGA
    Serve -- "Read filtered by jwt.tenant_id\nEnqueue group->role writes" --> PG
    Worker -- "Backfill & subject/object delete" --> FGA
    Worker -- "Mirror tuples, group_roles, resources" --> PG
```

## Decisions

### Decision 1: Extend `type group` in `hook-service.fga` instead of editing `core/core.fga`

Add `authz/model/services/hook-service/hook-service.fga` and register it in `authz/model/fga.mod`:

```fga
module hook-service

extend type group
  relations
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit or member
```

**Why:** `core/core.fga` owns only the platform-wide ephemeral subject primitive (`group#member`). `hook-service` owns group lifecycle and CRUD endpoints, so placing management relations in `hook-service.fga` keeps ownership explicit next to `hook-service/rules.yaml`'s `backfill` mapping using OpenFGA schema 1.2 module extensions (mirroring `tenant-service.fga` defining the unscoped `tenant` type in a service module). `ModelInspector` handles `group` dynamically based on whether `can_edit` exists in the compiled model, so `core.fga` stays standalone when loaded without `hook-service.fga`.

**Why `[user, role#assignee]` without `group#member`:** Direct `group#member` on `group` allows self-referential or cyclic group-management chains (`group:A` edits `group:B` edits `group:A`). Omitting `group#member` matches `generic-asset` and still lets groups manage other groups via an assigned role.

**Why `or member` on `can_view` and how to remove it later:** Retaining `or member` preserves current UX where group members read `/api/v1/groups/{id}/{roles,permissions}` without extra tuples. Because `member` is never stored in OpenFGA or PostgreSQL, removing `or member` later requires only a model update (`authz write-model`) with zero data migration once callers hold explicit or backfilled `can_view`.

**Alternatives considered:**
- Adding `can_view`/`can_edit`/`can_delete` directly in `core/core.fga`: Rejected because it couples service-owned group management semantics into the minimal core module.
- Adding `can_manage_members` or `can_grant`: Rejected as unnecessary now; `can_edit` already aligns with `ModelInspector`'s baseline floor and the three built-in role types (`admin`, `editor`, `viewer`).

### Decision 2: Replace `ValidatePersistedObject` with relation-aware `ValidatePersistedTuple`

- Replace `permissions.ValidatePersistedObject(object)` (defined in `internal/model/permissions/work.go`) with `permissions.ValidatePersistedTuple(relation, object)`:


- Rejects `(object = group:*, relation = member)` so `user -> group` membership never enters OpenFGA or `authorization_tuples`.
- Rejects any `group:<id>` object (in `ValidatePersistedTuple`—called by `listen` and `worker`—and `ValidateObject`) whose `<id>` is not a canonical lowercase UUID via `permissions.ValidateGroupUUID`.
- Allows `(object = group:<uuid>, relation != member)` so persisted `can_view`, `can_edit`, and `can_delete` tuples flow through `listen`, `worker`, and `serve`.
- `ValidatePersistedObject` has only two callers (`internal/service/listen/validator.go` and `internal/service/worker/processor.go`); migrate both cleanly and delete the obsolete function.

**Alternatives considered:**
- Special-casing `group` separately in `listen` and `worker`: Rejected because duplicate guards drift apart.

### Decision 3: Make `group` manageable in `ModelInspector` while excluding `group#member`

In `internal/model/permissions/model_inspector.go`:

- Remove `"group"` from `isReservedCoreType` (keep `user`, `role`, `service` reserved).
- Add `isEphemeralRelation(resourceType, relation)` returning `true` for `(resourceType == "group" && relation == "member")`.
- Filter ephemeral relations out of:
  - `extractTypeInfo` direct subject lists (`userAssignable`, `roleAssignable`), so `GET /api/v1/permissions` never lists `group#member` and `ValidateGrant` rejects `(group, member)`.
  - `resolveComputed` / `ResolveImpliedRelations` / `ExpandPermissionType`, so filtering `GET /api/v1/*/permissions?resource_type=group&permission_type=can_view` expands `can_view` to `{can_view, can_edit, can_delete}` and never emits `member` into SQL filters.

**Why:** If `group` lacks `can_edit` in a test model that loads only `core.fga`, `ModelInspector` still excludes `group` automatically because `hasCanEdit` is false. When `hook-service.fga` is loaded, `group` defines `can_edit` and becomes manageable automatically.

### Decision 4: Group endpoint authorization and strict `jwt.tenant_id` scoping

On the four group endpoints in `internal/service/management/grpc.go` and `service.go`:

| Endpoint | Tenant Resolution | OpenFGA Check | Role Check |
|---|---|---|---|
| `GET /api/v1/groups/{group_id}/roles` | Strict `jwt.tenant_id` | `can_view` on `group:{group_id}` | — |
| `GET /api/v1/groups/{group_id}/permissions` | Strict `jwt.tenant_id` | `can_view` on `group:{group_id}` | — |
| `POST /api/v1/groups/{group_id}/roles` | Strict `jwt.tenant_id` | `can_edit` on `group:{group_id}` | Active role in `jwt.tenant_id` |
| `DELETE /api/v1/groups/{group_id}/roles/{role_id}` | Strict `jwt.tenant_id` | `can_edit` on `group:{group_id}` | Active role in `jwt.tenant_id` |


- Introduce a dedicated helper `authStrictTenant(ctx, reqTenant)` (or `resolveStrictTenant`) for the four group endpoints:
  - Rejects empty `c.tokenTenantID` with `codes.PermissionDenied`.
  - Rejects `reqTenant != nil && *reqTenant != c.tokenTenantID` with `codes.PermissionDenied`.
  - Returns `c.tokenTenantID` as the sole tenant filter for PostgreSQL queries (`ListGroupRoles`, `ListDirectPermissions`, `GetActiveRole`, idempotency scope, and enqueued envelope `tenant`).
- Remove `requireGroupRead` and remove the `role:admin` and tenant OpenFGA checks (`requireTenantRead`, `requireAdmin`) from group endpoints.
- Keep `optional string tenant` in `api/proto/v1/management.proto` for wire compatibility; document that mismatched values are rejected.

**Accepted risks / trade-offs:**
- Removing `requireTenantRead` / `requireAdmin` means direct-grant `tenant:{tenant}` admins (including tenant creators who hold direct `can_delete` on `tenant:{tenant}` without the tenant `admin` system role) receive `403` on `/api/v1/groups/{group_id}/*` unless they hold `can_view`/`can_edit` on `group:{group_id}`. Resources do not inherit permissions from parent `tenant` objects in OpenFGA models (`#179` tracks the open parent-tenant design question, and tenant inheritance on OpenFGA models is being dropped). Every tenant admin must hold the tenant's `admin` system role for group management access; a direct-grant tenant creator can assign themselves that role via `POST /api/v1/users/{creator_id}/roles`.
- Removing `requireAdmin` means that until `#160`, a tenant `editor` (or any holder of `can_edit` on `group:{group_id}`, including via direct grants) can assign any active role in `jwt.tenant_id` to that group—including the tenant's `admin` role, escalating to tenant admin—and can remove roles from that group without holding `can_edit` on `tenant:{tenant}`. Role-permission attenuation on role assignments is tracked in `#160`.
- `authorization-service` does not yet validate that `group:{group_id}` belongs to `jwt.tenant_id` via `authorization_resources`; `group` resource tenancy derivation is tracked in `#160`. OpenFGA `can_view`/`can_edit` on `group:{group_id}` is the sole resource gate until `#160`.
- Because `group` is an unscoped type, any registered federated producer may emit non-member `can_*` `PermissionOperation` writes targeting canonical UUID `group:<uuid>` objects (while `group#member` remains blocked at ingestion, worker, and seeder boundaries).
- Each `CREATED` group writes one tuple per tenant role type mapped in `hook-service/rules.yaml`, and `worker` trusts `tenant` from the producer's envelope.

### Decision 5: Worker cleanup for `role -> group` and `DELETED group:<id>`

```mermaid
sequenceDiagram
    participant W as Worker Processor
    participant FGA as OpenFGA
    participant PG as PostgreSQL

    Note over W: DELETED group:g1
    loop Shared page budget (<=100 tuples/page)
        W->>FGA: Read(object="group:g1")
        FGA-->>W: Object-side tuples (can_view/edit/delete)
        W->>FGA: Write(deletes=page)
        W->>PG: MirrorResourceChunk(deletes=page)
    end
    loop For each type T accepting group#member (role, tenant, ...)
        loop Shared page budget (<=100 tuples/page)
            W->>FGA: Read(user="group:g1#member", object="T:")
            FGA-->>W: Subject-side tuples (assignee, grants)
            W->>FGA: Write(deletes=page)
            W->>PG: MirrorResourceChunk(deletes=page)
        end
    end
    W->>PG: DeleteGroupSubjectTuples (DELETE subject authorization_tuples, DELETE group_roles)
    W->>PG: DeleteObjectTuples (DELETE object authorization_tuples)
    W->>PG: RecordResourceProcessed (DELETE authorization_resources, mark processed)
```

1. **Role deletion (`applier.go`):** Include `group` in `subjectGrantObjectTypes(ctx, "role", "role", "assignee")` so soft-deleting a role also reads and deletes `(role:<id>#assignee, can_*, group:<gid>)` tuples in OpenFGA. (`DeleteRoleProjection` in PostgreSQL already deletes all `subject_type = 'role' AND subject_id = $1 AND user_set_subject_relation = 'assignee'` rows.)
2. **Group deletion (`applier.go`, `processor.go`, `permission_work.go`):**
   - Add `ReadGroupSubjectTuples(ctx, groupID string) ([]client.ClientTupleKey, error)` on `openFGAApplier` (and `TupleApplier`), sharing a single cached `ReadAuthorizationModel` lookup (`loadModelTypeDefinitions`) and `subjectGrantObjectTypes` / `readSubjectTuples` helpers with `ReadRoleTuples`.
   - In `drainObjectTuples`: after draining object-side tuples (`ReadObjectTuples(ctx, "group:"+objID)`), when `objType == "group"`, also drain subject-side tuples (`ReadGroupSubjectTuples(ctx, objID)`) under the **same** per-work-row `remainingBatches` page budget, and immediately call `DeleteGroupSubjectTuples(ctx, objID)` so both `DELETED` and `DELETED`-then-`CREATED` (`purgeBeforeWrites`) envelopes sweep `group_roles` and subject-side `authorization_tuples` rows in one transaction.

### Decision 6: Allow `group` in `backfill` and stage `hook-service/rules.yaml`

- Remove `"group"` from `disallowedBackfillTypes` in `internal/service/rules/seeder.go` (keeping `tenant`, `user`, `role`, `service` forbidden) and reject contextual-only `member` on `group` in `ValidateSeedFile`.
- Add `backfill` to `authz/model/services/hook-service/rules.yaml` and bump `revision`:
  ```yaml
  backfill:
    - object_resource_type: group
      role_types:
        admin: [can_delete]
        editor: [can_edit]
        viewer: [can_view]
  ```
- Keep `/api/v0/authz/groups*` route rules in `hook-service/rules.yaml` on `role:admin` in this change so existing deployments do not lose access before `hook-service` emits group lifecycle events.

## Database Schema & Index Verification

**No new SQL migration is required.** Every new query in this change hits an existing index:

| Query | Table | Index Used | Scan Complexity |
|---|---|---|---|
| `DELETE FROM group_roles WHERE group_id = $1` | `group_roles` | `group_roles_pkey (group_id, role_id)` (`00004`) | $O(\text{roles of group})$ |
| `DELETE FROM authorization_tuples WHERE subject_type = 'group' AND subject_id = $1 AND user_set_subject_relation = 'member'` | `authorization_tuples` | `idx_authz_tuples_subject_natural (subject_type, subject_id, user_set_subject_relation)` (`00004`) | $O(\text{subject tuples of group})$ |
| `DELETE FROM authorization_tuples WHERE object_type = 'group' AND object_id = $1` | `authorization_tuples` | `idx_authz_tuples_object_natural (object_type, object_id)` (`00004`) | $O(\text{object tuples of group})$ |
| `DELETE FROM authorization_resources WHERE service = $1 AND object_type = $2 AND object_id = $3` | `authorization_resources` | `authorization_resources_pkey (service, object_type, object_id, tenant)` (`00005`) | $O(1)$ |

## Security, Performance, Observability & Scalability

- **Security:**
  - Persisting `group#member` is blocked at `listen`, `worker`, `seeder` (`ValidateSeedFile`), and `ModelInspector`.
  - Group endpoints enforce `jwt.tenant_id` equality, preventing a caller with `can_view` on `group:X` from probing another tenant's role or permission rows via `?tenant=`.
  - Removing `role:admin` fallback on group endpoints aligns with retiring global `role:admin`; queries filter PostgreSQL projections strictly by `jwt.tenant_id` and OpenFGA authorizes `can_view` or `can_edit` on `group:{group_id}` (group-to-tenant ownership is not verified until `#160`).
  - Residual risks: role-permission attenuation on `AssignGroupRole` (tracked in `#160`), unscoped `group:` writes from registered producers, per-role-type tuple fan-out per `CREATED` group, and trusting `tenant` from the producer envelope.
- **Performance & Scalability:**
  - `openFGAApplier` caches `ReadAuthorizationModel` type definitions once under `typesMu`, serving both role cleanup and group subject cleanup without repeated model reads.
  - `DELETED group:<id>` shares the existing per-row `maxDeleteBatches` budget across object-side and subject-side pages, keeping memory and claim duration bounded regardless of group grant count.
  - Management group checks execute a single OpenFGA `BatchCheck` (1 check item + contextual `groups`), reducing RPC work compared to the prior multi-check `requireGroupRead`.
- **Observability:**
  - Existing Prometheus metrics (`worker` cleanup/resource-event counters, `listen` validation metrics) and `slog` context logging (`*Context`) cover all modified paths; log `group_id` and cleanup phase (`object` vs `subject`) on group deletion errors without logging tokens.

## Migration & Staged Rollout

1. **Stage 1 (This PR + `hook-service` lifecycle emission):**
   - Deploy `authorization-service` with updated OpenFGA model (`authz write-model`) and seeded `hook-service` `group` backfill mapping (`seed`) together with the `hook-service` changes emitting canonical lowercase UUID group IDs (`canonical/hook-service#458`) and `CREATED`/`DELETED` `ResourceLifecycleEvent` messages for `group:<uuid>` (`canonical/hook-service#463`).
   - Existing `hook-service` `/api/v0/authz/groups*` routes keep working under `role:admin`.
   - Group members continue reading `/api/v1/groups/{id}/{roles,permissions}` via `can_view ... or member`.
   - **Breaking change notice:** Callers calling `POST`/`DELETE /api/v1/groups/{id}/roles` must hold `can_edit` on `group:{id}` and supply a JWT with non-empty `tenant_id` matching any `?tenant=` parameter.
2. **Stage 2 (Route flip — follow-up):**
   - Update `hook-service/rules.yaml` `/api/v0/authz/groups/{groupId}*` routes from `role:admin` to `can_view`/`can_edit`/`can_delete` on `group:{groupId}` via `seed` or dynamic gRPC ingestion (`#150`).
