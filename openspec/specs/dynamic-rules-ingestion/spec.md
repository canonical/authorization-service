# dynamic-rules-ingestion Specification

## Purpose
This capability lets operators update route rules without a service redeployment. Phase 1 uses the `authz rules` CLI inside the pod (from a Juju action or relation) over the internal gRPC port `9091` with `GRPCRoute` disabled. Callers do not present application credentials. Because `RuleIngestionService` shares port `9091` with Envoy `ext_authz` in phase 1, any workload that can reach port `9091` can manage rules for any service slug.

Application-level authentication, caller audit, TLS, and per-service authorization are out of scope. Juju service integration is phase 2. A separate GitHub issue tracks application authentication, caller identity, and any future authorization model. Validation and default rollforward checks prevent malformed and stale writes. Force bypasses only the revision check. Operators own path partitioning across services. The service returns advisory warnings for likely path conflicts. An explicit force flag lets operators overwrite seed-written rules.

## Requirements

### Requirement: Private Network Access Without Application Credentials

The `RuleIngestionService` SHALL NOT require application-level authentication or authorization. Any caller that can reach the internal gRPC endpoint on port `9091` SHALL be able to invoke `IngestServiceRules` and `GetServiceRules` for any service slug. The deployment SHALL disable `GRPCRoute` and SHALL NOT expose these RPCs through REST or public ingress.

#### Scenario: Operator calls without credentials

- **WHEN** an operator or internal client sends a valid request on the internal gRPC port without authentication metadata
- **THEN** the service processes the request

#### Scenario: Caller manages any service slug

- **WHEN** a caller submits valid rules for any service slug
- **THEN** the service processes the request without evaluating caller identity or a per-service grant

#### Scenario: Caller has no route to internal port

- **WHEN** a caller has no network route to internal port `9091`
- **THEN** the caller cannot establish a connection

#### Scenario: No rule-ingestion identity configuration

- **WHEN** the service starts without STS, OIDC, or OpenFGA authorization configuration for rule ingestion
- **THEN** `IngestServiceRules` and `GetServiceRules` still start and process requests

### Requirement: Dynamic Rule Ingestion via gRPC

The `IngestServiceRules` RPC SHALL accept a service slug, a revision, a complete rule set, and an optional force flag. The service SHALL validate the request before it changes stored state. The service SHALL compare revisions with natural sort order unless force is true. The service SHALL return a structured status that identifies the active revision and advisory warnings.

#### Scenario: Successful dynamic ingestion

- **WHEN** a caller submits valid rules for a new service slug with revision `1.0.0`
- **THEN** the service stores the service, rules, and tuples in one transaction
- **AND** the response contains status `APPLIED` and revision `1.0.0`

#### Scenario: Idempotent re-apply

- **WHEN** a caller submits the same revision and the same rule content again
- **THEN** the response contains status `SKIPPED`
- **AND** the stored rules do not change

#### Scenario: Rollforward rejection

- **WHEN** a caller submits revision `1.0.0` while revision `2.0.0` is active
- **THEN** the response contains status `SKIPPED`
- **AND** the service keeps revision `2.0.0` active

#### Scenario: Same revision with different content

- **WHEN** a caller submits the active revision with different rule content
- **THEN** the service returns `FailedPrecondition` with `ErrorInfo` reason `REJECTED_SAME_REVISION`
- **AND** the stored rules do not change

#### Scenario: Dry run

- **WHEN** a caller sets `dry_run` to true on a valid request
- **THEN** the service stores nothing
- **AND** the service returns status `VALIDATED` when no rules exist, the incoming revision is newer, or `force` is true
- **AND** the service returns status `SKIPPED` when `force` is false and the active revision is newer or equal with identical content
- **AND** the service returns `FailedPrecondition` with `ErrorInfo` reason `REJECTED_SAME_REVISION` when `force` is false and the active revision is equal with different content

#### Scenario: Validation before mutation

- **WHEN** a caller submits a rule set with a validation error
- **THEN** the service returns `InvalidArgument`
- **AND** the response lists the violations
- **AND** the stored rules do not change

#### Scenario: Namespace violation

- **WHEN** a caller submits service slug `support` with object resource type `billing/feature` that is not in the platform namespace
- **THEN** the service returns `InvalidArgument`
- **AND** the violation identifies the unsupported type

#### Scenario: Three-segment type rejected

- **WHEN** a caller submits a tuple with a three-segment object resource type such as `tenant/support/feature`
- **THEN** the service returns `InvalidArgument`
- **AND** the violation identifies the malformed resource type

#### Scenario: Live model rejection

- **WHEN** a caller submits a tuple that references a permission that is not defined on the object resource type in the live authorization model
- **THEN** the service returns `InvalidArgument`
- **AND** the violation identifies the type and permission

#### Scenario: Live model subject-type rejection

- **WHEN** a caller submits a tuple whose `user_resource_type` is not an allowed subject type resolved from the live authorization model for that permission
- **THEN** the service returns `InvalidArgument`
- **AND** the violation identifies the user resource type and permission

#### Scenario: All violations reported

- **WHEN** a caller submits one rule with a priority outside `-32768` to `32767` and another rule with an invalid HTTP method
- **THEN** the response includes both violations
- **AND** the service does not stop after the priority error

#### Scenario: Path overlap warning across services

- **WHEN** a caller submits valid rules for service `support` with a path that may overlap a `hook-service` rule
- **THEN** the service validates and applies the request
- **AND** the response contains a warning that identifies both services and rules
- **AND** the deployment manager remains responsible for preventing the path conflict

#### Scenario: No path overlap

- **WHEN** a caller submits valid rules with no potential path overlap with another service
- **THEN** the response contains no warnings

#### Scenario: Forced overwrite of seed-written rules

- **WHEN** a caller sets force to true with a revision that is not newer than the active revision and different rule content
- **THEN** the service replaces the active rule set
- **AND** the response contains status `APPLIED` and the incoming revision
- **AND** the response contains a `forced overwrite` warning

#### Scenario: Forced request with invalid rules

- **WHEN** a caller sets force to true and submits a rule set with a validation error
- **THEN** the service returns `InvalidArgument`
- **AND** the stored rules do not change

#### Scenario: Concurrent ingestion for one service

- **WHEN** ten callers submit different rule sets for the same service at the same time
- **THEN** the service applies exactly one rule set
- **AND** the other callers receive `SKIPPED` or `FailedPrecondition` (`REJECTED_SAME_REVISION`)
- **AND** the stored rule set is complete and consistent

### Requirement: Deterministic Candidate Tie-Breaking

`FindCandidates` SHALL order matching candidate rules deterministically by `segment_count DESC`, `priority ASC`, `length(static_prefix) DESC`, service `slug ASC`, non-wildcard rules before terminal `**` catch-alls, `match ASC`, and rule `id ASC` so re-ingesting rules with new UUIDs never flips the winning rule.

#### Scenario: Exact collision across services

- **WHEN** two services ingest active rules with the same HTTP method, match template, and priority
- **THEN** `FindCandidates` selects the lexicographically earlier service slug consistently across repeated re-ingestions

#### Scenario: Literal path over placeholder at equal depth and priority

- **WHEN** active rules include a literal path and a parameterized path with the same HTTP method, segment count, and priority
- **THEN** `FindCandidates` selects the rule with the longer static prefix first

#### Scenario: Parameterized path over catch-all at equal depth and priority

- **WHEN** active rules include `/x/{id}` and `/x/**` with the same HTTP method, priority, and service slug
- **THEN** `FindCandidates` selects `/x/{id}` before `/x/**`

### Requirement: Rule Retrieval via gRPC

The `GetServiceRules` RPC SHALL return the active rules for a service in seed-file form. The RPC SHALL require no application credentials. The RPC SHALL NOT change stored state.

#### Scenario: Successful retrieval

- **WHEN** a caller requests the rules for a known service
- **THEN** the response contains the service slug, description, revision, and ordered rules
- **AND** each rule contains its match path, methods, priority, and tuple templates

#### Scenario: Unknown service

- **WHEN** a caller requests the rules for an unknown service slug
- **THEN** the service returns `NotFound`

#### Scenario: Legacy row with empty match

- **WHEN** a caller requests a service whose stored rules have empty match values from before the migration
- **THEN** the service returns `FailedPrecondition`
- **AND** the message tells the caller to re-seed or re-apply the service rules

#### Scenario: Retrieval without credentials

- **WHEN** a caller sends `GetServiceRules` over the private network without authentication metadata
- **THEN** the service returns the active rules

### Requirement: CLI Rule Management

The `authz rules apply` and `authz rules get` commands SHALL use the caller's network access and SHALL NOT require token options. `apply` SHALL send the seed file to `IngestServiceRules` and SHALL accept an optional `--force` flag. `apply` SHALL print the structured status and warnings. `get` SHALL print the `GetServiceRules` response in seed-file form.

#### Scenario: Apply without credentials

- **WHEN** an operator runs `authz rules apply --grpc-addr <host:port> --service <slug> --file <path>`
- **THEN** the CLI sends the request without authentication metadata
- **AND** the CLI prints the structured ingestion status and warnings

#### Scenario: Forced apply

- **WHEN** an operator runs `authz rules apply --grpc-addr <host:port> --service <slug> --file <path> --force`
- **THEN** the CLI sends the force flag
- **AND** the CLI prints the forced-overwrite warning

#### Scenario: Apply with overlap warnings

- **WHEN** the service returns advisory overlap warnings
- **THEN** the CLI prints the warnings
- **AND** the CLI exits zero

#### Scenario: Get without credentials

- **WHEN** an operator runs `authz rules get --grpc-addr <host:port> --service <slug>`
- **THEN** the CLI prints the active rules in seed-file form

#### Scenario: Unreachable endpoint

- **WHEN** the operator supplies an unreachable `--grpc-addr`
- **THEN** the CLI exits non-zero with a connection error

#### Scenario: Invalid local file

- **WHEN** the operator supplies a file that fails local validation
- **THEN** the CLI exits non-zero before it sends a request

#### Scenario: File with backfill section

- **WHEN** the operator runs `authz rules apply` with a file that declares a `backfill` section
- **THEN** the CLI exits non-zero before it sends a request
- **AND** the error directs the operator to `seed`

### Requirement: REST Gateway Isolation

The REST gateway SHALL NOT expose `IngestServiceRules` or `GetServiceRules`. The deployment SHALL NOT route these RPCs through public ingress.

#### Scenario: REST request for rule ingestion

- **WHEN** a client sends a REST request for a rule-ingestion path
- **THEN** the REST gateway returns HTTP 404

#### Scenario: Public ingress request

- **WHEN** a client sends a request through public ingress for a rule-ingestion RPC
- **THEN** no route exists

### Requirement: Backward Compatibility

The change SHALL preserve existing `serve`, `listen`, `worker`, `reaper`, and `authz check` behavior. The `seed`, `seed validate`, `authz validate`, and `authz write-model --dry-run` commands SHALL reject legacy three-segment multitenant resource types and SHALL enforce model-driven subject-type validation. The change SHALL NOT alter Envoy external authorization authentication or authorization. The change SHALL NOT require a new OpenFGA authorization model for rule ingestion.

#### Scenario: Existing runtime commands

- **WHEN** `serve`, `listen`, `worker`, `reaper`, or `authz check` runs without dynamic rule ingestion
- **THEN** its behavior is unchanged

#### Scenario: Existing validation and seeding commands

- **WHEN** `seed`, `seed validate`, `authz validate`, or `authz write-model --dry-run` runs on rules without three-segment types and with model-allowed subject types
- **THEN** its behavior is unchanged
- **AND** legacy three-segment types or disallowed subject types are rejected

#### Scenario: Envoy external authorization

- **WHEN** Envoy calls the external authorization service
- **THEN** authentication and authorization behavior is unchanged

#### Scenario: Existing OpenFGA model

- **WHEN** the service starts with the existing core authorization model
- **THEN** rule ingestion adds no new relation or type requirement

#### Scenario: Additive migration

- **WHEN** the migration adds the new columns
- **THEN** existing rows remain readable
- **AND** the previous service image can still run
