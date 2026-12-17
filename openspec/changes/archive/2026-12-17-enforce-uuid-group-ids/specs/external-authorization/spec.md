# Spec Delta

## MODIFIED Requirements

### Requirement: OIDC Group Identifier Contract and Rollout Ordering
`hook-service` SHALL emit only tenant-scoped UUIDv7 group IDs (`canonical/hook-service#458`). `serve` depends on that change before strict enforcement and does not verify `claims.tenant_id` membership. `serve` SHALL accept standard, braced, URN, or unhyphenated UUIDs (any version, including nil) and lowercase them before use. Sessions without `groups` resolve solely via `user:<sub_id>`.

#### Scenario: Keying group-to-role tuples by immutable group UUID
- **WHEN** `hook-service` emits tenant-scoped group UUIDs in OIDC tokens and `serve` evaluates a group-assigned role
- **THEN** `serve` matches contextual `(user:<sub_id>, member, group:<group_uuid>)` tuples against persisted `(group:<group_uuid>#member, assignee, role:<role_id>)` grants keyed by group UUID

#### Scenario: Session without groups claim resolves direct user grants only
- **WHEN** an authenticated session (such as Ubuntu One OpenID 2.0) omits `groups`
- **THEN** `serve` injects no contextual group tuples and evaluates OpenFGA checks solely against `user:<sub_id>`

#### Scenario: Normalizing non-canonical UUID spellings in token groups
- **WHEN** an internal STS JWT carries uppercase, braced (`{...}`), `urn:uuid:`, unhyphenated hex, or nil UUID entries in `groups`
- **THEN** `serve` validates and normalizes each entry to canonical lowercase before deduplication and contextual tuple injection

### Requirement: Contextual Group Tuple Injection and Validation
The service SHALL normalize non-empty `groups` entries to canonical lowercase UUIDs and deduplicate them before the 100-group limit. It SHALL attach `(user:<sub_id>, member, group:<group_uuid>)` per unique group to each OpenFGA `BatchCheck` item. It SHALL fail closed (`403 Forbidden`, `Warn` log with `subject` and `tenant`, `invalid_groups_claim` metric) on non-UUID entries or >100 groups.

#### Scenario: Authorizing a request via contextual group-to-role membership
- **WHEN** an STS JWT carries `sub = "u-1"` and `groups = ["11111111-2222-4333-8444-555555555555", "22222222-3333-4444-8555-666666666666"]` with no persisted `user:u-1 -> group` tuple, while OpenFGA stores `(group:11111111-2222-4333-8444-555555555555#member, assignee, role:r-1)` and `(role:r-1#assignee, can_edit, generic-asset:doc-1)`
- **THEN** the service attaches the two contextual tuples in canonical lowercase form on every `BatchCheck` item and permits the request

#### Scenario: Deduplicating repeated group identifiers before BatchCheck
- **WHEN** an internal STS JWT carries duplicate group entries such as `groups = ["11111111-2222-4333-8444-555555555555", "11111111-2222-4333-8444-555555555555"]`
- **THEN** the service emits `(user:<sub_id>, member, group:11111111-2222-4333-8444-555555555555)` once in `ContextualTuples`

#### Scenario: Denying malformed group identifiers or excessive group counts
- **WHEN** an internal STS JWT carries a non-UUID group identifier or more than 100 unique normalized groups
- **THEN** the service logs a warning with `subject` and `tenant` (omitting raw groups), records `invalid_groups_claim`, and denies with HTTP 403 Forbidden before calling OpenFGA
