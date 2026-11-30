## Purpose

Preserve independent worker/listener health checks while sharing process supervision. Termination and sibling failures must not leave servers or background work running indefinitely. Use one total shutdown budget, rather than restarting the timeout for each resource. Do not add health endpoints to one-shot reaper or other short-lived commands, merge health with metrics, or change ingestion and authorization contracts.

## MODIFIED Requirements

### Requirement: Health server port validation and lifecycle management

Both `authorization-service worker` and `authorization-service listen` MUST validate the server configuration (`HTTP_PORT` between `1` and `65535` and `SERVER_HOST` non-empty) and a positive shutdown timeout at startup, and MUST gracefully shut down the health HTTP server within `SERVER_SHUTDOWN_TIMEOUT` when the process receives a termination signal or when another internal component fails. Component draining, other server shutdown, client cleanup, and telemetry cleanup MUST share that total shutdown budget rather than each receiving a fresh timeout.

#### Scenario: Invalid HTTP port fails startup validation

- **WHEN** `authorization-service worker` or `authorization-service listen` is invoked with an invalid `HTTP_PORT` or `--http-port` (such as `0`, `-1`, or `70000`)
- **THEN** the command fails fast during configuration validation with an error before starting the health HTTP server

#### Scenario: Graceful shutdown stops health check server on termination signal

- **WHEN** `authorization-service worker` or `authorization-service listen` receives `SIGINT` or `SIGTERM` (or its execution context is cancelled)
- **THEN** the health HTTP server shuts down gracefully within the configured shutdown timeout
- **AND** subsequent requests to `GET /healthz` fail to connect

#### Scenario: Sibling component failure shuts down health server cleanly

- **WHEN** `authorization-service worker` or `authorization-service listen` is running and an internal loop (such as the worker loop, reaper, listener loop, or metrics server) exits with an error
- **THEN** the command cancels the runtime context, gracefully shuts down the health HTTP server within `SERVER_SHUTDOWN_TIMEOUT`, waits for all remaining cooperative component routines to exit, and returns the component error
- **AND** if a routine cannot exit within the remaining budget, the command reports the shutdown timeout rather than waiting indefinitely

#### Scenario: Health server bind failure stops component cleanly

- **WHEN** `authorization-service worker` or `authorization-service listen` starts and the health HTTP server fails to bind `<SERVER_HOST>:<HTTP_PORT>` (for example, when the port is already in use)
- **THEN** the command cancels the runtime context, shuts down any other running servers, waits for cooperative component routines to exit before cleaning up integrations, and returns a health component failure error within the total shutdown budget

#### Scenario: Listener gRPC requests do not block shutdown indefinitely

- **WHEN** a `standalone` or `hybrid` listener is shutting down with an in-flight gRPC request that does not complete within the graceful shutdown budget
- **THEN** the gRPC server is force-stopped by the deadline, and health, metrics, and telemetry cleanup are not skipped

#### Scenario: Invalid shutdown budget fails startup

- **WHEN** worker or listener is configured with a zero or negative shutdown timeout
- **THEN** startup fails validation before any server or backend connection starts

## ADDED Requirements

### Requirement: Supervised command cancellation and bounded cleanup

Supervised commands (`serve`, `worker`, `listen`, and one-shot `reaper`) SHALL respond to parent context cancellation, `SIGINT`, `SIGTERM`, or component failure by stopping new work and cancelling sibling work. They MUST attempt server, client, and telemetry cleanup and wait for cooperative routines within the configured total shutdown budget. A genuine component error MUST remain detectable in the returned error even when shutdown also fails. Successful one-shot `reaper` completion MUST return without starting health or metrics servers or waiting for a termination signal.

#### Scenario: Parent context cancels running components

- **WHEN** a supervised command's parent context is cancelled
- **THEN** running components receive cancellation and the command attempts cleanup and draining within the configured total shutdown budget

#### Scenario: Component failure while serving requests

- **WHEN** a server or background component returns an unexpected error
- **THEN** sibling routines are cancelled, running servers are stopped, client and telemetry cleanup are attempted, and the originating error remains detectable in the returned error

#### Scenario: Cooperative routines drain before client closure

- **WHEN** component routines exit in response to cancellation
- **THEN** they finish using their dependencies before the command closes the corresponding clients

#### Scenario: Non-cooperative routine exceeds budget

- **WHEN** a routine or cleanup hook remains blocked after cancellation
- **THEN** the command stops waiting at the configured shutdown deadline and reports the timeout with the blocked component's identity rather than extending the deadline

#### Scenario: One-shot reaper completes

- **WHEN** `reaper` completes its existing single stale-row reclamation operation
- **THEN** it cleans up clients and telemetry and returns without starting a health server, metrics server, or recurring reclamation loop

#### Scenario: Health and metrics compatibility is preserved

- **WHEN** worker or listener runs with metrics enabled or disabled
- **THEN** the unchanged dedicated health endpoint serves `GET /healthz` with HTTP 200, JSON content type, and body `{"status":"SERVING"}` on the configured HTTP port
- **AND** metrics are served separately only when enabled, retaining existing metrics address, path, and names
