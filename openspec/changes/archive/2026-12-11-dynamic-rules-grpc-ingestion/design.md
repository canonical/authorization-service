# Design

## Context

See `proposal.md` - Why. The `serve` process already hosts internal gRPC services. It also has STS and OpenFGA machinery for Envoy external authorization. Phase 1 deliberately does not reuse that machinery for rule ingestion.

The deployment manager is the sole intended dynamic writer. It reaches the Kubernetes Service through a private, access-controlled network path. Callers do not present application credentials. The deployment controls which clients can reach the endpoint.

## Goals / Non-Goals

**Goals:**

- Expose validated, rollforward-only rule ingestion and retrieval on the private gRPC endpoint.
- Make the deployment network boundary the only access-control mechanism in phase 1.
- Keep existing ext_authz, permission-ingestion, worker, and seed behavior unchanged.
- Keep the CLI usable by operators that have network access, without credential distribution.
- Record enough request information for operations without inventing a caller identity.

**Non-Goals:**

- Application-level authentication or per-service authorization.
- Juju service integration.
- Public or REST exposure of rule ingestion.
- Service-side ownership of URL path prefixes across services.
- A new OpenFGA relation or authorization model for rule ingestion.

## Architecture

```mermaid
flowchart LR
    DM[Deployment Manager] -->|gRPC over private network<br/>no application credentials| GRPC[RuleIngestionService]
    GRPC -->|validate syntax and namespace| V[Validation]
    GRPC -->|read type and relation definitions| FGA[(OpenFGA)]
    GRPC -->|transactional upsert and rollforward| PG[(PostgreSQL)]
    GRPC -->|structured result logs and metrics| OBS[Observability]
```

OpenFGA is read only for live-model validation. Rule ingestion does not send authorization checks to OpenFGA.

## Decisions

### 1. Service Definition: Standalone Proto Without REST Bindings

- **Decision**: Define `RuleIngestionService` in a new `api/proto/v1/rules.proto` with no `google.api.http` annotations. Register it only on the internal gRPC server in `server/grpc/server.go`. Do not register it in `server/rest/gateway.go`.
- **Rationale**: The deployment manager uses gRPC. REST exposure would add an unintended public attack surface.
- **Alternatives considered**:
  - Add the RPCs to `AuthorizationService`. Rejected because it couples route-rule administration to the ext_authz service and its generated gateway.
  - Add REST annotations. Rejected because no REST consumer exists.
- **Generated artifacts**: `generate_unbound_methods=true` can still produce gateway stubs and OpenAPI entries for a proto without annotations. Commit the complete `make protogen` output, or explicitly exclude this proto from those plugins. Verify that the REST gateway returns 404 for both RPCs.

### 2. Access Control: Deployment Network Boundary Only

- **Decision**:
  - Do not require or evaluate application credentials for `IngestServiceRules` or `GetServiceRules`.
  - Do not call STS, the OIDC verifier, or OpenFGA authorization checks for rule ingestion.
  - Expose `RuleIngestionService` on the existing internal gRPC server address/port alongside Envoy `ext_authz` in phase 1; application-level authorization will be added in a subsequent phase.
  - Allow any caller that reaches the internal gRPC endpoint to manage rules for any service slug. Do not add public ingress or REST routes.
  - Make the deployment manager responsible for path partitioning across services. The service does not reject a rule only because another service uses the same path.
- **Rationale**: The deployment manager is the sole dynamic writer. It must first obtain access to the Kubernetes cluster and the private Service. This model avoids coupling the first delivery to an unresolved identity and authorization design.
- **Alternatives considered**:
  - STS authentication plus OpenFGA `can_manage_rules` or `role:admin`: rejected for phase 1. It requires caller identities, grants, and rollout steps before the deployment manager can write. It also mixes service administration with user and tenant identity.
  - Juju integration credentials: deferred to phase 2. The relation and credential model does not exist yet.
  - A shared static token: rejected. It still requires application credential distribution and rotation, and it does not identify the caller.
- **Consequences**: Any caller that reaches the endpoint can read and replace every service's rules. Syntax, namespace, live-model validation, and default rollforward checks protect against malformed and stale writes. They do not protect against a malicious caller with network access.

### 3. Rollforward Revision Comparison and Forced Overwrite

- **Decision**: Accept an incoming rule set when its revision sorts after the active revision. Skip it when the revisions are equal and the content is identical. Reject it when the incoming revision sorts before the active revision, or when the revision is equal but the content differs. Reuse `CompareRevision` in `internal/service/rules/seeder.go`.
  - Add an optional `force` flag to `IngestServiceRules`. When `force` is true, replace the active rule set regardless of revision and store the incoming revision. Return `APPLIED` and a `forced overwrite` warning.
  - `force` bypasses only the revision check. Validation always runs first.
  - The `seed` command has no force option.
- **Rationale**: One comparison function keeps `seed` and dynamic ingestion consistent. The deployment manager needs an explicit way to take precedence over seed-written rules.
- **Alternatives considered**:
  - Last-write-wins with timestamps. Rejected because clock skew and retries can overwrite newer rules.
  - A writer-ownership column that limits force to seed-written rules. Rejected because it adds schema and policy for an admin-only setup. `force` overwrites whatever is active, including another dynamic writer.
- **Writer coexistence**: The deployment manager is the sole dynamic writer. The `seed` command remains the deployment-time writer. A higher seed revision can replace dynamic rules. The deployment manager can use `force` to take precedence. Document both behaviors in `authz/model/services/README.md`.

### 4. Validation: Reuse Existing Seed Validation and Live Model Check

- **Decision**: Run the same syntax and semantic validation used by `seed validate` and `authz validate`, then run `CrossValidateRulesWithTypeRelations` against the live OpenFGA type-relation map.
  - Keep syntax, priority, namespace, and tuple checks in `ValidateSeedFile`.
  - Keep live type and permission checks in `CrossValidateRulesWithTypeRelations`.
  - Make offline `CrossValidateRulesWithModel` delegate to the same implementation.
  - Run validation before any database mutation.
- **Rationale**: One validation path prevents `seed`, `authz validate`, and gRPC ingestion from drifting apart.
- **Namespace meaning**: Namespace validation constrains rule content. It does not authorize a caller or reserve URL paths for a service.
- **Alternatives considered**: Validate only at `seed` time. Rejected because dynamic writes bypass `seed`.

### 5. Path Overlap Warnings: Advisory, Never Blocking

- **Decision**: After validation and before apply, compare incoming rules with active rules of other services. Return warnings in `IngestServiceRulesResponse.warnings`.
  - Report exact `(method, match)` collisions.
  - Report potential overlaps when methods are equal and the candidate-lookup metadata shows that one rule can match paths under the other rule's static prefix with a compatible segment count.
  - Identify both service slugs and rule indexes or match templates.
  - Apply the rule set even when warnings exist.
- **Rationale**: The deployment manager owns path partitioning, but operators need visibility into likely conflicts. The existing static-prefix and segment-count metadata catches common template and wildcard conflicts without a regex-intersection engine.
- **Deterministic tie-breaking**: Because overlapping rules remain allowed, `FindCandidates` orders candidate rules by `segment_count DESC, priority ASC, length(static_prefix) DESC, s.slug ASC, r.match ASC, r.id ASC`. Re-ingesting colliding rules (which generates new random UUIDs) never flips the winning rule, and literal paths beat parameterized paths at equal segment count and priority.
- **False positives**: The static-prefix check can warn when the final path expressions do not overlap. Treat warnings as advisory. Do not reject.
- **Alternatives considered**:
  - Reject overlapping rules (or add a unique index on `(method, match, priority)`). Rejected because it prevents zero-downtime route handoff between services and still leaves template/wildcard/literal collisions needing deterministic ordering.
  - Exact-only warnings. Rejected because templates and wildcards would hide common conflicts.

### 6. Concurrency: Row Lock Per Service

- **Decision**: In a single transaction, upsert the `federated_service` row, lock it with `SELECT ... FOR UPDATE`, read the active revision, validate, delete existing rule and tuple rows, insert the new rule set, and commit.
- **Rationale**: Concurrent writers for one service serialize. A failed write rolls back without affecting readers. The upsert also covers first-time service creation.
- **Alternatives considered**:
  - PostgreSQL advisory locks. Rejected because row locks need no extra key namespace.
  - Optimistic concurrency with a version column. Rejected because the row lock is simpler and already covers insertion.
- **Lock scope**: The lock covers one service. Cross-service path conflicts are outside the transaction and are the deployment manager's responsibility.

### 7. CLI: `authz rules apply` and `authz rules get`

- **Decision**: Add `authz rules apply --grpc-addr <host:port> --service <slug> --file <path> [--force]` and `authz rules get --grpc-addr <host:port> --service <slug>`. Do not add token or TLS options. `apply` reads the YAML or JSON seed file, converts it to the protobuf request, calls `IngestServiceRules`, and prints the structured status and warnings. `get` calls `GetServiceRules` and prints the seed-file representation.
- **Rationale**: The deployment manager uses gRPC directly. The CLI gives operators and CI a scriptable path that uses the same network trust boundary.
- **Alternatives considered**:
  - Token flags and STS exchange: deferred with the application authentication design.
  - TLS flags: deferred. Phase 1 uses a private network path only.
  - A separate `rules validate --remote` command. Rejected because the existing local `authz validate` already covers syntax.
- **Transport**: The deployment must provide the private network path. This change does not add TLS or public listeners. Do not use the endpoint across an untrusted network.

### 8. Observability: Result-Only Metrics and Request Logs

- **Decision**:
  - Add `authz_rule_ingest_total{result}` with result values `applied`, `skipped`, `validated`, `invalid`, and `error`. Do not add a `service` label or a `denied` result.
  - Log request ID, service slug, revision, result, warning count, and gRPC peer address. Do not log a caller subject because the request has no authenticated identity. Do not log complete rule payloads at info level.
- **Rationale**: A caller-controlled service slug must not create metric labels. Request ID and peer address support operations without false caller attribution.
- **Alternatives considered**:
  - A `service` label with an `unknown` fallback. Rejected because validated but arbitrary slugs would still create unbounded label values.
  - Log a caller subject from a token. Rejected because phase 1 has no token.

### 9. Audit Identity: Out of Scope for an Admin-Only Setup

- **Decision**: Phase 1 assumes an admin-only setup performed once. Do not add caller identity, audit records, or a caller identity field. Use request ID and peer address for operational correlation only. Track application authentication, caller identity, audit, and any future authorization model in a separate GitHub issue.
- **Rationale**: A client-supplied identity field would be spoofable and would look like an authentication mechanism. An audit record without a verified identity would give false assurance.
- **Alternatives considered**: Optional `client_id` metadata. Rejected for phase 1 because it adds no verified identity.

## Data Model

Migration `00006_add_authorization_rule_match.sql` adds this column:

```sql
ALTER TABLE authorization_rule ADD COLUMN match TEXT NOT NULL DEFAULT '';
```

- `federated_service.description` is an existing column. It stores the optional human-readable description from the seed file.
- `authorization_rule.match` stores the match path template. Existing rows receive an empty string.
- Existing rows with an empty `match` are legacy rows. `GetServiceRules` returns `FailedPrecondition` for them until the caller re-seeds or re-applies the service rules. This prevents an invalid empty match from entering a round-trip.
- `federated_service.tenant` remains `NULL` in this phase. The change adds no tenant ownership or writer-ownership column.

## Failure Modes

| Failure | Behavior |
|---|---|
| PostgreSQL unavailable | Return `Internal`. Do not mutate state. |
| OpenFGA read fails during validation | Return `Internal`. Do not mutate state. |
| Syntax or namespace violation | Return `InvalidArgument` with all violations. Do not mutate state. |
| Live model does not contain a type or permission | Return `InvalidArgument` with violations. Do not mutate state. |
| Stale revision | Return `FailedPrecondition` with `SKIPPED`. Keep active rules. |
| Equal revision, different content | Return `FailedPrecondition` with `REJECTED_SAME_REVISION`. Keep active rules. |
| Forced overwrite | Replace active rules regardless of revision. Return `APPLIED` and a `forced overwrite` warning. Validation still runs. |
| Potential path overlap | Return warnings and apply the rule set. Never reject on overlap alone. |
| Legacy row with empty `match` | `GetServiceRules` returns `FailedPrecondition`. Re-seed or re-apply the service rules. |
| Concurrent writers for one service | Serialize on the row lock. One writer applies; the others observe the new revision. |
| Caller cannot reach the private endpoint | Connection fails before the RPC. The deployment owns this control. |
| Request has no credentials | Process normally. Missing credentials are not an error in phase 1. |

## Security Considerations

- Network reachability is the only access-control boundary. The deployment must restrict it to the deployment manager. Do not expose the gRPC endpoint through public ingress or REST.
- Any caller that reaches the endpoint can read and replace rules for every service. Treat every reachable client as a trusted rule administrator.
- The deployment manager owns path partitioning across services. The service returns advisory warnings for likely conflicts. It does not reserve path prefixes or arbitrate conflicts.
- Validation and rollforward protect against accidents. They do not stop a malicious caller that has network access.
- `force` lets any reachable caller replace the active rule set, including seed-written rules. Use it deliberately.
- Phase 1 assumes an admin-only setup. It has no verified caller identity or audit trail. Use request ID and peer address for operational correlation.
- OpenFGA access is read-only for model validation. Rule ingestion adds no authorization checks and no `can_manage_rules` relation.
- Phase 1 has no TLS. Use a private network path only. Do not expose the endpoint across an untrusted network.

## Performance, Observability, and Scalability

- Each ingestion performs one OpenFGA model read, one transaction, and a bounded set of inserts. Rule count bounds transaction size.
- The row lock serializes writers for one service only. Different services can ingest concurrently.
- Metrics: `authz_rule_ingest_total{result}`, plus the existing gRPC server metrics. The metric has no caller-controlled labels.
- Logs include `request_id`, `service`, `revision`, `result`, `warning_count`, and `peer`. They exclude caller subject, complete rule payloads, tokens, and cookies.
- `GetServiceRules` reads the active rule set by service slug and is read-only.

## Migration Plan

1. Run `migrate up` to add `authorization_rule.match`.
2. Establish the private network path from the deployment manager to the Kubernetes Service. Verify that no public ingress or REST route exposes rule ingestion. Do not route the endpoint across an untrusted network.
3. Deploy the service with the new gRPC endpoint.
4. Re-seed or re-apply services that have legacy rows with an empty `match`.
5. Verify that a request without credentials succeeds from the deployment manager, overlap warnings appear for a known conflict, `force` overwrites seed-written rules, and the REST gateway returns 404 for both RPCs.
6. Roll back by redeploying the previous image. The additive columns remain safe. Re-seed the previous embedded rules if required.

## Open Questions

- In phase 2, will Juju integration add identity only, or will it also restrict which integrated applications can call the endpoint? The second option is integration-level authorization and needs a separate decision.