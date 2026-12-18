<p align="center">
  <img
    src="authorization-service-logo.png"
    alt="Permissions Updater Logo"
    width="1200"
  />
</p>

# Authorization Service
A production-grade gRPC and REST API service for managing authorization and permissions in a microservices architecture. Built with Go 1.25, leveraging OpenFGA for fine-grained authorization, Valkey for caching, and PostgreSQL for persistent queue-based permission-update operations.

## Overview
The Authorization Service (codename Authorization-service) is designed to provide:
1. **Authorization Decisions**: Perform authorization decisions using OpenFGA
2. **ReBAC Management**: Manage roles, role assignments, and direct resource permissions via gRPC and REST (`/api/v1/*`)
3. **Envoy Integration**: Implements Envoy's standard External Authorization API (v3) for use with Istio or other service meshes
4. **Ingestion Pipeline**: Highly scalable, async Kafka and gRPC permission-update event ingestion
5. **Token Validation**: Integrates with the Secure Token Service (STS) for token validation

## Architecture
```mermaid
graph TB
    subgraph clients["Clients"]
        A["Microservices"]
        B["Envoy/Istio"]
        C["External Apps"]
    end
    subgraph authz["Authorization Service"]
        REST["REST API Gateway<br/>:8070"]
        GRPC["gRPC Server<br/>:9091"]
        AUTHZ["Authorization<br/>Service"]
        MGMT["ReBAC Management<br/>Service"]
        REST -->|Transcode| GRPC
        GRPC -->|External AuthZ| AUTHZ
        GRPC -->|Management API| MGMT
    end
    subgraph integrations["Integrations"]
        FGA["OpenFGA<br/>Fine-Grained<br/>Authorization"]
        VALKEY["Valkey<br/>Cache"]
        STS["Secure Token<br/>Service"]
        POSTGRES["Postgres DB<br/>Queue/State"]
        KAFKA["Kafka Broker"]
    end
    subgraph external["External Services"]
        ISTIO["Istio Service Mesh"]
    end
    A -->|Permission Updates| GRPC
    B -->|External AuthZ Check| GRPC
    C -->|REST API & Health| REST
    MGMT --> FGA
    MGMT --> POSTGRES
    AUTHZ --> FGA
    AUTHZ --> STS
    ISTIO -->|Authorization Requests| GRPC
    KAFKA -->|Permission Updates| GRPC
    POSTGRES -->|Durability Queue| GRPC
```

## Features
- **Cobra CLI**: Professional command-line interface with automatic help generation and dedicated subcommands
- **Versioned gRPC APIs** with Go code generation from protobuf definitions
- **REST API Gateway** using grpc-gateway for transcoding gRPC to REST (currently exposes health endpoints)
- **OpenFGA Integration**: Fine-grained, relationship-based access control
- **Dual Authentication**: Envoy External Authorization supporting both user session cookies and machine-to-machine OAuth2 client credentials with strict mutual exclusivity and delegated token exchange
- **Valkey Caching**: Cache authorization decisions for ultra-low latency check responses
- **Database Durability**: PostgreSQL-backed transactional queue for robust, horizontally scalable ingestion
- **Kafka-Based Ingestion**: Listeners that consume permission changes asynchronously from federated services
- **Graceful Shutdown**: Strict connection cleanup and signal handling

## Prerequisites
- **Go**: 1.25 or later
- **Docker**: For running dependencies
- **Docker Compose**: For orchestrating containers

## Installation & Setup

### 1. Clone the Repository
```bash
git clone https://github.com/canonical/authorization-service.git
cd authorization-service
```

### 2. Install Dependencies
```bash
go mod download
go mod tidy
```

### 3. Build the Service
```bash
make build
```
This creates `bin/app` binary.
## Running the Service

### Quick Start (Recommended)
```bash
# Start Docker dependencies (Postgres, Kafka, Valkey, OpenFGA, STS)
make start-deps

# Run the service (in another terminal)
./bin/app serve
```

### Development Mode
Builds, starts dependencies, and runs with debug logging:
```bash
make dev
```

### Using Make
```bash
make build        # Build binary (bin/app)
make run          # Run service
make start-deps   # Start docker dependencies
make stop-deps    # Stop docker dependencies
make test         # Run unit tests
make test-int     # Run integration tests
make coverage     # Generate HTML coverage report
```

---

## CLI Commands
The service uses [Cobra](https://github.com/spf13/cobra) to expose multiple operational subcommands:

### `serve` - Start the Service
```bash
./bin/app serve
```
Starts both the gRPC server (default port `9091`) and the REST gateway (default port `8070`).

### `migrate` - Run Database Migrations
```bash
./bin/app migrate --dsn "postgres://authz:authz-password@localhost:5432/authorization-service?sslmode=disable" up
```
Runs schema migrations against the PostgreSQL database. Supports `up`, `down [version]`, and `status` actions.

### `listen` - Start Kafka Listener
```bash
./bin/app listen
```
Starts the Kafka permission-update listener which consumes permission events from federated services' `permissions.<slug>` topics and persists them into the PostgreSQL work queue. Also exposes a health check HTTP endpoint (`GET /healthz` returning `200 OK` with JSON body `{"status":"SERVING"}`) on the configured HTTP server address (`<SERVER_HOST>:<HTTP_PORT>`, default `0.0.0.0:8070`).

By default, executing `listen` automatically runs topic creation (`ensure-topics`) before starting the listener. To disable automatic topic creation (for instance, if topics are pre-created or managed externally), pass the `--no-topics` flag:
```bash
./bin/app listen --no-topics
```

### `worker` - Start Async Permission Worker
```bash
./bin/app worker
```
Starts the background worker that polls the PostgreSQL work queue and applies the pending permission changes to OpenFGA. Also exposes a health check HTTP endpoint (`GET /healthz` returning `200 OK` with JSON body `{"status":"SERVING"}`) on the configured HTTP server address (`<SERVER_HOST>:<HTTP_PORT>`, default `0.0.0.0:8070`).

### `reaper` - One-off Stale-Row Reaper
```bash
./bin/app reaper
```
Scans the work queue for processing jobs that have timed out and returns them to the queue to be retried.

### `topics` - Kafka Topics Management
Provides subcommands for managing and inspecting Kafka permission-update topics:

- **`topics ensure`** (alias: `ensure-topics`):
  ```bash
  ./bin/app topics ensure
  ```
  Creates the `permissions.<slug>` Kafka topic for every federated service in the registry. Existing topics are left untouched, making this command safe to run repeatedly.

  *Note: The `listen` command automatically executes topic creation on startup unless `--no-topics` is specified.*

- **`topics list`** (alias: `list-topics`):
  ```bash
  ./bin/app topics list
  ```
  Prints the resolved `permissions.<slug>` Kafka topic names derived from the federated service registry (according to the `FEDERATED_SERVICES_STRATEGY`) to standard output.

### `seed` - Seeding & Validation of Route Rules
Handles loading, verifying, and seeding versioned `rules.yaml` routing rules and `backfill` role-type mappings:
```bash
./bin/app seed
```
Seeds embedded rules and `role_type_mappings` into the PostgreSQL database (comparing and replacing revisions atomically).
- **`validate` Subcommand**:
  Validates route rules syntax and structure without requiring an active database or environment variables:
  ```bash
  # Validate default embedded rules
  ./bin/app seed validate

  # Validate rules under a custom directory
  ./bin/app seed validate --dir path/to/services
  ```

- **Dry-Run Mode**:
  You can also perform the same config-independent validation using the dry-run flag:
  ```bash
  ./bin/app seed --dry-run
  ```


### `backfill` - Replay Role-Type Mappings for Tracked Resources
Replays current `role_type_mappings` for live resources recorded in `authorization_resources` by enqueueing chunked `CREATED` `ResourceLifecycleEvent` envelopes into `permission_update_work`:
```bash
./bin/app backfill --service <service-slug> [--tenant <tenant>] [--batch-size 25]
```
Run this after seeding updated `backfill` mappings in `rules.yaml` so existing tracked resources receive newly added role permissions asynchronously via `worker`.
### `authz` - Authorization Model Management
Provides utilities for checking permissions and writing models to OpenFGA directly:

- **`check` Subcommand**:
  Simulates an Envoy External Authorization `Check` request using a session cookie to test STS integration:
  ```bash
  ./bin/app authz check --cookie "session=abc123xyz" --path "/api/resource" --method "GET"
  ```

- **`write-model` Subcommand**:
  Compiles the modular authorization model from the embedded manifest and writes it to the specified OpenFGA store:
  ```bash
  ./bin/app authz write-model <store-id>
  ```
  Publish updated authorization models with `authz write-model` before rolling out `serve` and `worker` instances configured with the new `OPENFGA_AUTHORIZATION_MODEL_ID`.

### `version` - Show Version
```bash
./bin/app version
```

---

## Configuration
Configuration is managed through **Viper**, providing a robust, multi-layered system. Configuration can be passed via:
1. **Cobra CLI Flags** (highest priority)
2. **Environment Variables** (nested paths mapped to structured uppercase words)
3. **YAML Config File** (loaded from `./authorization-service.yaml`, `/etc/authz/authorization-service.yaml`, or specified with `-c` / `--config`)
4. **Go-defined Defaults** (lowest priority)

To view or start with a baseline YAML configuration, refer to the provided [authorization-service.yaml.example](authorization-service.yaml.example) file.

### CLI Configuration Flags
The following flags are available globally across all CLI commands to quickly override settings:
* `-c, --config <path>`: Path to a custom YAML configuration file.
* `--grpc-port <int>`: Overrides the gRPC server port.
* `--http-port <int>`: Overrides the HTTP port (used for the REST API Gateway on `serve` and the `/healthz` HTTP server on `listen` and `worker`).
* `--server-host <string>`: Overrides the server bind host address.
* `--db-host <string>`: Overrides the PostgreSQL database host.
* `--db-port <int>`: Overrides the PostgreSQL database port.
* `--db-name <string>`: Overrides the PostgreSQL database name.
* `--db-user <string>`: Overrides the PostgreSQL database user.
* `--dev`: Enables development mode.
* `--log-level <string>`: Overrides the logging level.
* `--log-format <string>`: Overrides the logging format (`json` or `text`).
* `--fga-address <string>`: Overrides the OpenFGA server address.
* `--fga-store-id <string>`: Overrides the OpenFGA Store ID.
* `--fga-model-id <string>`: Overrides the OpenFGA Authorization Model ID.
* `--fga-api-key <string>`: Overrides the OpenFGA API key.

### Structured Environment Variables & YAML Keys

#### Server Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `server.grpc_port` | `SERVER_GRPC_PORT` / `GRPC_PORT` | int | `9091` | gRPC server port |
| `server.http_port` | `SERVER_HTTP_PORT` / `HTTP_PORT` | int | `8070` | REST gateway port (`serve`) and health check HTTP port (`listen`, `worker`) |
| `server.host` | `SERVER_HOST` | string | `0.0.0.0` | Server bind address |
| `server.shutdown_timeout` | `SERVER_SHUTDOWN_TIMEOUT` | duration | `15s` | Graceful shutdown timeout |
| `server.development` | `SERVER_DEVELOPMENT` | bool | `false` | Enable development mode (e.g. gRPC reflection) |

#### External Authz Service Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `ext_authz_service.jwk_set_url` | `EXT_AUTHZ_SERVICE_JWK_SET_URL` | string | `http://localhost:8080/.well-known/jwks.json` | JWKS URL to verify STS-issued internal JWT tokens |

#### OpenFGA Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `openfga.address` | `OPENFGA_ADDRESS` | string | `http://localhost:8081` | OpenFGA server address |
| `openfga.store_id` | `OPENFGA_STORE_ID` | string | *(Required)* | OpenFGA store ID |
| `openfga.authorization_model_id`| `OPENFGA_AUTHORIZATION_MODEL_ID` | string | *(Required)* | OpenFGA authorization model ID |
| `openfga.api_key` | `OPENFGA_API_KEY` | string | *(Required)* | OpenFGA authentication API token |
| `openfga.timeout` | `OPENFGA_TIMEOUT` | duration | `10s` | Request timeout |

#### Valkey Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `valkey.enabled` | `VALKEY_ENABLED` | bool | `false` | Enable Valkey caching |
| `valkey.address` | `VALKEY_ADDRESS` | string | `localhost:6379` | Valkey server address (Required if enabled) |
| `valkey.username` | `VALKEY_USERNAME` | string | `""` | Valkey username |
| `valkey.password` | `VALKEY_PASSWORD` | string | `""` | Valkey password |
| `valkey.db` | `VALKEY_DB` | int | `0` | Database index |
| `valkey.pool_size` | `VALKEY_POOL_SIZE` | int | `10` | Max connection pool size |
| `valkey.timeout` | `VALKEY_TIMEOUT` | duration | `5s` | Read/write timeout |
| `valkey.use_tls` | `VALKEY_USE_TLS` | bool | `false` | Establish secure TLS connection |

#### Postgres Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `postgres.host` | `POSTGRES_HOST` | string | `localhost` | Database host |
| `postgres.port` | `POSTGRES_PORT` | int | `5432` | Database port |
| `postgres.user` | `POSTGRES_USER` | string | `authz` | Database user |
| `postgres.password` | `POSTGRES_PASSWORD` | string | `authz-password` | Database password |
| `postgres.db_name` | `POSTGRES_DB_NAME` | string | `authorization-service` | Database name |
| `postgres.ssl_mode` | `POSTGRES_SSL_MODE` | string | `disable` | SSL mode: `disable`, `require`, `verify-ca`, `verify-full` |
| `postgres.max_open_conns` | `POSTGRES_MAX_OPEN_CONNS` | int | `25` | Maximum open database connections |
| `postgres.max_idle_conns` | `POSTGRES_MAX_IDLE_CONNS` | int | `5` | Maximum idle database connections |
| `postgres.conn_max_lifetime` | `POSTGRES_CONN_MAX_LIFETIME` | duration | `30m` | Maximum connection lifetime |
| `postgres.conn_max_idle_time` | `POSTGRES_CONN_MAX_IDLE_TIME` | duration | `5m` | Maximum idle connection lifetime |
| `postgres.connect_timeout` | `POSTGRES_CONNECT_TIMEOUT` | duration | `10s` | Connection timeout |

#### STS Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `sts.address` | `STS_ADDRESS` | string | `localhost:9090` | Secure Token Service server address |
| `sts.use_tls` | `STS_USE_TLS` | bool | `false` | Establish secure TLS connection to STS |
| `sts.timeout` | `STS_TIMEOUT` | duration | `10s` | Request timeout |
| `sts.eager_connection_check` | `STS_EAGER_CONNECTION_CHECK` | bool | `false` | Block startup until connection to STS is ready |

#### Kafka Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `kafka.brokers` | `KAFKA_BROKERS` | []string | `localhost:9092` | Kafka broker addresses |
| `kafka.consumer_group` | `KAFKA_CONSUMER_GROUP` | string | `authz-listener` | Kafka consumer group ID |
| `kafka.topic_partitions` | `KAFKA_TOPIC_PARTITIONS` | int | `1` | Default partition count for auto-created topics |
| `kafka.topic_replication_factor` | `KAFKA_TOPIC_REPLICATION_FACTOR` | int | `1` | Default replication factor for auto-created topics |

#### Listener Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `listener.mode` | `LISTENER_MODE` | string | `platform` | Ingestion operating mode: `platform` (Kafka), `standalone` (gRPC), or `hybrid` (Kafka + gRPC) |
| `listener.federated_services_strategy` | `LISTENER_FEDERATED_SERVICES_STRATEGY` | string | `auto` | Discovery strategy: `auto` (uses list if set, else scans `authz/model`), `fs` (scans embedded model folders excluding `dummy`/`core`), `config` (requires explicit list) |
| `listener.federated_services` | `LISTENER_FEDERATED_SERVICES` | []string | `[]` | Federated service slugs (required if strategy is `config`) |

#### Worker Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `worker.batch_size` | `WORKER_BATCH_SIZE` | int | `100` | Processing batch size from work table |
| `worker.poll_interval` | `WORKER_POLL_INTERVAL` | duration | `1s` | Ingestion poll interval |
| `worker.max_attempts` | `WORKER_MAX_ATTEMPTS` | int | `5` | Maximum retries before a row is marked failed |
| `worker.retry_backoff` | `WORKER_RETRY_BACKOFF` | duration | `5m` | Delay before a failed row can be claimed again |
| `worker.stale_timeout` | `WORKER_STALE_TIMEOUT` | duration | `15m` | Max duration a row can sit in processing state before reclamation |
| `worker.reaper_interval` | `WORKER_REAPER_INTERVAL` | duration | `1m` | Execution interval of the in-process worker reaper |

#### Logging Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `logging.level` | `LOGGING_LEVEL` | string | `info` | Log level: `debug`, `info`, `warn`, `error` |
| `logging.format` | `LOGGING_FORMAT` | string | `json` | Log output format: `json` or `text` |

#### Telemetry Configuration
| YAML Path | Environment Variable | Type | Default | Description |
|-----------|----------------------|------|---------|-------------|
| `telemetry.enabled` | `TELEMETRY_ENABLED` | bool | `false` | Enable OTel tracer |
| `telemetry.otlp_endpoint` | `TELEMETRY_OTLP_ENDPOINT`| string | `""` | OTLP gRPC endpoint |
| `telemetry.service_name` | `TELEMETRY_SERVICE_NAME` | string | `authorization-service` | Service name in exported traces |
| `telemetry.service_version` | `TELEMETRY_SERVICE_VERSION` | string | `v1.0.0` | Service version in exported traces |

---

## Running Tests

### Unit Tests
```bash
make test
```

### Integration Tests
Requires running Docker environment:
```bash
make test-int
```

### Coverage Report
Generates code coverage maps:
```bash
make coverage
```
View the results by opening `coverage.html` in your browser.

---

## API Endpoints

### gRPC Service Endpoints (Port `9091`)
- **ReBAC Management Service**: `authorization.service.api.v1.RebacManagementService`
  - Roles: `ListRoles`, `GetRole`, `UpsertRole`, `DeleteRole`, `ListRoleUsers`, `ListRoleGroups`
  - Role types catalog: `ListRoleTypes`, `GetRoleType`
  - Permission catalog: `ListAvailablePermissions`
  - Direct permissions: `ListRolePermissions`, `GrantRolePermissions`, `RevokeRolePermissions`, `ListUserPermissions`, `GrantUserPermissions`, `RevokeUserPermissions`, `ListGroupPermissions` (read-only)
  - Role assignments: `ListUserRoles`, `AssignUserRole`, `RemoveUserRole`, `ListGroupRoles`, `AssignGroupRole`, `RemoveGroupRole`
  - Operation status: `GetOperation`
- **Permission Ingestion Service**: `authorization.service.api.v1.PermissionIngestionService`
  - `IngestPermissionUpdate`
- **Authorization Check Service**: `authorization.service.api.v1.AuthorizationCheckService`
  - `BatchCheck` — raw gRPC-only OpenFGA `BatchCheck` endpoint for internal backend search filtering (`1..50` checks per request, `subject`/`relation`/`object` tuples, up to `100` deduplicated `contextual_tuples` per check, positional results with per-item `error` and `error_code`). Access currently relies on private-network reachability to `:9091` (not exposed over REST; no database or OpenFGA model migration required). Follow-ups: caller authentication and object-type scoping ([#171](https://github.com/canonical/authorization-service/issues/171)), caller `contextual_tuples` restrictions ([#172](https://github.com/canonical/authorization-service/issues/172)), and condition `context` support ([#173](https://github.com/canonical/authorization-service/issues/173)).
- **Envoy External Authorization**: `envoy.service.auth.v3.Authorization`
  - `Check`

### ReBAC Management REST API (`/api/v1/*`, Port `8070`)

The `RebacManagementService` is exposed over REST through the gRPC gateway. All
endpoints authenticate an STS `Bearer` token (decoding `sts.v1.TokenClaims`:
`sub`, `tenant_id`, `groups`), resolve an optional `tenant` scope, and inject
ephemeral contextual `group#member` tuples into OpenFGA checks. On non-group
endpoints, omit `tenant` to use the token's `tenant_id` or supply `tenant=""` to
select global scope; `/api/v1/groups/{group_id}/*` endpoints scope strictly to
non-empty `jwt.tenant_id` and reject empty `jwt.tenant_id`, `tenant=""`, or
mismatched `?tenant=` with `403 Forbidden`. List endpoints accept `page_size` up to
100. Non-exact `permission_type` filters accept an optional `resource_type`; omit
it to expand across all applicable resource types.

Asynchronous mutations return `202 Accepted` with
`Location: /api/v1/operations/{operation_id}` (appending `?tenant={tenant}` when
targeting a tenant or global scope other than the caller token's `tenant_id`)
for processing through `permission_update_work`. `PUT /api/v1/roles/{role_id}`
is synchronous and returns `200 OK`. Send `Idempotency-Key` (max 255 bytes, no
control characters; scoped per caller, RPC, and target tenant) on asynchronous
mutations to replay the original operation safely after authorization succeeds;
reusing a key with a different request returns `409 Conflict`.
- Roles: `GET /api/v1/roles`, `GET|PUT|DELETE /api/v1/roles/{role_id}` (returns `isSystem` and `roleTypes`; tenant system roles `admin`, `editor`, `viewer` are provisioned lazily and protected against rename or deletion)
- Role types catalog: `GET /api/v1/role-types` (optional `service`, `resource_type` filters), `GET /api/v1/role-types/{slug}`
- Permission catalog: `GET /api/v1/permissions`
- Direct permissions (keyset-paginated, `resource_type`/`resource_id`/`permission_type`/`exact` filters):
  - `GET|POST|DELETE /api/v1/roles/{role_id}/permissions`
  - `GET|POST|DELETE /api/v1/users/{user_id}/permissions`
  - `GET /api/v1/groups/{group_id}/permissions` (read-only; requires `can_view` on `group:{group_id}` and strict `jwt.tenant_id`)
- Role assignments:
  - `GET /api/v1/users/{user_id}/roles`, `POST /api/v1/users/{user_id}/roles`, `DELETE /api/v1/users/{user_id}/roles/{role_id}`
  - `GET /api/v1/groups/{group_id}/roles`, `POST /api/v1/groups/{group_id}/roles`, `DELETE /api/v1/groups/{group_id}/roles/{role_id}` (`GET` requires `can_view` and `POST`/`DELETE` require `can_edit` on `group:{group_id}` with strict `jwt.tenant_id`)
  - `GET /api/v1/roles/{role_id}/users` lists direct user assignees
  - `GET /api/v1/roles/{role_id}/groups` lists direct group assignees
- Operation status: `GET /api/v1/operations/{operation_id}`

Permission listings are **direct-only** (stored `authorization_tuples`, no
server-side role/group expansion); clients compose effective views from the
`/roles` links plus the direct permission endpoints. All list endpoints return
**opaque, versioned, endpoint-scoped `base64url` cursors** in `next_cursor`
(raw integer sequence IDs and cross-endpoint cursors return `400 Bad Request`).
The generated OpenAPI v2/v3 specs live in `openapi/` (`api.swagger.json`,
`api.yaml`).

#### Authorization Model: `can_edit` Baseline, Attenuation & Type Eligibility

Management resource permission checks use `can_edit` as the baseline grantable
floor combined with **caller attenuation** (callers can grant or revoke at most
the permissions they hold):

- **Hierarchical `can_edit` floor + attenuation**: Standard manageable resource
  types define `can_edit` as the baseline floor, with other relations layered
  concentrically above or below it per resource business logic (for example,
  `can_delete -> can_edit -> can_view` on `tenant` and `generic-asset`).
  - Callers holding only below-baseline access (e.g. `can_view`) are denied
    (`403 Forbidden`) when granting or revoking permissions.
  - Callers holding `can_edit` can grant or revoke `can_edit` and implied lower
    permissions (`can_view`), but cannot escalate to higher-priority permissions
    they do not hold (`can_delete`, or e.g. a higher-priority `can_export`).
  - Independent side relations (neither implying nor implied by `can_edit`)
    require both `can_edit` and the requested relation.
  - `GET /api/v1/users/{user_id}/permissions?permission_type=can_edit` (with or
    without `resource_type`) finds grantable direct permissions across all
    standardized resource types.
  - Direct user permission mutations (`POST`/`DELETE /api/v1/users/{user_id}/permissions`)
    also enforce tenant read access (`can_view` on `tenant:{tenant}`, or
    `assignee` on `role:admin` when `tenant == ""`), and `POST` checks that
    the target user holds `can_view` on `tenant:{tenant}` when `tenant != ""` (`#160`).
- **Core primitive isolation**: Reserved core primitives (`user`, `role`,
  `service`) and ephemeral `group#member` are excluded from `GET /api/v1/permissions`
  and rejected with `400 Bad Request` on `POST` and `DELETE` under
  `/api/v1/{roles,users}/{id}/permissions`. Manageable `group` relations
  (`can_delete`, `can_edit`, `can_view`) are extended on core `type group` in
  `authz/model/services/hook-service/hook-service.fga` (while `core.fga` keeps
  only ephemeral `member`), exposed in `/api/v1/permissions`, and manageable
  using canonical lowercase UUID group IDs; manage role assignments via
  `/api/v1/roles`, `/api/v1/users/{user_id}/roles`, and `/api/v1/groups/{group_id}/roles`.
- **Temporary `*/group` & standardization roadmap**: Federated types lacking
  `can_edit` (such as `support/feature`) are excluded until migrated (`#162`,
  `#163`), except scoped `<service>/group` (`*/group`, e.g. `support/group`)
  types, which remain temporarily assignable via `/api/v1/*/permissions` (checking
  the requested relation directly) until those service modules are migrated (`#162`, `#163`).

### HTTP & Health Check Endpoints (Default Port `8070`)
- `GET /healthz` - Liveness/readiness health check exposed across `serve`, `listen`, and `worker` via `internal/health` (returning `200 OK` with `Content-Type: application/json` and body `{"status":"SERVING"}`).

### Event Ingestion (`PermissionUpdateEnvelope`)
Federated services publish `authorization.service.api.v1.PermissionUpdateEnvelope` messages (via Kafka `permissions.<slug>` or gRPC `PermissionIngestionService`) carrying:
- `operations`: atomic `PermissionOperation` tuple writes/deletes (`tenant` optional on envelope, defaulting to `""` global).
- `resource_events`: `ResourceLifecycleEvent` entries (`RESOURCE_EVENT_OP_CREATED` / `RESOURCE_EVENT_OP_DELETED`, `object` as `"<type>:<id>"`) for roles-only permission backfill on creation, full object tuple cleanup (including manually granted permissions) on deletion, and live catalog tracking in `authorization_resources`.

---

## Envoy External Authorization (Dual Authentication)

The Authorization Service implements Envoy's External Authorization API (`envoy.service.auth.v3.Authorization/Check`), providing policy-based access control and token minting for microservice meshes (e.g., Istio).

### Supported Authentication Methods

The service supports two distinct credential mechanisms:

1. **User Session Authentication**:
   - **Credential**: `Cookie: session_id=<cookie_value>`.
   - **Flow**: `serve` exchanges the session cookie with the Secure Token Service (STS) via `ExchangeSession`, verifies the returned ES256 JWT against `ext_authz_service.jwk_set_url`, and decodes `sts.v1.TokenClaims` (`sub`, `tenant_id`, `groups`) with `DiscardUnknown: true`.
   - **Identity & Contextual Group Mapping**: `serve` maps `sub` to `user:<user_id>`, skips empty entries, injects each validated deduplicated `groups` entry (`canonical/hook-service#458` / `IAM-2505` tracks emitting tenant-scoped group UUIDs from `hook-service`; strict UUID enforcement in `serve` is implemented) as an ephemeral contextual tuple `(user:<user_id>, member, group:<group_id>)`, and rejects malformed group IDs or more than 100 unique groups fail-closed (`403` / `invalid_groups_claim`, logged at `Warn` with `subject`/`tenant` and raw values redacted) before calling OpenFGA. Sessions that omit `groups` (such as Ubuntu One OpenID 2.0 or deployments without `hook-service`) authorize solely via `user:<user_id>`.
   - **Downstream Header**: On successful evaluation, Envoy's `OkHttpResponse` injects `Authorization: Bearer <sts_jwt>`.

2. **Machine-to-Machine (M2M) Authentication**:
   - **Credential**: `Authorization: Bearer <token>` (case-insensitive header extraction).
   - **Flow**: `serve` forwards the raw bearer token directly to STS via `ExchangeToken` without edge signature or issuer verification. STS validates the token against its upstream identity provider (e.g., Ory Hydra) and returns an internal STS JWT.
   - **Internal Verification**: `serve` verifies the returned STS JWT against `ext_authz_service.jwk_set_url` and decodes `sts.v1.TokenClaims`.
   - **Zero-Bypass Policy Evaluation**: `serve` extracts the machine client ID (`sub`) and evaluates OpenFGA checks directly as `user:<client_id>` without any bypass or shortcut. If the machine `TokenClaims` carries `groups`, `serve` applies the same validation and contextual `(user:<client_id>, member, group:<group_id>)` tuple injection as for user sessions.
   - **Downstream Header**: Envoy's `OkHttpResponse` injects the minted internal STS token as `Authorization: Bearer <sts_jwt>`, giving downstream services a uniform token format regardless of caller type.

### Strict Mutual Exclusivity (Option B)

To prevent credential confusion, ambiguous caller identity, or security bypass vulnerabilities, External AuthZ enforces strict mutual exclusivity between credentials:

- **Conflicting Credentials**: If a request supplies **both** a session cookie (`Cookie: session_id=...`) and a Bearer token (`Authorization: Bearer <token>`), the service immediately denies the request with **HTTP 400 Bad Request** (`codes.InvalidArgument`, response body `"conflicting credentials provided"`). The decision is recorded with metric outcome `conflicting_credentials` and `auth_type: "none"`.
- **Missing Credentials**: If a request supplies **neither** a session cookie nor a Bearer token, the request is denied with **HTTP 401 Unauthorized** (`codes.Unauthenticated`, response body `"no credentials provided"`). The decision is recorded with metric outcome `no_credentials` and `auth_type: "none"`.

---

## Service Federation
Service onboarding and federation into Authorization-service are managed through a dedicated pull request workflow, treating the PR as the primary source of truth for configuration and metadata.

If you are a team onboarding your service, you can open your pull request with the dedicated federation template pre-loaded by clicking the button below:

<p align="center">
  <a href="https://github.com/canonical/authorization-service/compare/main...?expand=1&template=federation_onboarding.md">
    <img src="https://img.shields.io/badge/Onboard_Service-Federation_PR_Template-0066cc?style=for-the-badge&logo=github&logoColor=white" alt="Onboard Service with Federation PR Template" />
  </a>
</p>

Alternatively, you can manually select the `federation_onboarding.md` template when opening your Pull Request.

## Contributing
See [CONTRIBUTING.md](CONTRIBUTING.md) for guidelines.

## License
See [LICENSE](LICENSE) file for details.
