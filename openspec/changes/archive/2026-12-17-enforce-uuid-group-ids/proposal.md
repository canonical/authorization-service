# Proposal

## Why

This change depends on `canonical/hook-service#458` (not yet merged) to emit UUIDv7 group identifiers, while `authorization-service` still accepts any group identifier that passes syntax checks. Non-UUID display names collide across tenants or fail with `403`. Strict UUID validation prevents cross-tenant collisions and rejects malformed claims deterministically.

## What Changes

- Add `permissions.CanonicalGroupUUID` and `permissions.ValidateGroupUUID` in `internal/model/permissions`.
- `buildGroupContextualTuples` (external) normalizes token groups to canonical lowercase UUIDs and fails closed on non-UUID entries.
- `grpc.go` (management) validates path `group_id` values with `permissions.ValidateGroupUUID`, rejecting non-canonical values. **BREAKING**.
- `buildContextualTuples` (management) normalizes token groups.
- Update `external-authorization` and `rebac-management-api` specs and affected tests.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `external-authorization`: group identifier contract moves from syntax-only to strict UUID validation and lowercase normalization.
- `rebac-management-api`: path `group_id` validation moves to canonical lowercase UUID.

## Impact

Affected packages: `internal/model/permissions`, `internal/service/authz`, `internal/service/management`, and their tests.

## Non-goals

- No tenant-membership validation of groups against `claims.tenant_id`.
- No persistence or migration changes.
- No changes to `hook-service`.
- No enforcement of a specific UUID version.
- No validation changes on Kafka/gRPC ingestion or `AuthorizationCheckService/BatchCheck` for `group:<id>` tuples.

## Success Metrics

- Every `TokenClaims.groups` entry is validated as a UUID and normalized to canonical lowercase form before OpenFGA use.
- Non-UUID entries fail closed with `invalid_groups_claim` on the external authorization path (management returns `401`).
- Unit and integration tests pass with UUID fixtures.
