## Why

Component-scoped initialization now exists, but direct client construction and failure-path cleanup still need auditing; duplicated lifecycle and request-processing code makes shutdown and correlation inconsistent. With listener ingestion modes and `AGENTS.md` merged, [issue #120](https://github.com/canonical/authorization-service/issues/120) can be implemented fresh from current `main`, using [PR #109](https://github.com/canonical/authorization-service/pull/109) only as an intent and review reference.

## What Changes

- Initialize and validate only each command's dependencies, retaining listener `standalone`, `platform`, and `hybrid` behavior and required derived settings.
- Honor connection timeouts, safely construct PostgreSQL connection strings in one place, and give initialized clients explicit cleanup ownership.
- Share background command lifecycle handling, retaining separate health and metrics servers and bounding shutdown, including telemetry cleanup for short-lived commands.
- Add `authz check --token`; make `migrate --dsn` optional when PostgreSQL configuration is valid. Preserve existing flags, aliases, and environment variables.
- Preserve authorization decisions while sharing route parsing and compiled patterns, narrowing seeding dependencies, aligning identifiers and query observations, and deleting proven-unused code.
- Add duplicate-safe request correlation and context-aware logging without exposing credentials.

## Capabilities

### New Capabilities

None. Internal performance and ownership changes belong in the design, not new public capabilities.

### Modified Capabilities

- `command-config-validation`: Complete startup isolation, initialization failure cleanup, connection timeout behavior, explicit credential selection, and migration connection-source precedence.
- `component-health-checks`: Bound component draining and shutdown while preserving worker/listener health endpoints and metrics independence.

## Impact

Affected packages: `cmd`, `cmd/authz`, `config`, `server/rest`, `internal/integration/{postgres,sts,kafka,valkey,openfga}`, `internal/service/{rules,authz,permissions,listen,worker}`, `internal/repository`, `internal/model/{rules,permissions}`, and `internal/logging`. No new dependency, schema, migration, authorization model, public RPC, or metric name is planned.

## Non-goals

No new authorization features, ingestion modes, obsolete-flag removal, release changes, or copying/cherry-picking #109. Do not merge or close #109. Do not impose diff-size, coverage-percentage, or commit-count targets.

## Success Metrics

- Every command makes zero connections to unrequested backends, including with global defaults populated.
- Cancellation, component failures, and server shutdown drain within the configured timeout.
- Regression and concurrent tests preserve authorization behavior and cover connection-string escaping, timeouts, cookies, shared patterns, and trace/request correlation.
- Required verification reports actual results and baseline blockers. Capture the first completed implementation before corrective review, then assess every original review finding with code/test evidence.
