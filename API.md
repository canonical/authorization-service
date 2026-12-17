# Rule Ingestion API

## Transport and access

`RuleIngestionService` is a gRPC service on the internal `serve` listener (`0.0.0.0:9091`), shared with Envoy `ext_authz` in phase 1.

Phase 1 uses the `authz rules` CLI run inside the pod (from a Juju action or relation) or by a trusted internal operator, with `GRPCRoute` disabled. Callers do not present application credentials. The service performs no authentication or authorization. Because `RuleIngestionService` shares port `9091` with Envoy `ext_authz` and gRPC reflection is enabled unconditionally, any workload that can reach port `9091` can read and rewrite rules for any service slug; this exposure is accepted for phase 1 while `GRPCRoute` remains disabled. Phase 1 has no TLS. Do not expose the endpoint through public ingress or REST.

The REST gateway does not expose these RPCs. Requests to rule-ingestion paths return HTTP 404.

## IngestServiceRules

Validates and applies a complete rule set for one service.

### Request

| Field | Type | Meaning |
|---|---|---|
| `version` | string | Seed-file version. Must be `"1"`. |
| `service` | string | Federated service slug. |
| `revision` | string | Caller-defined revision. Natural sort order applies. |
| `description` | string | Optional service description. |
| `rules` | repeated `RouteRule` | Complete replacement rule set. |
| `dry_run` | bool | Validate without changing stored state. |
| `force` | bool | Bypass only the revision check. Validation still runs. |

`RouteRule` fields:

| Field | Type | Meaning |
|---|---|---|
| `method` | string | HTTP method. |
| `match` | string | Path template, for example `/support/api/{id}`. |
| `priority` | int32 | Rule priority from `-32768` to `32767`. |
| `tuples` | repeated `RuleTuple` | OpenFGA tuple templates. |

`RuleTuple` fields:

| Field | Type | Meaning |
|---|---|---|
| `user_resource_type` | string | User type, for example `user`. |
| `permission` | string | Relation on the object type. |
| `object_resource_type` | string | Object type, for example `support/feature`. |
| `object_resource_id` | string | Static object ID or `{placeholder}`. |

### Response

| Field | Type | Meaning |
|---|---|---|
| `status` | `RuleIngestStatus` | `VALIDATED`, `APPLIED`, or `SKIPPED`. |
| `active_revision` | string | Active revision after the operation. |
| `warnings` | repeated string | Advisory overlap warnings and forced-overwrite notices. |

### Behavior

- Validation runs before any mutation. Syntax, namespace, priority, max rule count (`1000`), and live OpenFGA model checks (including model-derived subject types) apply.
- A newer revision applies. An older revision returns `SKIPPED`. An identical revision with identical content returns `SKIPPED`.
- An identical revision with different content returns `FailedPrecondition` with `google.rpc.ErrorInfo` reason `REJECTED_SAME_REVISION` (no response message).
- `force` replaces the active rule set regardless of revision. When the incoming revision is not newer than the active revision, the response includes a `forced overwrite` warning.
- Potential path overlap with another service returns warnings (capped at 50 with a truncation notice). The service still applies the rule set. Operators own path partitioning.
- Runtime candidate matching (`FindCandidates`) breaks ties deterministically by `segment_count DESC, priority ASC, length(static_prefix) DESC, service slug ASC, CASE WHEN r.match LIKE '%**' THEN 1 ELSE 0 END ASC, match ASC, id ASC`.
- `dry_run` stores nothing. When `force` is false and an active revision exists, it returns `SKIPPED` for an older or identical revision and `FailedPrecondition` (`REJECTED_SAME_REVISION`) for the same revision with different content; otherwise it returns `VALIDATED` and the active revision.

### Errors

| gRPC code | Meaning |
|---|---|
| `InvalidArgument` | Validation failed. `BadRequest` details list all violations. |
| `FailedPrecondition` | Same revision has different content (`ErrorInfo` reason `REJECTED_SAME_REVISION`), or the service has legacy rows with an empty `match`. |
| `Internal` | OpenFGA read, database, or transaction failure. |

## GetServiceRules

Returns the active rule set for one service.

### Request

| Field | Type | Meaning |
|---|---|---|
| `service` | string | Federated service slug. |

### Response

| Field | Type | Meaning |
|---|---|---|
| `version` | string | Seed-file version. |
| `service` | string | Federated service slug. |
| `revision` | string | Active revision. |
| `description` | string | Service description. |
| `rules` | repeated `RouteRule` | Active rules in deterministic order. |

### Errors

| gRPC code | Meaning |
|---|---|
| `NotFound` | No rules exist for the service. |
| `FailedPrecondition` | The service has legacy rows with an empty `match`. Re-seed or re-apply the service rules. |
| `Internal` | Database failure. |

## CLI

```bash
./bin/app authz rules apply -f rules.yaml --grpc-addr localhost:9091 [--service <slug>]
./bin/app authz rules apply -f rules.yaml --grpc-addr localhost:9091 --force
./bin/app authz rules get --service <service> --grpc-addr localhost:9091
./bin/app authz rules get <service> --grpc-addr localhost:9091
```

`apply` prints the status and warnings. `--force` sets the request `force` field. Neither command accepts a token option. `apply` fails before dialing if the YAML file declares a `backfill` section (backfill mappings are applied only by `seed`).