# Proposal

## Why

The ReBAC management API currently returns raw database sequence integers as pagination cursors, which locks clients to internal table ordering. In addition, the OpenFGA model lacks `can_view`, `can_edit`, and `can_delete` relations on `role`, which prevents Envoy route rules from authorizing role endpoints directly from the URI.

## What Changes

- **BREAKING**: Replace raw integer pagination cursors with opaque, versioned, endpoint-scoped `base64url` cursors across all ReBAC management list endpoints.
- Add `authz/model/services/authorization-service/authorization-service.fga` to extend core `type role` with `can_delete`, `can_edit`, and `can_view` (`or assignee`), mirroring `hook-service.fga` (`group`).
- Allow manageable `role` relations (`can_delete`, `can_edit`, `can_view`) in permission grants and backfill rules while keeping `role#assignee` blocked from direct permission endpoints and backfill.
- Add `authz/model/services/authorization-service/rules.yaml` with `role` backfill mappings and Envoy route rules for the 12 URI-scoped `role:{role_id}` and `group:{group_id}` management endpoints.
- Add route-coverage tests to verify `rules.yaml` stays aligned with `api/proto/v1/management.proto`.

## Non-goals

- Moving tenant parameters into the URI path (tracked in `#192`).
- Exposing role creation (`PUT`/`POST /api/v1/roles`) or `GET /api/v1/operations/{operation_id}` publicly, or adding `{jwt.tenant_id}` substitution to `TupleResolver` (tracked in `#193`).
- Gating management routes on `can_access` for `service:portal` or `service:authorization-service`.
- Adding a `/api/v1/me/roles` endpoint or migrating platform-admin `role:admin` rules (`#157`).

## Capabilities

### New Capabilities

_(None — this change extends existing capabilities.)_

### Modified Capabilities

- `rebac-management-api`: Require opaque versioned pagination cursors, allow manageable `role` relations (`can_delete`, `can_edit`, `can_view`) while keeping `role#assignee` blocked, and define Envoy route rules for URI-scoped role and group endpoints.
- `resource-event-backfiller`: Allow manageable `role` relations in `backfill` rules (while keeping `role#assignee` blocked) and configure `authorization-service` role backfill mappings.

## Success Metrics

- 100% of ReBAC management list endpoints emit opaque `base64url` cursors and reject raw integers or cross-endpoint cursors with `400 Bad Request`.
- All 12 URI-scoped role and group endpoints pass `authz validate` and route-coverage tests without static `role:admin` or `service:portal` rules.
- `openspec validate --all --strict` and `go test -short -race ./...` pass with zero failures.

## Impact

- Affected packages: `authz/model/services/authorization-service/`, `internal/service/management/`, `internal/service/rules/`, `internal/service/worker/`, `internal/repository/`, and `tests/integration/management/`.
