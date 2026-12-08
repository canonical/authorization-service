# Proposal

## Why

`canonical/hook-service` manages user-to-group memberships (`<= 20` unique groups per user). Secure Token Service (STS) embeds those groups inside internal ES256 JWTs using `sts.v1.TokenClaims` (`canonical/secure-token-service#113`). Envoy `Check` passes token groups as ephemeral OpenFGA contextual tuples. This authorizes `user -> group -> role#assignee -> resource` chains without storing `user -> group` tuples in PostgreSQL or OpenFGA.

## What Changes

- Vendor `sts.v1.TokenClaims` in `client/proto/v1/sts/token.proto` and generate `client/v1/sts/token.pb.go`.
- Decode verified STS JWT payloads into `sts.v1.TokenClaims` using `DiscardUnknown: true` (`sub`, `tenant_id`, and `groups`), replacing `{Sub, Org}`.
- Update `authz/model/core/core.fga` to define `group.member: [user]`, define `role.assignee: [user with tenant_match, group#member with tenant_match]`, and remove `owner` from `group` and `role`.
- Build one deduplicated `[]client.ClientContextualTupleKey` slice (`user:{sub} -> member -> group:{g}`) per `ExternalAuthzService.Check` call when `groups` contains valid non-empty IDs, and attach it to every `ClientBatchCheckItem` alongside `user_tenant = claims.GetTenantId()`.

## Non-goals

- Persisting `user -> group` tuples in PostgreSQL or OpenFGA.
- Exposing REST or gRPC endpoints for `group -> role` assignments or `group_roles` projections.
- Synthesizing contextual `tenant` membership tuples from `tenant_id`.

## Capabilities

### New Capabilities
- None.

### Modified Capabilities
- `external-authorization`: Decodes STS JWTs via `sts.v1.TokenClaims`, injects ephemeral `group#member` contextual tuples into OpenFGA `BatchCheck`, and enables `group#member` on `role#assignee` without `owner`.

## Impact

- **Affected packages**: `client/proto/v1/sts`, `client/v1/sts`, `buf.gen.client.yaml`, `authz/model/core`, `internal/service/authz`, `tests/integration/check`, `tests/integration/worker`, `tests/integration/writemodel`.
- **Backward compatibility**: Client protobuf additions and `DiscardUnknown: true` decoding keep existing callers working. Tokens without `groups` send zero contextual tuples, and no embedded rule or code references `group.owner` or `role.owner`.

## Success Metrics

- 100% of unit tests, `authz validate`, and OpenFGA contextual-group integration tests pass with `-race`.
- Requests with STS `groups` entries matching persistent `(group:{g}#member, assignee, role:{r})` and `(role:{r}#assignee, <perm>, <resource>)` chains return `200 OK` without persisted `user -> group` tuples.
- Requests without `groups` allocate zero contextual tuple slices and preserve direct `user` and `user -> role#assignee` authorization.
