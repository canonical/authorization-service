# external-authorization Specification

## Purpose

Provides Envoy external authorization (`ext_authz`) supporting dual authentication for human session cookies and machine client credentials tokens, exchanging them for internal STS JWTs and enforcing OpenFGA fine-grained authorization.

![Authorization Service Architecture (Dark Mode)](../../../.archify/architecture-authorization-service-20261008-154500/visual-check/authorization-service.visual-check.2048x1320.dark.png)

## Requirements

### Requirement: Dual Credential Extraction and Authentication Dispatch
The external authorization service SHALL inspect incoming Envoy `CheckRequest` headers and dispatch authentication strictly based on whether a single valid credential format is provided.

#### Scenario: User session cookie credential present
- **WHEN** an incoming request contains a `Cookie` header containing a `session_id` cookie and no `Authorization: Bearer` header
- **THEN** the service dispatches to the user session flow and exchanges the session cookie with STS

#### Scenario: Machine Bearer token credential present
- **WHEN** an incoming request contains an `Authorization: Bearer <token>` header and no `session_id` cookie
- **THEN** the service dispatches to the machine credential flow and forwards the raw token to STS `ExchangeToken` without edge signature verification

#### Scenario: Conflicting credentials present
- **WHEN** an incoming request contains both an `Authorization: Bearer <token>` header and a `session_id` cookie
- **THEN** the service denies the request with HTTP 400 Bad Request and metric reason `conflicting_credentials`

#### Scenario: Missing authentication credentials
- **WHEN** an incoming request contains neither an `Authorization: Bearer` header nor a `session_id` cookie
- **THEN** the service denies the request with HTTP 401 Unauthorized and metric reason `no_credentials`

### Requirement: Delegated Bearer Token Exchange Without Edge Verification
The external authorization service SHALL NOT perform cryptographic signature or issuer verification on incoming Bearer access tokens, but SHALL forward the raw token directly to the Secure Token Service via `ExchangeToken`.

#### Scenario: Forwarding raw Bearer token to STS
- **WHEN** an incoming request carries an `Authorization: Bearer <token>` credential
- **THEN** the service forwards the raw token directly in `stsv1.ExchangeTokenRequest` to STS without inspecting or verifying its cryptographic signature or issuer

#### Scenario: Upstream token rejected by STS
- **WHEN** STS returns an unauthenticated or invalid token error during `ExchangeToken`
- **THEN** the service denies the request with HTTP 403 Forbidden and metric reason `sts_exchange_failed`

### Requirement: Secure Token Service Token Exchange
The external authorization service SHALL exchange credentials with the Secure Token Service (STS) for a short-lived internal STS JWT signed with ES256.

#### Scenario: Exchanging machine Bearer token
- **WHEN** an incoming Bearer token is provided
- **THEN** the service calls STS `ExchangeToken` RPC with the raw upstream Bearer token and receives an internal STS JWT

#### Scenario: Exchanging user session cookie
- **WHEN** a user session cookie is provided
- **THEN** the service calls STS `ExchangeSession` RPC with the session cookie value and receives an internal STS JWT

#### Scenario: STS exchange failure
- **WHEN** STS returns an error during session or token exchange
- **THEN** the service denies the request with HTTP 403 Forbidden and metric reason `sts_exchange_failed`

### Requirement: Uniform OpenFGA Authorization Policy Enforcement
The external authorization service SHALL extract `sub`, `tenant_id`, and `groups` from the internal STS JWT via `sts.v1.TokenClaims`. The service SHALL enforce OpenFGA relationship checks using the `user:<sub_id>` subject format without privilege bypass.

#### Scenario: Authorized machine client
- **WHEN** STS mints an internal JWT with `sub` matching the machine client ID and OpenFGA evaluates that `user:<sub_id>` holds the required relation on the target resource
- **THEN** the service permits the request and returns an Envoy `OkHttpResponse`

#### Scenario: Unauthorized machine client (Zero-Bypass)
- **WHEN** STS mints an internal JWT for a machine client ID and no OpenFGA relation permits `user:<sub_id>` for the target resource
- **THEN** the service denies the request with HTTP 403 Forbidden and metric reason `openfga_denied`

### Requirement: Internal JWT Injection in Envoy OkResponse
The external authorization service SHALL inject the internal STS JWT into the `Authorization: Bearer <sts_jwt>` header of the Envoy `OkHttpResponse` for both user and machine flows.

#### Scenario: Downstream header injection
- **WHEN** an authorization decision evaluates to allowed for either user session or machine credential flow
- **THEN** the service returns an Envoy `OkHttpResponse` containing the `Authorization: Bearer <sts_jwt>` header to be forwarded to upstream services

### Requirement: Authentication Observability and Metrics
The external authorization service SHALL observe and record authentication type (`cookie`, `client_credentials`, `none`) and stage latencies across all authorization decisions.

#### Scenario: Recording authentication type and outcome
- **WHEN** an external authorization check completes
- **THEN** the service records metric counters indicating the authentication type (`cookie`, `client_credentials`, or `none`), the outcome (`allow`, `deny`, `error`), and the terminal reason

#### Scenario: Recording stage latencies
- **WHEN** authorization processing takes place
- **THEN** the service observes durations for STS token exchange partitioned by exchange type (`session` vs `token`), resource mapping, and OpenFGA check

### Requirement: STS TokenClaims Decoding
The external authorization service SHALL decode verified internal STS JWT payloads into `sts.v1.TokenClaims` with `DiscardUnknown: true` while tolerating RFC 7519 array `aud` and fractional `iat`/`exp` values. Envoy `Check` SHALL treat `claims.tenant_id` as observability-only without multitenancy gating.
#### Scenario: Token without groups tolerates unknown claims and RFC 7519 timestamps
- **WHEN** STS mints an internal JWT with `sub = "u-1"`, no `groups` claim (or only empty entries), unknown future claims, array `aud`, or fractional `iat`/`exp`
- **THEN** the service decodes `sts.v1.TokenClaims` without error, leaves `ContextualTuples` empty on `BatchCheck` items, and evaluates direct checks normally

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

### Requirement: Core Group-to-Role Assignment Model Without Owner
The `core` authorization model (`authz/model/core/core.fga`) SHALL define unconditioned `member: [user]` on `type group` and unconditioned `assignee: [user, group#member]` on `type role`, omitting `owner` from both types. Static `role:admin` remains a platform-wide bootstrap role granting cross-tenant access on static rules until replaced (`#157`).

#### Scenario: Compiling and validating the core group-to-role model offline
- **WHEN** an operator runs `authz validate` against the embedded authorization model and service route rules
- **THEN** compilation and cross-validation succeed with unconditioned `group.member` and unconditioned `role.assignee` (`user` and `group#member`)

### Requirement: Ephemeral Core Group Memberships Without Persistence
Core `type group` `member` relations SHALL stay ephemeral contextual tuples and SHALL NOT be persisted. Ingestion and `worker` SHALL reject persisted `(group:*, member)` operations and non-UUID `group:<id>` targets. Persisted `can_view`, `can_edit`, and `can_delete` grants on `group:<uuid>` and `group:<uuid>#member` subjects SHALL be allowed.

#### Scenario: Rejecting persisted writes targeting core type group
- **WHEN** an ingestion envelope or worker row contains a write or delete operation targeting `(group:*, member)` or a non-UUID `group:<id>` object
- **THEN** ingestion validation and the async worker permanently reject the operation without applying it to OpenFGA
