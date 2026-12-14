# Spec Delta

## Purpose

This capability provides a raw internal gRPC `BatchCheck` endpoint (`AuthorizationCheckService`) so trusted backend services can evaluate up to 50 OpenFGA permission checks in a single call for navigation menus and paginated lists (`#145` / `IAM-2498`).

**Goals:**
- Expose OpenFGA `BatchCheck` directly over gRPC with positional results, per-check `contextual_tuples`, and optional condition `context`.
- Preserve `envoy.service.auth.v3.Authorization` without name or behavior changes.
- Enable gRPC server reflection unconditionally so internal callers and diagnostic tools can discover services in all environments.

**Non-goals:**
- REST gateway exposure, application-level STS authentication or subject binding, and rate limiting (deferred to follow-up changes).

**Key decisions (and alternatives):**
- **Private-network access model (Option 1A):** Phase 1 relies on private deployment network reachability rather than STS token verification and caller-subject binding, letting trusted backends check any subject directly.
- **Positional response without caller `correlation_id` (Option 1B):** Results return in request order (`repeated BatchCheckSingleResult`), avoiding OpenFGA's 36-character `correlation_id` format constraints while keeping each result isolated (`allowed` or `error`).
- **Optional condition `context` included:** Each check accepts an optional structured `context` object so services with conditioned OpenFGA models can pass condition inputs without a breaking schema change later.
- **Backward compatibility:** Purely additive; no breaking changes to existing gRPC or REST contracts.

## ADDED Requirements

### Requirement: Internal gRPC BatchCheck Execution
The service SHALL expose `AuthorizationCheckService/BatchCheck` over gRPC only, evaluating between 1 and 50 checks per request against OpenFGA and returning one positional result per input check in request order. It SHALL NOT expose `BatchCheck` over the REST gateway, and it SHALL NOT rename or modify `envoy.service.auth.v3.Authorization`.

#### Scenario: Evaluating a batch of mixed allow and deny checks
- **WHEN** an internal caller sends `BatchCheck` with 3 valid checks where OpenFGA allows items 0 and 2 and denies item 1
- **THEN** the service returns gRPC `OK` with 3 positional results: `[allowed=true, allowed=false, allowed=true]` and empty per-item `error` fields

#### Scenario: Forwarding per-check contextual tuples and condition context
- **WHEN** a check item includes `contextual_tuples` and a condition `context` object
- **THEN** the service deduplicates identical contextual tuples for that item, forwards the contextual tuples and `context` to OpenFGA `BatchCheck`, and returns the evaluated decision in the matching positional result

#### Scenario: Preserving Envoy external authorization and omitting REST exposure
- **WHEN** a caller invokes `envoy.service.auth.v3.Authorization/Check` or sends an HTTP request to the REST gateway for `BatchCheck`
- **THEN** Envoy `Check` operates unchanged under its existing service name and the REST gateway returns HTTP 404 Not Found for `BatchCheck`

### Requirement: Batch Input Validation
The service SHALL validate the entire `BatchCheckRequest` before calling OpenFGA and SHALL reject invalid requests with gRPC `InvalidArgument`. A valid request MUST contain 1 to 50 checks, non-empty `user` (`type:id` or `type:id#relation`), `relation`, and `object` (`type:id`) on every check and contextual tuple, and at most 100 unique contextual tuples per check.

#### Scenario: Rejecting an empty batch or a batch exceeding 50 checks
- **WHEN** a caller sends `BatchCheck` with 0 checks or 51 checks
- **THEN** the service rejects the request with gRPC `InvalidArgument` without calling OpenFGA

#### Scenario: Rejecting malformed tuple fields
- **WHEN** any check or contextual tuple contains an empty `relation`, an invalid `user`, or an `object` not in `type:id` form
- **THEN** the service rejects the request with gRPC `InvalidArgument` without calling OpenFGA

#### Scenario: Rejecting excessive contextual tuples on a check
- **WHEN** a single check item contains more than 100 unique `contextual_tuples`
- **THEN** the service rejects the request with gRPC `InvalidArgument` without calling OpenFGA

### Requirement: Partial Failure Isolation and Backend Errors
The service SHALL isolate OpenFGA per-item evaluation errors inside the corresponding positional `BatchCheckSingleResult` (`allowed = false`, non-empty `error`) while returning gRPC `OK` for the batch. It SHALL fail closed with a non-OK gRPC error (`DeadlineExceeded`, `Unavailable`, or `Internal`) when the OpenFGA RPC itself fails or times out.

#### Scenario: Isolating a single failing check item
- **WHEN** OpenFGA returns an evaluation error for check index 1 (such as an unknown relation or missing condition parameter) while check index 0 succeeds
- **THEN** the service returns gRPC `OK` with `results[0].allowed = true`, `results[1].allowed = false`, and a non-empty `results[1].error`

#### Scenario: Failing closed on OpenFGA transport or timeout errors
- **WHEN** the OpenFGA backend is unreachable or exceeds the configured timeout
- **THEN** the service returns a non-OK gRPC status and never synthesizes an allowed result

### Requirement: Unconditional gRPC Server Reflection
The gRPC server SHALL register the gRPC Server Reflection service unconditionally on startup, regardless of the `DEVELOPMENT` configuration flag, so clients can inspect `AuthorizationCheckService` and existing gRPC services in all deployments.

#### Scenario: Discovering services via gRPC reflection with development mode disabled
- **WHEN** the server starts with `DEVELOPMENT=false` and a client queries gRPC reflection to list services
- **THEN** the reflection response includes `authorization.service.api.v1.AuthorizationCheckService` and `envoy.service.auth.v3.Authorization`
