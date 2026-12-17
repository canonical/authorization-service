# Design

## Problem Statement

`hook-service` is moving to UUIDv7 group identifiers, but `authorization-service` still accepts any group identifier that passes syntax checks. Non-UUID display names collide across tenants on core `group:<id>` and can trigger `403` denials on every route. Persisted `group_roles` keys are also ambiguous when group IDs are not canonical UUIDs. This change makes group identifiers unambiguous, tenant-safe keys and prevents avoidable authorization failures.

## Context

`ExternalAuthzService` and `RebacManagementService` validate group identifiers taken from `sts.v1.TokenClaims.groups` and from management request paths. Previously both used syntax-only `ValidateGroupID` (now renamed `ValidateSubjectID`) in `internal/model/permissions`. `authorization-service` depends on `hook-service` emitting UUIDv7 group identifiers (`canonical/hook-service#458` / `IAM-2505`). OpenFGA object IDs are case-sensitive, so accepted group UUIDs must be canonical lowercase.

Components referenced:
- `ExternalAuthzService` (`internal/service/authz/external.go`): Envoy ext_authz server; builds contextual tuples via `buildGroupContextualTuples`.
- `RebacManagementService` (`internal/service/management/service.go`, `grpc.go`): ReBAC management API; authenticates callers via `authenticate` and validates path `group_id` via `permissions.ValidateGroupUUID`.
- `permissions` package (`internal/model/permissions/management.go`): owns `ValidateSubjectID`, `ParseRoleUUID`, `CanonicalGroupUUID`, and `ValidateGroupUUID`.
- `group_roles` table (`migrations/00004_rebac_management_schema.sql`): PK on `group_id`.

## Goals / Non-Goals

**Goals:**
- Validate group identifiers as canonical lowercase UUIDs where they enter the system.
- Normalize token group entries to canonical lowercase before building contextual tuples.
- Keep fail-closed behavior and existing metrics (including `invalid_groups_claim` on the external path).
- State concrete edits, rollout, and error contracts so implementation is unambiguous.

**Non-Goals:**
- No tenant-membership validation of groups against `claims.tenant_id`.
- No persistence or schema migration.
- No enforcement of a specific UUID version.
- No migration of persisted `group_roles`/OpenFGA tuples keyed by legacy IDs.
- Ingestion of `group:<id>` tuples is out of scope; ingestion validation is unchanged.
- `AuthorizationCheckService.BatchCheck` (`internal/service/authz/batch_check.go`, `buildCheckContextualTuples`) passes caller-supplied `group:` contextual tuples with syntax validation only and is out of scope.

## Proposed Architecture

```mermaid
flowchart LR
    Token["sts.v1.TokenClaims.groups"] --> CG["CanonicalGroupUUID (permissions)"]
    CG --> Dedup["dedup on canonical key"]
    Dedup --> CTX["group:<canonical> contextual tuples"]
    Path["management path group_id"] --> VG["ValidateGroupUUID (permissions)"]
    VG --> Handlers["grpc handlers (4 sites)"]
    Token --> Auth["authenticate -> normalized caller.groups"]
    Auth --> ReadGate["slices.Contains(canonical, canonical)"]
```

Data flow:
1. Token groups: `CanonicalGroupUUID` parses any parseable UUID and returns canonical lowercase; nil UUIDs are accepted, consistent with `ParseRoleUUID`. Entries are normalized before dedup; the canonical value feeds both the `seen` key and the emitted `Object`. Empty entries are skipped before validation. Invalid entries fail the whole request.
2. Path `group_id`: `ValidateGroupUUID` accepts only canonical lowercase UUIDs (mirroring `ParseRoleUUID`). Four grpc handlers (`grpc.go` ~596, 874, 910, 943) validate via `permissions.ValidateGroupUUID`; invalid values return `400` / `InvalidArgument`.
3. `authenticate` stores normalized lowercase UUIDs in `caller.groups`; the interim read gate compares canonical forms on both sides.
4. OpenFGA receives `group:<canonical>` contextual tuples only.

## Decisions

### Decision 1: Two helpers in `permissions`
- `ValidateGroupUUID(id string) bool`: accepts only canonical lowercase UUIDs (36-character hyphenated RFC 4122/9562 form), implemented as `id == uuid.Parse(id).String()` plus non-empty, mirroring `ParseRoleUUID`. Used for path `group_id` validation.
- `CanonicalGroupUUID(id string) (string, bool)`: accepts standard hyphenated UUIDs in any case, braced `{...}` (requiring both `{` and `}` on 38-character inputs), `urn:uuid:...`, or 32-character unhyphenated hex, and returns the canonical lowercase form. Used for token group entries so upstream variants match persisted lowercase keys.

### Decision 2: Token groups normalized, path groups restricted
- Token groups may arrive in non-canonical casing or spelling from upstream. Normalizing prevents avoidable `403` denials and keeps persisted keys consistent.
- Path `group_id` values are caller-supplied and persisted as keys. Restricting to canonical lowercase keeps stored keys unambiguous, consistent with role IDs.

### Decision 3: Fail-closed error contract
- `ExternalAuthzService` rejects a single invalid group entry with `403` / `invalid_groups_claim` (metric reason + Warn log with subject and tenant) and does not call OpenFGA.
- `RebacManagementService` keeps its existing `401` / `errUnauthenticated` behavior for invalid groups; `invalid_groups_claim` is not reused there. The two services do not share one status code. A verified token carrying a non-UUID group is treated as an unauthenticated/malformed claim (`401`), consistent with existing syntax-error handling; the gateway uses `403` because it is the external authorization boundary.

### Decision 4: Normalize before deduplication
- `authenticate` stores normalized lowercase UUIDs in `caller.groups`, not raw claim values.
- Both `buildGroupContextualTuples` and `buildContextualTuples` use the canonical value for the `seen` key, the dedup check, and the emitted `Object`. Empty entries are skipped before validation.
- `maxContextualGroups` is evaluated on unique canonical entries.

## Alternatives Considered

- **Validate but not normalize**: rejected because uppercase or alternate spellings from upstream would fail closed, causing avoidable `403` denials.
- **Skip invalid entries with Warn log + metric**: rejected in favor of failing closed on the whole request. Skipping bad entries silently drops group memberships and hides upstream claim errors.
- **Normalize in the token parser instead of the permissions layer**: rejected because `ExternalAuthzService` (`internal/service/authz`) and `RebacManagementService` (`internal/service/management`) both consume `TokenClaims.groups`. Placing `CanonicalGroupUUID` in `internal/model/permissions` shares one normalization and validation helper across services without coupling them, while keeping `client/v1/sts` limited to protobuf decoding.
- **Enforce UUID version (v7 only)**: rejected because accepting any valid UUID avoids over-constraining upstream producers and matches role handling.
- **Migrate persisted keys**: rejected per Non-Goals. Orphaned keys are handled via detection and re-seed/accept (see Risks), avoiding a schema migration.

## Risks / Trade-offs

- **BREAKING**: management API callers must supply canonical lowercase UUID `group_id` values.
- Integration and unit test fixtures using `g-eng`, `g-ops`, etc. must move to UUIDs.
- **Hook-service rollout ordering**: strict validation requires `canonical/hook-service#458` to be deployed and emitting UUIDv7 group identifiers before deploying this change. No feature flag gates this check. Sessions minted before `hook-service#458` deploys carry display names and are denied fail-closed until the user signs in again after rollout. Rollback requires reverting this change or rolling back `authorization-service`. The no-`groups` path (Ubuntu One OpenID 2.0) remains unchanged.
- **Orphaned persisted keys**: `group_roles`/OpenFGA tuples keyed by non-canonical or display-name group IDs become orphaned. Detection: query `group_roles` rows whose `group_id` is not a canonical lowercase UUID. Observable symptom: management reads return no roles for previously assigned groups. Decision point: re-seed assignments under UUID keys or accept mismatch. No migration is performed (per Non-Goals). Rollback: revert validation to syntax-based if needed.
- **Trust boundary**: token claims are issued by a trusted STS. Non-canonical spellings are normalized by `CanonicalGroupUUID`; nil UUIDs are accepted, consistent with `ParseRoleUUID`.
- **Collapse semantics**: normalizing braced, URN, and unhyphenated spellings of one UUID collapses them into a single group and a single contextual tuple. This affects dedup counts and metrics; the helper doc comments note this behavior.
- **Forwarded token spelling**: `serve` decides authorization on the normalized id but forwards the original STS JWT, so backends reading `groups` see the original spelling; only `group:<id>` objects use the canonical form.
- **Metrics**: preserved metrics include `invalid_groups_claim` (external path) and existing OpenFGA check histograms. No new metric labels are introduced.
