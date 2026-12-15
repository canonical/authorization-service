# grpc-batch-check Specification

## Purpose
This capability provides a gRPC `BatchCheck` endpoint (`AuthorizationCheckService`) so internal backend services can evaluate up to 50 OpenFGA checks in one call ([#145](https://github.com/canonical/authorization-service/issues/145)).

## Requirements

### Requirement: Internal gRPC BatchCheck Execution
The service SHALL expose `AuthorizationCheckService/BatchCheck` over gRPC only. The endpoint SHALL evaluate 1 to 50 checks against OpenFGA and return positional results matching request order. The service SHALL NOT expose `BatchCheck` over REST or alter `envoy.service.auth.v3.Authorization`.

#### Scenario: Evaluating mixed allow and deny checks
- **WHEN** a caller sends `BatchCheck` with three valid checks
- **THEN** the service returns gRPC `OK` with three positional results matching each OpenFGA decision

#### Scenario: Deduplicating per-check contextual tuples
- **WHEN** a check item includes duplicate `contextual_tuples`
- **THEN** the service deduplicates identical tuples and forwards the unique list to OpenFGA `BatchCheck`

#### Scenario: Preserving Envoy external authorization and omitting REST exposure
- **WHEN** a caller sends an HTTP `POST` to `/authorization.service.api.v1.AuthorizationCheckService/BatchCheck` on the REST gateway
- **THEN** the REST gateway returns HTTP `404` while `envoy.service.auth.v3.Authorization/Check` continues operating unchanged

### Requirement: Batch Input Validation
The service SHALL validate every `BatchCheckRequest` before calling OpenFGA and SHALL reject invalid input with gRPC `InvalidArgument`. Each request MUST hold 1 to 50 checks and at most 100 unique `contextual_tuples` per check. Every check and contextual tuple MUST provide a valid `subject` (`<= 512` bytes), `relation` (`<= 50` characters, no `@`), and `object` (`<= 256` bytes).

#### Scenario: Rejecting out-of-range batch sizes
- **WHEN** a caller sends `BatchCheck` with 0 checks or 51 checks
- **THEN** the service returns gRPC `InvalidArgument` without calling OpenFGA

#### Scenario: Rejecting malformed or oversized tuple fields
- **WHEN** a check or contextual tuple violates syntax, character, or byte-length limits
- **THEN** the service returns gRPC `InvalidArgument` without calling OpenFGA

#### Scenario: Rejecting excessive contextual tuples
- **WHEN** a check item contains more than 100 unique `contextual_tuples`
- **THEN** the service returns gRPC `InvalidArgument` without calling OpenFGA

### Requirement: Partial Failure Isolation and Backend Errors
The service SHALL isolate OpenFGA per-item errors inside `BatchCheckSingleResult` with `allowed = false`, non-empty `error`, and `error_code` (`INPUT_ERROR`, `INTERNAL_ERROR`, or `UNKNOWN`) while returning gRPC `OK`. When the OpenFGA call itself fails, the service SHALL fail closed and map `FgaApiValidationError` to `InvalidArgument`, `context.DeadlineExceeded` to `DeadlineExceeded`, `context.Canceled` to `Canceled`, and transport failures to `Unavailable` or `Internal`.

#### Scenario: Isolating a failing check item
- **WHEN** OpenFGA returns an item error on index 1 while index 0 succeeds
- **THEN** the service returns `OK` with `results[0].allowed = true` and `results[1].error_code` set

#### Scenario: Failing closed on OpenFGA backend errors
- **WHEN** OpenFGA returns a validation error, cancels, times out, or is unreachable
- **THEN** the service returns the matching non-OK gRPC status without synthesizing allowed results
