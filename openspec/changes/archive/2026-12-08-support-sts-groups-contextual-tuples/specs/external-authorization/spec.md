# Spec Delta

## MODIFIED Requirements

### Requirement: Uniform OpenFGA Authorization Policy Enforcement
The external authorization service SHALL extract `sub`, `tenant_id`, and `groups` from the internal STS JWT via `sts.v1.TokenClaims`. The service SHALL enforce OpenFGA relationship checks using the `user:<sub_id>` subject format without privilege bypass.

#### Scenario: Authorized machine client
- **WHEN** STS mints an internal JWT with `sub` matching the machine client ID and OpenFGA evaluates that `user:<sub_id>` holds the required relation on the target resource
- **THEN** the service permits the request and returns an Envoy `OkHttpResponse`

#### Scenario: Unauthorized machine client (Zero-Bypass)
- **WHEN** STS mints an internal JWT for a machine client ID and no OpenFGA relation permits `user:<sub_id>` for the target resource
- **THEN** the service denies the request with HTTP 403 Forbidden and metric reason `openfga_denied`

## ADDED Requirements

### Requirement: STS TokenClaims Decoding
The external authorization service SHALL decode verified internal STS JWT payloads into `sts.v1.TokenClaims` with `DiscardUnknown: true` while tolerating RFC 7519 array `aud` and fractional `iat`/`exp` values. Envoy `Check` SHALL treat `claims.tenant_id` as observability-only, while `MULTITENANCY_ENABLED` only checks `matchedRule.Tenant` and gates `tenant` log population until removed in `#137`.

#### Scenario: Token without groups tolerates unknown claims and RFC 7519 timestamps
- **WHEN** STS mints an internal JWT with `sub = "u-1"`, no `groups` claim (or only empty entries), unknown future claims, array `aud`, or fractional `iat`/`exp`
- **THEN** the service decodes `sts.v1.TokenClaims` without error, leaves `ContextualTuples` empty on `BatchCheck` items, and evaluates direct checks normally

#### Scenario: Propagating tenant_id into OpenFGA check context
- **WHEN** STS mints an internal JWT containing `tenant_id = "canonical"`
- **THEN** the service sets `user_tenant = "canonical"` alongside `tenant_enabled` in each `BatchCheck` item's `Context`

### Requirement: OIDC Group Identifier Contract and Rollout Ordering
`hook-service` SHALL emit only UUIDv7 identifiers of groups belonging to the session's `tenant_id` (`canonical/hook-service#458` / `IAM-2505`). `serve` does not yet verify that `groups` entries are UUIDs or belong to `claims.tenant_id`: until `#156`, `serve` accepts any entry passing its syntax/length/count checks. Sessions without `groups` (such as Ubuntu One OpenID 2.0) resolve solely via `user:<sub_id>`.

#### Scenario: Keying group-to-role tuples by immutable group UUID
- **WHEN** `hook-service` emits tenant-scoped group UUIDs in OIDC tokens and `serve` evaluates a group-assigned role
- **THEN** `serve` matches contextual `(user:<sub_id>, member, group:<group_id>)` tuples against persisted `(group:<group_id>#member, assignee, role:<role_id>)` grants keyed by group UUID

#### Scenario: Session without groups claim resolves direct user grants only
- **WHEN** an authenticated session (such as Ubuntu One OpenID 2.0) omits `groups`
- **THEN** `serve` injects no contextual group tuples and evaluates OpenFGA checks solely against `user:<sub_id>`

### Requirement: Contextual Group Tuple Injection and Validation
The external authorization service SHALL attach one contextual tuple `(user:<sub_id>, member, group:<group_id>)` per unique non-empty `groups` entry to each OpenFGA `BatchCheck` item. It SHALL fail closed (`403 Forbidden`, `Warn` log with `subject` and `tenant`, `invalid_groups_claim` metric) when any entry equals `*`, exceeds 250 bytes, contains `#`, `:`, whitespace, or control characters, or exceeds 100 unique non-empty groups.

#### Scenario: Authorizing a request via contextual group-to-role membership
- **WHEN** an STS JWT carries `sub = "u-1"`, `tenant_id = "canonical"`, and `groups = ["g-eng", "g-ops"]`, no `user:u-1 -> group:g-eng` tuple exists in OpenFGA, and OpenFGA stores `(group:g-eng#member, assignee, role:r-1)` with `tenant_match` (`tenant = "canonical"`) plus `(role:r-1#assignee, editor, generic-asset:doc-1)`
- **THEN** the service attaches `(user:u-1, member, group:g-eng)` and `(user:u-1, member, group:g-ops)` as contextual tuples on every `BatchCheck` item and permits the request

#### Scenario: Deduplicating repeated group identifiers before BatchCheck
- **WHEN** an internal STS JWT carries duplicate group entries such as `groups = ["g-eng", "g-eng"]`
- **THEN** the service emits `(user:<sub_id>, member, group:g-eng)` once in `ContextualTuples` so OpenFGA accepts the `BatchCheck` request

#### Scenario: Denying malformed group identifiers or excessive group counts
- **WHEN** an internal STS JWT carries a group identifier equal to `*`, longer than 250 bytes, or containing `#`, `:`, whitespace, or control characters, or carries more than 100 unique non-empty groups
- **THEN** the service emits a warning log with the verified `subject` and `tenant` (without raw group values), records metric reason `invalid_groups_claim`, and denies the request with HTTP 403 Forbidden before calling OpenFGA

### Requirement: Core Group-to-Role Assignment Model Without Owner
The `core` authorization model (`authz/model/core/core.fga`) SHALL define unconditioned `member: [user]` on `type group` and unconditioned `assignee: [user, group#member]` on `type role`, omitting `owner` from both types. Static `role:admin` remains a platform-wide bootstrap role granting cross-tenant access on static rules until replaced (`#157`).

#### Scenario: Compiling and validating the core group-to-role model offline
- **WHEN** an operator runs `authz validate` against the embedded authorization model and service route rules
- **THEN** compilation and cross-validation succeed with unconditioned `group.member` and unconditioned `role.assignee` (`user` and `group#member`)

### Requirement: Ephemeral Core Group Memberships Without Persistence
Memberships of core `type group` SHALL remain ephemeral contextual tuples and SHALL NOT be persisted. Ingestion validation and the async worker SHALL reject operations targeting object type `group`, leaving `group:<id>#member` subjects (on `role#assignee` and direct `tenant` grants in `tenant-service.fga`) as the only persisted references to core `group`.

#### Scenario: Rejecting persisted writes targeting core type group
- **WHEN** an ingestion envelope or worker row contains a write or delete operation whose target object has core type `group`
- **THEN** ingestion validation and the async worker permanently reject the operation without applying it to OpenFGA
