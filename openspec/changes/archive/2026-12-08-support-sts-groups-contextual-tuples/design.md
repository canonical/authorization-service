# Design

## Context

`ExternalAuthzService` (`internal/service/authz/external.go`) exchanges incoming session cookies (`sts.ExchangeSession`) or Bearer tokens (`sts.ExchangeToken`) for an internal STS JWT. It verifies the JWT signature against `ext_authz_service.jwk_set_url`. It then maps the HTTP request via `ResourceMapper.Map` and calls OpenFGA `BatchCheck`.

Three gaps currently block OIDC group-based authorization:
1. `ExternalAuthzService.extractJWTClaims` unmarshals JWT claims into a local `{Sub, Org}` struct (`json:"org"`), whereas merged `canonical/secure-token-service#113` defines the wire contract in `sts.v1.TokenClaims` (`sub`, `tenant_id`, `repeated string groups`, `u1_sso_id`, `client_id`, `scope`).
2. `authz/model/core/core.fga` defines `group.member: [user with tenant_match]` and `role.assignee: [user with tenant_match]` (plus unused `owner` relations on both), preventing `group#member` assignments on `role` and rejecting unconditioned per-request contextual `group#member` tuples.
3. `ExternalAuthzService.check` populates `tuples[i].Context` on each `ClientBatchCheckItem` but leaves `tuples[i].ContextualTuples` unset.

See `proposal.md` for motivation and scope.

## Goals / Non-Goals

**Goals:**
- Vendor `token.proto` (`sts.v1.TokenClaims`) under `client/proto/v1/sts/` (`package stsv1`) and decode verified STS JWT JSON payloads with `protojson.UnmarshalOptions{DiscardUnknown: true}`.
- Model ephemeral `user -> group` membership (`define member: [user]`) and persistent `user` / `group#member -> role` assignment (`define assignee: [user with tenant_match, group#member with tenant_match]`) in `authz/model/core/core.fga`, removing unused `owner` relations.
- Attach one shared, deduplicated `[]client.ClientContextualTupleKey` slice (`user:{sub} -> member -> group:{g}`) across all `ClientBatchCheckItem`s in `ExternalAuthzService.check` with zero heap allocations when `groups` is empty.

**Non-Goals:**
- Persisting `user -> group` tuples in PostgreSQL or OpenFGA, or adding group/role management endpoints.
- Synthesizing contextual `tenant` membership tuples from `tenant_id`.
- Modifying PostgreSQL schemas (`migrations/`).

## Architecture & Data Flow

```mermaid
flowchart LR
    subgraph Edge["Envoy & STS"]
        REQ["Envoy CheckRequest"]
        STS["STS (ExchangeSession / ExchangeToken)"]
    end

    subgraph Authz["ExternalAuthzService.Check"]
        VER["OidcVerifier.Verify + protojson -> stsv1.TokenClaims"]
        MAP["ResourceMapper.Map -> []ClientBatchCheckItem"]
        CTX["Build deduplicated ContextualTuples (0..20 groups, cap 100)"]
    end

    subgraph FGA["OpenFGA BatchCheck"]
        CG["Contextual: user:{sub} -> member -> group:{g}"]
        PR["Persistent: group:{g}#member -> assignee -> role:{r}"]
        RES["Persistent: role:{r}#assignee -> can_* -> resource:{id}"]
    end

    REQ --> Authz
    Authz -->|"cookie / bearer"| STS
    STS -->|"ES256 JWT (sub, tenant_id, groups)"| VER
    VER --> MAP
    VER --> CTX
    MAP --> FGA
    CTX --> CG --> PR --> RES
```

## Decisions

### Decision 1: Vendored `client/proto/v1/sts/token.proto` and `protojson` Decoding
- **Choice**:
  - Copy `token.proto` (`sts.v1.TokenClaims`) from `canonical/secure-token-service#113` to `client/proto/v1/sts/token.proto` (`option go_package = "github.com/canonical/authorization-service/client/v1/sts;stsv1";`), add `client/proto/v1/sts/token.proto` to `buf.gen.client.yaml`, and generate `client/v1/sts/token.pb.go` via `make protogen-client`.
  - In `ExternalAuthzService.extractJWTClaims`, extract raw verified claims JSON and unmarshal into `stsv1.TokenClaims` with `protojson.UnmarshalOptions{DiscardUnknown: true}`. Fall back to stripping `aud`, `iat`, and `exp` (already verified by `go-oidc`) when an upstream token uses RFC 7519 array `aud` or fractional timestamps.
  - Replace `claims.Org` references in `ExternalAuthzService.check` with `claims.GetTenantId()`.
- **Rationale**: Reuses the existing `client/proto/v1/sts/sts.proto` vendoring pattern without pulling STS server dependencies into `go.mod`. It fixes the `org` vs. `tenant_id` drift and preserves `DiscardUnknown: true` compatibility.
- **Alternatives Considered**:
  - *Hand-maintained Go struct in `external.go`*: Rejected because it already drifted on `org` vs. `tenant_id` and duplicates the protobuf contract.
  - *Importing `github.com/canonical/secure-token-service` in `go.mod`*: Rejected to avoid coupling `authorization-service`'s dependency graph to STS's server dependencies.

### Decision 2: Unconditioned `group.member` and Conditioned `role.assignee` in `core.fga` (Option A)
- **Choice**: Update `authz/model/core/core.fga`:
  ```fga
  type group
    relations
      define member: [user]

  type role
    relations
      define assignee: [user with tenant_match, group#member with tenant_match]
  ```
  Remove `define owner` from `type group` and `type role`, update `worker.Processor` (`internal/service/worker/condition.go`) to attach `tenant_match` per model type restriction (`ConditionRequired` on `role.assignee` even when `multitenancyEnabled` is false, `ConditionDisallowed` on `group.member` and unconditioned relations even when `multitenancyEnabled` is true), and update integration fixtures (`tests/integration/check/`, `tests/integration/worker/multitenancy_test.go`).
- **Rationale**: Groups are global, tenant-agnostic user groupings identified by UUIDv7 (`group.member: [user]`, and direct `group#member` grants on `tenant` in `tenant-service.fga` remain unconditioned). By contrast, `role.assignee` persists assignments against shared global role IDs (such as `role:admin`) and keeps `with tenant_match` to scope a role assignment to its tenant. Making `worker.Processor` inspect the compiled model's type restrictions ensures OpenFGA accepts mixed conditioned (`role.assignee`) and unconditioned (`group.member`, `generic-asset.*`) writes under both multitenant modes.
- **Alternatives Considered**:
  - *Keeping `define member: [user with tenant_match]` on `group` (Option B)*: Rejected because OpenFGA rejects unconditioned contextual tuples on conditioned relations, forcing unnecessary per-tuple condition allocations on every check.

### Decision 3: Single-Allocation Contextual Tuple Slice with Deduplication and Validation
- **Choice**:
  - Add `buildGroupContextualTuples(userSub string, groups []string) ([]client.ClientContextualTupleKey, error)` in `internal/service/authz/external.go`:
    - Return `(nil, nil)` immediately when `len(groups) == 0` or when every entry is `""`.
    - Validate each non-empty group ID without trimming. Reject any entry equal to `*`, longer than 250 bytes (`"group:"` + ID <= OpenFGA's 256-byte object limit), or containing `#`, `:`, whitespace (`unicode.IsSpace`), or control characters (`unicode.IsControl`).
    - Deduplicate group IDs in first-seen order (`hook-service` bounds users to `<= 20` unique groups) with preallocation capped at `min(len(groups), maxContextualGroups)`. Reject unique counts above `maxContextualGroups = 100`.
    - Allocate the tuple slice once (`User: "user:" + userSub`, `Relation: "member"`, `Object: "group:" + g`) and share it across all `ClientBatchCheckItem`s.
  - On validation error, log a warning with verified `subject` and `tenant` (without raw group values) and deny fail-closed (`forbidden("invalid groups claim")` / `invalid_groups_claim`, HTTP `403`) without calling OpenFGA.
- **Rationale**: OpenFGA returns HTTP `400` if `ContextualTuples` contains duplicate keys, invalid object syntax, or more than 100 entries. Validating and deduplicating once avoids OpenFGA errors and allocates nothing on groupless requests.
- **Alternatives Considered**:
  - *Silently truncating at 100 groups*: Rejected because truncation causes non-deterministic authorization denials depending on claim order.

## Cross-Cutting Considerations

- **Security**: Contextual tuples come only from JWKS-verified STS ES256 tokens, never from unverified headers. Malformed or oversized `groups` claims fail closed before OpenFGA execution. Full JWTs and raw claim values are never logged (`AGENTS.md` §2.8).
- **Performance & Scalability**: Groupless tokens allocate zero slices. Non-empty group lists allocate at most `min(len(groups), 100)` elements once per `Check` call.
- **Observability**: `checkOutcome` metrics (`invalid_groups_claim`, `jwt_invalid`, `openfga_denied`, `ok`), `WarnContext` diagnostics on invalid group claims, and `ObserveOpenFGACheck` histograms cover contextual-tuple checks without raising metric cardinality.
- **Migration & Rollout**: `canonical/hook-service#458` (`IAM-2505`) tracks emitting tenant-scoped UUIDv7 group IDs from `hook-service` before `serve` evaluates production tokens carrying `groups` (strict UUID validation in `serve` is tracked in `#156`). Run `authorization-service authz write-model <store-id>` before deploying updated `serve` and `worker` instances with the new `OPENFGA_AUTHORIZATION_MODEL_ID` (breaking change for existing conditioned `group#member` or `owner` tuples in OpenFGA). Persisted writes targeting `object = "group:*"` are rejected at ingestion and in `worker`. No PostgreSQL migrations apply.

## Risks / Trade-offs

- **[Assumption] STS `groups` entries are globally unique, tenant-scoped UUIDv7 identifiers from `hook-service`** -> `authorization-service` expects `hook-service` (`canonical/hook-service#458` / `IAM-2505`) to emit tenant-scoped group UUIDs rather than display names before `serve` handles production tokens carrying `groups`. Until `hook-service` emits UUIDs, any group name containing spaces or OpenFGA delimiters fails closed at `WarnContext` with `403` (`invalid_groups_claim`), and strict UUID validation in `serve` is tracked in `#156`.
- **[Trade-off] Group revocation follows STS token TTL** -> **Mitigation**: STS mints short-lived internal JWTs per `ExchangeSession` call and supports `RevokeUserSessions` for immediate revocation.
- **[Risk] Existing integration tests write `group:g1#member` with `tenant_match`** -> **Mitigation**: Update the integration test fixtures to test `tenant_match` on `role:r1#assignee` (`user` and `group#member`).
