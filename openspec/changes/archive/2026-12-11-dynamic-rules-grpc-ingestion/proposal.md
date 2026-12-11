# Proposal

## Why

Dynamic route rules require a service redeployment today. The deployment manager needs to apply validated rule changes through the private Kubernetes service endpoint. Phase 1 uses the deployment network boundary for access control. Application-level security is separate design work.

## What Changes

- Add `RuleIngestionService` with `IngestServiceRules` and `GetServiceRules` gRPC RPCs for the deployment manager.
- Accept requests without application credentials. Any caller that can reach the private gRPC endpoint can manage rules for any service slug.
- Return advisory warnings when an incoming rule may overlap another service's active rules. Do not reject on overlap.
- Add `force` to `IngestServiceRules` and `--force` to `authz rules apply` so the deployment manager can overwrite active rules. Force bypasses only the revision check; validation always runs.
- Keep syntax, namespace, live-model validation, rollforward checks, and transactional persistence. Keep `serve`, `listen`, `worker`, `reaper`, and `seed` behavior unchanged.
- Do not add a `can_manage_rules` relation, STS token exchange, OpenFGA authorization check, or `service` metric label to rule ingestion.
- Keep the RPCs off REST and public ingress. Restrict network reachability to the deployment manager through deployment configuration.
- Add `authz rules apply` and `authz rules get` CLI commands without token options.

## Capabilities

### New Capabilities

- `dynamic-rules-ingestion`: Validated gRPC ingestion and retrieval of per-service route rules over a private deployment network, with rollforward defaults, advisory overlap warnings, and explicit forced overwrite.

### Modified Capabilities

- None.

## Impact

- New API: `api/proto/v1/rules.proto` and generated stubs.
- Affected packages: `internal/service/rules`, `internal/repository`, `internal/model/rules`, `internal/metrics`, `server/grpc`, and `cmd/authz`.
- No change to `internal/service/authz`, `internal/service/listen`, `internal/service/worker`, or `authz/model/core/core.fga`.
- Database: add `authorization_rule.match`. Use the existing `federated_service.description` column.
- Future work: Juju integration and application authentication.

## Non-goals

- Application-level authentication, caller audit, or per-service authorization.
- Juju service integration.
- TLS transport.
- Public or REST exposure of rule ingestion.
- Service-side ownership of URL path prefixes across services.

## Success Metrics

- The deployment manager can apply a valid rule set through the private gRPC endpoint without credentials.
- Invalid or stale submissions leave PostgreSQL unchanged unless `force` is set. Validation always runs.
- Path overlaps return warnings and do not block writes.
- A forced apply overwrites the active rule set and returns a warning.
- `seed`, `serve`, `listen`, `worker`, and `reaper` behavior remains unchanged when no dynamic rule write occurs.
- No rule-ingestion RPC is reachable through REST or public ingress.