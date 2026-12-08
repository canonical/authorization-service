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
