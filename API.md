# Rule Ingestion API

## Transport and access

`RuleIngestionService` is a gRPC service on the internal `serve` listener. The default port is `9091`.

Phase 1 uses the private deployment network as the only access-control boundary. Callers do not present application credentials. The service performs no authentication or authorization. Any caller that can reach the private endpoint can manage rules for any service slug. The deployment must restrict reachability to the deployment manager. The service has no TLS in phase 1. Do not expose the endpoint through public ingress or REST.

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
| `status` | `IngestStatus` | `VALIDATED`, `APPLIED`, or `SKIPPED`. |
| `active_revision` | string | Active revision after the operation. |
| `warnings` | repeated string | Advisory overlap warnings and forced-overwrite notices. |

### Behavior

- Validation runs before any mutation. Syntax, namespace, priority, and live OpenFGA model checks apply.
- A newer revision applies. An older revision returns `SKIPPED`. An identical revision with identical content returns `SKIPPED`.
- An identical revision with different content returns `FailedPrecondition`.
- `force` replaces the active rule set regardless of revision. The response includes a `forced overwrite` warning.
- Potential path overlap with another service returns a warning. The service still applies the rule set. The deployment manager owns path partitioning.
- Runtime candidate matching (`FindCandidates`) breaks ties deterministically by `segment_count DESC, priority ASC, length(static_prefix) DESC, service slug ASC, match ASC, id ASC`.
- `dry_run` returns `VALIDATED` and the active revision. It stores nothing.

### Errors

| gRPC code | Meaning |
|---|---|
| `InvalidArgument` | Validation failed. `BadRequest` details list all violations. |
| `FailedPrecondition` | Same revision has different content, or the service has legacy rows with an empty `match`. |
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

`apply` prints the status and warnings. `--force` sets the request `force` field. Neither command accepts a token option.