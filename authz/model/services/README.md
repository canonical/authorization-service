# Authorization-service Federation Guide & Rules Validation

This guide provides the complete set of instructions, restrictions, and validation requirements for teams wishing to federate their service with **Authorization-service**. 

When submitting a Pull Request for federation onboarding, your configuration must comply with the rules outlined below to ensure it can be parsed, compiled, and resolved deterministically.

---

## 1. Structure of a Federation Pull Request

According to the [.github/PULL_REQUEST_TEMPLATE/federation_onboarding.md](file:///home/barco/GolandProjects/authorization-service/.github/PULL_REQUEST_TEMPLATE/federation_onboarding.md) template, a federation onboarding PR must contain three critical file changes:

1. **`authz/model/fga.mod`**
   Must be updated to include your new service module so OpenFGA can compile the global authorization model.
2. **`authz/model/services/<service-slug>/<service-slug>.fga`**
   The OpenFGA module contribution containing your domain-specific types, relations, and authorization model logic.
3. **`authz/model/services/<service-slug>/rules.yaml`**
   The authoritative routing and permission mapping rules for your endpoints (reconciled dynamically by Authorization-service on database startup or via seed command).

---

## 2. Character Restrictions & Naming Conventions

To prevent parsing anomalies and security issues, Authorization-service enforces strict syntactic rules on route matches, placeholders, and tuples.

### Route Match Paths (`match`)
- **Prefix**: Every path pattern must start with a leading slash `/` (e.g., `/api/v1/invoices`).
- **Whitespace**: No spaces or tab characters are allowed anywhere in the match path.

### Path Placeholders (`{paramName}`)
- **Format**: Dynamic path placeholders must be enclosed in single curly braces (e.g., `{invoiceId}`).
- **Well-Formed & Balanced**: Curly braces must be properly opened and closed. 
  - Nested curly braces are strictly prohibited (e.g., `{nested{param}}` is invalid).
  - Unmatched braces (e.g., `{param` or `param}`) are invalid.
- **Allowed Characters**: Placeholder names can only contain alphanumeric characters and underscores:
  - `[a-zA-Z0-9_]`
- **Uniqueness**: A placeholder name must be unique within a single match pattern. For example:
  - `/api/v1/groups/{groupId}/members/{groupId}` is **invalid** (duplicate placeholder `groupId`).
  - `/api/v1/groups/{groupId}/members/{memberId}` is **valid**.

### Terminal Wildcards (`**`)
- The terminal wildcard pattern `**` represents "any remaining suffix path".
- **Terminal Constraint**: If a wildcard `**` is present in a match path, it must be the **final construct** of the pattern.
- **No Suffix Segments**: No segments, characters, or trailing slashes are allowed after `**`:
  - `/api/v1/admin/**` is **valid**.
  - `/api/v1/admin/**/reports` is **invalid**.
  - `/api/v1/**/items/{itemId}` is **invalid**.

### Service Scoping & Type Namespacing (`serviceSlug/type`)
To isolate authorization models and resource types to a specific service scope and prevent naming collisions across federated services, Authorization-service relies on the `serviceSlug/type` nomenclature supported by OpenFGA model syntax.

#### Service Slugs
- **Assignment**: Service slugs are proposed by teams during Pull Request onboarding. Any naming collisions or adjustments are addressed and resolved during the PR review process.
- **Namespace Boundary**: The `serviceSlug` acts as the primary namespace preventing collisions across federated services (e.g., `dummy`).

#### Scoped vs. Unscoped OpenFGA Types
- **Unscoped OpenFGA Types**: The core module (`authz/model/core/core.fga`) defines global, unscoped types: `user`, `group` (`member: [user]`, extended by `authz/model/services/hook-service/hook-service.fga` with `can_delete`, `can_edit`, and `can_view ... or member`), `role` (`assignee: [user, group#member]`, extended by `authz/model/services/authorization-service/authorization-service.fga` with `can_delete`, `can_edit`, and `can_view ... or assignee`), `generic-asset`, and `service`. During Envoy `Check`, `serve` injects STS `TokenClaims.groups` as ephemeral contextual `(user:<sub>, member, group:<gid>)` tuples so federated resources accepting `[user, role#assignee]` resolve group-assigned roles without persisting `user -> group` tuples (persisted `(group:*, member)` writes and non-UUID `group` objects are rejected at ingestion and in `worker`).
- **Scoped OpenFGA Types**: Services define domain-specific OpenFGA types scoped with their `serviceSlug` (e.g., `dummy/testGroup`, `dummy/domainAdmin`) for their internal domain logic.
- **Multitenancy Scope**: When multitenancy is enabled, the nomenclature extends to include the tenant identifier as a prefix:
  - `tenantX/dummy/testGroup`
- **Model Rollout Ordering**: `canonical/hook-service#458` (`IAM-2505`) tracks emitting tenant-scoped group UUIDs from `hook-service` (required before `serve` evaluates production tokens carrying `groups`; strict UUID validation in `serve` is tracked in `#156`). Publish `core.fga` and service `.fga` updates with `./bin/app authz write-model <store-id>` before deploying `serve` and `worker` instances configured with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.

#### ReBAC Management API (Phase 1)

`authorization-service` exposes the ReBAC management API (`/api/v1/*`) on `serve`, enforcing STS Bearer JWT authentication, contextual `groups`, and handler-level payload inspection (`can_edit` baseline floor + caller `permission_type` attenuation on resource grants, `can_edit` on `tenant:{tenant}` or global `role:admin` for user/role mutations, `can_view`/`can_edit` on `group:{group_id}` for group endpoints, plus tenant read access and target `can_view` checks on direct user grants pending `#160`). Reserved core types (`user`, `service`) and membership relations (`role#assignee`, `group#member`) are excluded from `GET /api/v1/permissions` and rejected on `POST`/`DELETE` under `/api/v1/{roles,users}/{id}/permissions`, while manageable `role` and `group` relations (`can_delete`, `can_edit`, `can_view`) and legacy `*/group` types appear in `/permissions`. `authz/model/services/authorization-service/rules.yaml` protects the 12 URI-scoped role and group routes directly via `role:{role_id}` and `group:{group_id}` checks and declares `role` backfill mappings (`admin: [can_delete]`, `editor: [can_edit]`, `viewer: [can_view]`). Roll out `authz write-model`, `seed`, and `backfill --service authorization-service` before enabling Envoy routing for `/api/v1/*`. Tenant-scoped collection, user, catalog, role-creation, and operations routes remain excluded until `#193` adds `{jwt.tenant_id}` substitution to `TupleResolver`. Standardizing remaining federated `.fga` resource types on the `can_edit` baseline and priority hierarchy is tracked in `#162` and `#163`.

Rollout for the management schema (`migrations/00004_rebac_management_schema.sql`: `roles`, `user_roles`, `group_roles`, decomposed `authorization_tuples`, `permission_update_work.request_hash`, `permission_update_work.cleanup_role_id`):
1. Run `./bin/app migrate` to apply the schema before deploying new binaries.
2. Publish the updated model with `./bin/app authz write-model <store-id>` and seed with `./bin/app seed`.
3. Deploy `worker` and `serve` with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.
4. Track route-level `rules.yaml` design (`#159`) and `service:authorization-service` `can_access` portal bootstrap onboarding (`#158`) before enabling mesh route gating for `/api/v1/*`.

Group endpoints (`GET /api/v1/groups/{group_id}/{roles,permissions}` and `POST`/`DELETE /api/v1/groups/{group_id}/roles`) authorize directly against `group:{group_id}` (`can_view` for reads, including contextual `member`, and `can_edit` for writes) and enforce strict `jwt.tenant_id` scoping. `condition tenant_match` was removed with PR #149 (resolving canonical/authorization-service#154).

#### Event Topic ACLs & Ingestion Validation
- **Topic Write Isolation**: Each federated service will have an ACL granting write access strictly to a single event topic matching `permissions.<serviceSlug>`. Meanwhile, Authorization-service maintains read access to all available service topics following this slug-based nomenclature.
---

## 3. Tuple Validation & Classification

Every authorization rule contains a list of `tuples`. For each tuple, the `objectResourceId` is classified dynamically to determine if it is **static** or **dynamic**.

### Dynamic `objectResourceId` (Variables)
- **Definition**: An `objectResourceId` is classified as **dynamic** if and only if it is enclosed in curly braces `{...}` in the YAML file (e.g., `objectResourceId: "{invoiceId}"`).
- **Capture Group Mapping**: A dynamic `objectResourceId` is only valid if its enclosed name exactly matches a named placeholder defined in the route `match` path.
  - Match: `/api/v1/invoices/{invoiceId}` $\rightarrow$ Tuple ID: `{invoiceId}` (**valid**).
  - Match: `/api/v1/invoices/{invoiceId}` $\rightarrow$ Tuple ID: `{customerId}` (**invalid** - no such placeholder).
- **Wildcard Constraint**: If the match path contains a terminal wildcard `**` but does not contain any other placeholder elsewhere in the path (e.g., `/api/v1/admin/**`), you **cannot** use a dynamic `objectResourceId`. It must be static because there is no capture group available to resolve it at runtime.

### Static `objectResourceId` (Literals)
- **Definition**: Any `objectResourceId` that is **not** enclosed in curly braces is classified as **static** (e.g., `objectResourceId: "global"`, `objectResourceId: "id"`).
- **No Mapping Required**: Static resource IDs are treated as literal constants and do not need to match any capture group in the path.

---

## 4. Automatic Validation & Seeding Pipeline

When your PR is merged, or when running the seeding pipeline locally, the **Authorization-service Seeder** processes files using the following strict pipeline:

```mermaid
graph TD
    A[rules.yaml Pushed] --> B[Validate File Metadata]
    B --> C[Validate Rules & Path Syntax]
    C --> D[Classify & Validate Tuple IDs]
    D --> E{Validation Passes?}
    E -- No --> F[Reject Seed / PR Fails]
    E -- Yes --> G[Fetch Current DB Revision]
    G --> H{YAML Revision > DB Revision?}
    H -- No --> I[Skip Seeding - Already Up-To-Date]
    H -- Yes --> J[Atomically Replace Rules & Tuples]
```

### Validation Phase
1. **Metadata Check**: Verifies that `version: "1"` is declared, and both `service` slug and `revision` are non-empty.
2. **Duplicate Rules**: Ensures there is no duplicate combination of `method` and `match` (e.g., two rules for `GET /api/v1/status`).
3. **Duplicate Tuples**: Validates that all tuples within a single rule are unique to prevent redundant DB rows.
4. **Path & Placeholders**: Parses each match path, runs syntactic checks on curly braces and wildcards, and ensures dynamic tuples have corresponding capture groups.
5. **Namespace Alignment**: Verifies that all scoped-permission tuples belong strictly to the service's own namespace (`serviceSlug`), rejecting cross-namespace declarations.

### Natural Revision Comparison & Atomic Seeding
If the file validation succeeds:
1. Authorization-service queries the database for the current revision registered for your `service` slug.
2. It compares the YAML's `revision` with the database's revision using **Natural Version Comparison** (supporting numerical components, alpha/beta tags, and release candidates safely, e.g., `2026.07.24.1 > 2026.07.24.0`, or `rc-2 > rc-1`).
3. **Seeding Action**:
   - If the new revision is **lexicographically/numerically greater** than the current one, Authorization-service opens a transaction, removes all previous rules for your service, compiles the new routes, and inserts them atomically.
   - If the revision is equal or lesser, Authorization-service gracefully skips your service without raising an error.

---

## 5. Recommended Local Verification

Before submitting your PR, it is highly recommended to validate your configuration files locally using the Authorization-service CLI tool:

### Build Authorization-service
```bash
make build
```

### Route Rules Validation (No environment or DB required)
To validate the syntax and structure of the `rules.yaml` files, you can use the `seed validate` command. Both `seed validate` and `seed --dry-run` are completely independent of environment configurations or active databases.

To validate files in a custom physical directory:
```bash
./bin/app seed validate --dir authz/model/services
```

To validate embedded rules:
```bash
./bin/app seed validate
```

Example output:
```json
{"time":"2026-07-29T11:03:08.628088638+02:00","level":"INFO","msg":"Starting route rules validation"}
{"time":"2026-07-29T11:03:08.628158476+02:00","level":"INFO","msg":"Scanning for embedded route rules"}
{"time":"2026-07-29T11:03:08.628304697+02:00","level":"INFO","msg":"Validating rules file","path":"services/dummy/rules.yaml","service":"dummy","revision":"2026.07.24.1"}
{"time":"2026-07-29T11:03:08.628343658+02:00","level":"INFO","msg":"Validation succeeded","path":"services/dummy/rules.yaml","service":"dummy","revision":"2026.07.24.1"}
{"time":"2026-07-29T11:03:08.628350313+02:00","level":"INFO","msg":"Validation completed successfully"}
```

> [!TIP]
> You can also use `./bin/app seed --dry-run` which behaves identically and is also fully independent of environment variables and configurations.

### Full Authorization Model & Route Rules Validation (No environment, DB, or OpenFGA required)
To validate the modular OpenFGA model (`fga.mod` and `*.fga`), detect orphan `.fga` files not listed in `fga.mod`, validate `rules.yaml` syntax and scoped namespace alignment (`<serviceSlug>/<type>`; 3-segment multitenant types removed in #154), and cross-check every `rules.yaml` tuple against the compiled OpenFGA model:

To validate embedded model and rules:
```bash
./bin/app authz validate
```

To validate a custom physical directory containing `fga.mod` and `services/`:
```bash
./bin/app authz validate --dir authz/model
```

> [!TIP]
> `./bin/app authz write-model --dry-run` (optionally with `--dir <path>`) runs the exact same offline validation pipeline without requiring a `<store-id>` or OpenFGA configuration.


---

## 6. Roles-Only `backfill` Mappings & `ResourceLifecycleEvent` Ingestion

Federated services can declaratively map resource types to built-in `role_types` (`admin`, `editor`, `viewer`) in `rules.yaml` so `worker` automatically grants role permissions when resources are created and purges all tuples when resources are deleted.

### `rules.yaml` `backfill` Block

Add an optional `backfill` section (supporting both `snake_case` and `camelCase` keys) to `authz/model/services/<service-slug>/rules.yaml`:

```yaml
backfill:
  - object_resource_type: support/ticket
    role_types:
      admin:
        - can_delete
      editor:
        - can_edit
      viewer:
        - can_view
```

**Validation & Ownership Rules (`seed validate` & `authz validate`):**
- **Roles-Only**: `backfill` accepts `role_types` keys in `{"admin", "editor", "viewer"}` with non-empty, duplicate-free relation lists. Single-user (`actor_permission`) or group templates are not allowed in `backfill`; producers that need creator-specific grants emit standard `PermissionOperation` items alongside `ResourceLifecycleEvent` in the same `PermissionUpdateEnvelope`.
- **Reserved Types Excluded**: Container and core system types (`tenant`, `user`, `service`), `group#member`, and `role#assignee` cannot be declared in `backfill`. Tenant container ownership is granted directly to the creator rather than backfilled across tenant roles. Core types `group` (`hook-service`) and `role` (`authorization-service`) are manageable (`can_delete`, `can_edit`, `can_view`) via their respective service `.fga` modules.
- **Namespace & Model Assignability**: Scoped types must match `<serviceSlug>/<type>`, every mapped `object_resource_type` must exist in the compiled OpenFGA model, and every listed relation must accept `role#assignee`.
- **Single-Service Ownership**: Only one federated service may declare `backfill` mappings for any given `object_resource_type` (including unscoped resource types such as `generic-asset`). Both `authz validate` and PostgreSQL (`role_type_mappings`) reject duplicate ownership across services.
- **Revision Gating**: `seed` compares `authorization_rule.revision` and `role_type_mappings.revision` independently inside the same transaction so route-only updates (e.g., dynamic gRPC rule ingestion) do not block backfill mapping updates, while clearing prior mappings when `backfill` is omitted at a newer revision.

### `ResourceLifecycleEvent` Ingestion Contract
Publish `PermissionUpdateEnvelope` messages (`permissions.<serviceSlug>` Kafka topic or gRPC `PermissionIngestionService`) with `resource_events`:

> [!IMPORTANT]
> **Rolling-upgrade rollout order:** Upgrade all `listen` and `worker` replicas to a version supporting `resource_events` (field 10) **before** producers start emitting `ResourceLifecycleEvent` entries. Older `listen` instances reject envelopes with only `resource_events`, and older `worker` instances ignore field 10 and mark the row processed without backfilling.

- `op: RESOURCE_EVENT_OP_CREATED`, `object: "<type>:<id>"` (at most `100` `resource_events` per envelope; `object` at most `256` bytes; optional `envelope.tenant` defaulting to `""`):
  1. Checks whether `<service>` owns `<type>` in `role_type_mappings`. If unmapped, `worker` logs a warning, increments `authz_worker_resource_events_total{op="created_unmapped_skipped"}`, skips expansion **without** recording the resource in `authorization_resources` (so `backfill` replay and later unmapped `DELETED` events do not reach it; tracked in #182), and still applies any bundled `PermissionOperation` entries in the same envelope.
  2. Idempotently ensures tenant system roles (`admin`, `editor`, `viewer`) exist and are linked via `role_role_types`.
  3. Expands `roles -> role_role_types -> role_types -> role_type_mappings` (capped at `10,000` expanded writes per work row) and writes unconditioned `(role:<uuid>#assignee, <relation>, <object>)` tuples to OpenFGA (chunked into sequential batches of at most `100` tuples, mirroring each committed chunk into PostgreSQL) and `authorization_tuples`.
  4. Tracks `(tenant, service, object_type, object_id)` in `authorization_resources`.
- `op: RESOURCE_EVENT_OP_DELETED`, `object: "<type>:<id>"`:
  1. Verifies `<service>` owns `<type>` in `role_type_mappings` or owns `(tenant, service, object_type, object_id)` in `authorization_resources` (cross-service deletes fail permanently).
  2. Deletes every tuple whose **object** is `object` from OpenFGA and `authorization_tuples` across all tenant labels (backfilled role permissions and manual grants written via `/api/v1/*`, bounded to `1,000` pages of `100` tuples per claim with `object_delete_incomplete` retry) and removes matching `authorization_resources` entries for `(service, object_type, object_id)`. For `group:<uuid>`, `worker` also drains subject-side `group:<uuid>#member` tuples under the same shared page budget and removes matching `group_roles` and subject-side `authorization_tuples` rows; generic resource subject/userset cleanup for other types remains out of scope (#183).

### Staged `group` Resource Type Rollout (`#153`)
`hook-service` owns `type group` via `authz/model/services/hook-service/hook-service.fga` and maps `group` (`admin: [can_delete]`, `editor: [can_edit]`, `viewer: [can_view]`) in `hook-service/rules.yaml`. Roll out changes in two stages before flipping `/api/v0/authz/groups*` route rules:
1. **Stage 1 (`authorization-service` model, backfill config, and `hook-service` lifecycle emission)**: Deploy `authz write-model` and `seed` so `group` permissions (`can_delete`, `can_edit`, `can_view`) and backfill mappings exist while `/api/v0/authz/groups*` route rules stay on `role:admin`, and roll out the `hook-service` changes enforcing canonical lowercase UUID group IDs (`canonical/hook-service#458`) and emitting `CREATED`/`DELETED` `ResourceLifecycleEvent` messages for `group:<uuid>` (`canonical/hook-service#463`).
2. **Stage 2 (`hook-service` route flip)**: Once `hook-service` emits `group` lifecycle events, update `/api/v0/authz/groups/{groupId}*` rules in `hook-service/rules.yaml` from `role:admin` to `can_view`/`can_edit`/`can_delete` on `group:{groupId}` via `seed` or dynamic gRPC ingestion (`#150`).

### Operator Backfill Replay (`backfill` CLI)
After updating a service's `backfill` mappings and running `seed`, replay the updated rules across existing live resources in `authorization_resources`:
```bash
./bin/app backfill --service <service-slug> [--tenant <tenant>] [--batch-size 25] [--run-id <id>]
```
This streams tracked resources grouped by `(tenant, object_type)` and enqueues chunked idempotent `CREATED` rows into `permission_update_work` for `worker` to apply. Pass a fresh `--run-id` to re-enqueue batches after fixing a failed run at the same mapping revision.

---

## 7. Dynamic Rule Ingestion over gRPC

Operators and Juju charm actions/relations can validate, apply, and inspect route rules at runtime against `serve` (`RuleIngestionService` on gRPC `:9091`) via the `authz rules` CLI without restarting `authorization-service`.

### Access model

Phase 1 runs `RuleIngestionService` on the shared internal gRPC listener (`0.0.0.0:9091`) alongside Envoy `ext_authz`, with `GRPCRoute` disabled and no public ingress or REST exposure. Callers do not present application credentials, and the service performs no authentication or authorization for rule ingestion.

Because port `9091` is shared with `ext_authz` and gRPC reflection is enabled unconditionally, **any workload that can reach port `9091` can list the service, read every service's rules, and replace any service's rules (including with `--force`)**. This exposure is accepted for phase 1 while `GRPCRoute` remains disabled; application-level authorization is phase 2. Phase 1 has no TLS, so run the CLI inside the pod (`localhost:9091`) or over a private network path only.

Operators own path partitioning across services. The service returns advisory warnings (capped at 50) when an incoming rule may overlap another service's active rules. Warnings do not block the write. When overlapping rules match an incoming request, `FindCandidates` breaks ties deterministically by `segment_count DESC, priority ASC, length(static_prefix) DESC, service slug ASC, CASE WHEN r.match LIKE '%**' THEN 1 ELSE 0 END ASC, match ASC, id ASC`.

### CLI examples

```bash
# Dry-run validate against the live OpenFGA model
./bin/app authz rules apply -f authz/model/services/<service>/rules.yaml --dry-run --grpc-addr localhost:9091

# Apply rules (rollforward by default)
./bin/app authz rules apply -f authz/model/services/<service>/rules.yaml --grpc-addr localhost:9091

# Overwrite the active rule set, including seed-written rules
./bin/app authz rules apply -f authz/model/services/<service>/rules.yaml --grpc-addr localhost:9091 --force

# Inspect active rules for a service (positional arg or --service flag)
./bin/app authz rules get <service> --grpc-addr localhost:9091
./bin/app authz rules get --service <service> --grpc-addr localhost:9091
```

`apply` prints the ingestion status and any overlap warnings. `--force` bypasses only the revision check. Validation always runs. If the YAML file declares a `backfill:` section, `authz rules apply` fails before dialing and directs the operator to `seed` (backfill parity in `RuleIngestionService` is tracked in #185).

### Seed and dynamic writers

`seed` remains the deployment-time writer. Dynamic ingestion and `seed` both use the same natural revision comparison, with one behavioral difference: `seed` skips any service whose file revision is equal to or lower than the stored revision without comparing content (logging the skipped service and revisions), whereas `IngestServiceRules` rejects a same-revision content change with `FailedPrecondition` (`REJECTED_SAME_REVISION`).

- If dynamic ingestion advances `authorization_rule.revision` above the embedded `rules.yaml` revision, later `seed` runs skip updating that service's route rules (and, for services that have not yet seeded `role_type_mappings`, also skip initial `backfill` insertion until `file.Revision >= ruleRev`).
- A higher `seed` revision can replace dynamic rules.
- Operators can use `authz rules apply --force` to overwrite seed-written or newer dynamic rules.

### Legacy rows

The migration adds `authorization_rule.match` with an empty default. It cannot reconstruct the original path template for existing rows. `GetServiceRules` returns `FailedPrecondition` for these rows until the service is re-seeded or re-applied.

### Rollout sequence

1. Run `authz-service migrate up` to add `authorization_rule.match`.
2. Verify that `GRPCRoute` is disabled and no public ingress or REST route exposes rule ingestion.
3. Deploy the updated `serve` instances.
4. Re-seed or re-apply services that have legacy rows with an empty `match`.
5. Verify credential-free `authz rules` CLI access inside the pod, overlap warnings, forced overwrite, and REST 404 responses.

Juju service integration and application-level authentication are phase 2.
