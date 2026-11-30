# command-config-validation Specification

## Purpose
Decouples configuration validation and external client initialization by introducing command-scoped validation profiles for each CLI subcommand.
Previously, monolithic configuration loading forced every CLI command to validate options and instantiate integrations for all system components, causing lightweight operations to fail when unused configurations were omitted. Command-scoped validation allows each command to strictly validate and initialize only its necessary components, while distinguishing OpenFGA bootstrap credentials from runtime authorization requirements.
## Requirements
### Requirement: Command-Scoped Configuration Loading and Validation

The configuration subsystem SHALL support command-scoped validation, allowing each CLI command (`serve`, `listen`, `worker`, `migrate`, `seed`, `reaper`, `topics ensure`, `topics list`, `authz write-model`, `authz check`) to validate only its required configuration sections without requiring configuration sections for unused components. Existing command aliases, flags, and environment variables MUST remain supported. Commands reading shutdown configuration MUST validate the settings they use without starting unnecessary servers.

#### Scenario: Running listener command without OpenFGA configuration

- **WHEN** the `listen` CLI command is executed with valid Server, Listener, Postgres, Kafka, Logging, Telemetry, and Metrics configuration but no OpenFGA configuration
- **THEN** configuration validation succeeds and the listener process starts without OpenFGA configuration errors

#### Scenario: Running listener command in platform mode without JWKS configuration

- **WHEN** the `listen` CLI command is executed in `platform` mode with valid Server, Listener, Postgres, Kafka, Logging, Telemetry, and Metrics configuration but no `EXTAUTHZ_JWK_SET_URL` configuration
- **THEN** configuration validation succeeds without requiring `ExtAuthzService` configuration, while validating that Kafka brokers and consumer group are non-empty

#### Scenario: Running listener command in standalone mode without Kafka configuration

- **WHEN** the `listen` CLI command is executed in `standalone` mode with valid Server, Listener (`mode` and federated service registry strategy/slugs), ExtAuthzService (`EXTAUTHZ_JWK_SET_URL`), Postgres, Logging, Telemetry, and Metrics configuration, and no Kafka configuration
- **THEN** configuration validation succeeds without requiring or inspecting `Kafka` configuration

#### Scenario: Running listener command in standalone or hybrid mode without JWKS configuration

- **WHEN** the `listen` CLI command is executed in `standalone` or `hybrid` mode with an empty or invalid `EXTAUTHZ_JWK_SET_URL`
- **THEN** configuration validation fails with an error indicating `ext_authz_service` configuration validation failed

#### Scenario: Running listener command in hybrid mode requires both Kafka and JWKS configuration

- **WHEN** the `listen` CLI command is executed in `hybrid` mode
- **THEN** configuration validation requires valid `Listener` configuration, valid `Kafka` broker/consumer group configuration, and valid `ExtAuthzService` (`EXTAUTHZ_JWK_SET_URL`) configuration

#### Scenario: Running serve command without Kafka configuration

- **WHEN** the `serve` CLI command is executed with valid Server, ExtAuthzService, OpenFGA, Valkey, STS, Postgres, Logging, Telemetry, and Metrics configuration but no Kafka configuration
- **THEN** configuration validation succeeds and the server process starts without Kafka configuration errors

#### Scenario: Running worker command without Kafka configuration

- **WHEN** the `worker` CLI command is executed with valid Server, Worker, OpenFGA, Postgres, Logging, Telemetry, and Metrics configuration but no Kafka configuration
- **THEN** configuration validation succeeds and the worker process starts without Kafka configuration errors

#### Scenario: Running migrate command with minimal required configuration

- **WHEN** the `migrate` CLI command is executed without `--dsn` and with valid PostgreSQL configuration
- **THEN** configuration validation succeeds without requiring Server, OpenFGA, Kafka, Valkey, STS, Worker, Logging, Telemetry, or Metrics configuration

#### Scenario: Running authz write-model command without OpenFGA authorization model ID

- **WHEN** the `authz write-model` CLI command is executed with valid OpenFGA address, store ID, and API key, but no authorization model ID
- **THEN** configuration validation succeeds without requiring `OPENFGA_AUTHORIZATION_MODEL_ID`

#### Scenario: Running serve command without OpenFGA authorization model ID

- **WHEN** the `serve` CLI command is executed with valid OpenFGA address, store ID, and API key, but no authorization model ID
- **THEN** configuration validation fails with an error indicating `OPENFGA_AUTHORIZATION_MODEL_ID` is required for runtime authorization

#### Scenario: Command validation failure for missing required section

- **WHEN** a CLI command is executed and a configuration section required by that command is missing or invalid
- **THEN** configuration validation fails with an error indicating the specific missing or invalid field for that command

#### Scenario: Topics list does not require ingestion credentials

- **WHEN** `topics list` or its `list-topics` alias is run with valid federated service registry settings but missing or invalid Kafka and JWKS settings
- **THEN** the configured or discovered topic names are listed without requiring Kafka or JWKS configuration, regardless of listener mode

#### Scenario: Topics ensure does not require gRPC ingestion credentials

- **WHEN** `topics ensure` or its `ensure-topics` alias is run with valid Kafka, registry, Logging, and Telemetry configuration but no JWKS settings
- **THEN** topic creation proceeds without requiring JWKS configuration, regardless of listener mode

#### Scenario: Reaper and seed do not require authorization dependencies

- **WHEN** `reaper` or database-writing `seed` is run with valid PostgreSQL, applicable Worker, Logging, Telemetry, and shutdown configuration
- **THEN** validation succeeds without OpenFGA, Kafka, STS, Valkey, or JWKS configuration

#### Scenario: Offline seed validation remains offline

- **WHEN** `seed validate` or `seed --dry-run` validates embedded rules or rules in an explicitly supplied directory
- **THEN** it does not require backend configuration or initialize external clients

### Requirement: Command-Scoped Integration Initialization

The integration subsystem SHALL initialize only the external service clients and connections required by the executing CLI command. Globally populated defaults MUST NOT cause unrequested integrations to initialize. Derived settings required by the command MUST remain available. If startup fails after opening connections, the command MUST clean up the initialized connections before exiting.

#### Scenario: Initializing integrations for listener

- **WHEN** integrations are initialized for the `listen` command
- **THEN** Postgres and the federated service registry are initialized in all modes, Kafka consumer initialization is performed only in `platform` and `hybrid` modes, and OpenFGA, STS, and Valkey client connections are omitted
- **AND** JWKS verification settings are available for gRPC ingestion in `standalone` and `hybrid` modes

#### Scenario: Initializing integrations for serve

- **WHEN** integrations are initialized for the `serve` command
- **THEN** Postgres, OpenFGA, Valkey, and STS integrations are initialized, while Kafka consumer initialization is omitted
- **AND** configured JWKS and multitenancy settings remain available for authorization

#### Scenario: Initializing integrations for worker

- **WHEN** integrations are initialized for `worker` with defaults for all configuration sections present
- **THEN** only PostgreSQL and OpenFGA clients are initialized; Kafka, Valkey, and STS connections are omitted

#### Scenario: Initializing integrations for reaper and seed

- **WHEN** integrations are initialized for `reaper` or database-writing `seed`
- **THEN** only PostgreSQL connections are initialized

#### Scenario: Initializing integrations for authz check

- **WHEN** integrations are initialized for `authz check`
- **THEN** PostgreSQL, OpenFGA, requested Valkey, STS, JWKS, and multitenancy settings are available, with no Kafka consumer initialized

#### Scenario: Disabled Valkey remains a supported configuration

- **WHEN** a command requires caching but Valkey is disabled
- **THEN** its supported no-op backend is used without opening a Valkey connection

#### Scenario: Initializing integrations for authz write-model

- **WHEN** `authz write-model` initializes its client, including with other backend defaults present
- **THEN** only its OpenFGA model-writing client is initialized, without requiring an authorization model ID

#### Scenario: Topics commands avoid unrelated connections

- **WHEN** `topics list` or `topics ensure` is executed
- **THEN** listing makes no backend connections and ensuring uses only Kafka administration connections, without joining a consumer group or connecting to PostgreSQL, OpenFGA, STS, or Valkey

#### Scenario: Startup failure releases initialized clients

- **WHEN** a requested client fails to initialize after other requested clients have initialized
- **THEN** initialized clients are cleaned up and the startup error is returned without exposing credentials

### Requirement: Configured connection timeout and safe PostgreSQL parameters

Commands using PostgreSQL MUST preserve configured connection parameter values, including spaces, quotes, and backslashes, and MUST bound connection establishment and the initial readiness ping by the effective connection timeout. Configured STS readiness checks and OpenFGA request timeouts MUST be honored. Cancellation of command execution MUST propagate to initialization and requests.

#### Scenario: Special characters in PostgreSQL connection values

- **WHEN** a command uses a PostgreSQL username, password, database name, or host containing spaces, quotes, or backslashes
- **THEN** the connection parameters received by the PostgreSQL client match the configured values rather than being split or interpreted as additional options

#### Scenario: Custom PostgreSQL timeout expires

- **WHEN** a custom positive connection timeout is supplied and PostgreSQL accepts a connection but does not complete startup or the initial ping
- **THEN** command startup fails within that timeout, subject to scheduling tolerance, rather than using a fixed ten-second timeout

#### Scenario: Invalid configured timeout

- **WHEN** a command requests a backend or shutdown setting with a non-positive configured timeout
- **THEN** validation fails before opening the requested connection or starting the process

#### Scenario: Requested STS eager readiness check

- **WHEN** STS eager readiness checking is configured and STS is unavailable
- **THEN** readiness fails within the configured STS timeout and releases the failed connection

#### Scenario: OpenFGA request timeout

- **WHEN** an OpenFGA operation does not finish within the configured OpenFGA timeout
- **THEN** the operation returns a timeout error rather than waiting indefinitely

### Requirement: Authorization check credential selection

The `authz check` diagnostic command SHALL accept `--token` as a raw Bearer token value in addition to the existing `--cookie` raw Cookie-header value. At least one non-empty credential MUST be provided before initializing backends. When both are provided, both headers MUST be sent with no credential taking precedence, so the existing conflicting-credentials denial can be inspected. Diagnostic logs MUST NOT contain raw credentials.

#### Scenario: Session cookie diagnostic

- **WHEN** `authz check --cookie` is supplied with a Cookie header containing `session_id`
- **THEN** the unchanged Cookie header is sent through the existing session exchange and authorization flow

#### Scenario: Bearer token diagnostic

- **WHEN** `authz check --token` is supplied with a non-empty raw token
- **THEN** the command sends `Authorization: Bearer <token>` through the existing STS token exchange and authorization flow

#### Scenario: Conflicting diagnostic credentials

- **WHEN** a valid `session_id` Cookie header and a non-empty token are both supplied
- **THEN** the command sends both headers and displays the existing HTTP 400 conflicting-credentials denial without an unsafe response assertion

#### Scenario: Missing diagnostic credentials

- **WHEN** neither credential is supplied, or only empty or whitespace-only credential values are supplied
- **THEN** the command fails credential validation before opening backend connections

### Requirement: Migration connection source precedence

The `migrate` command SHALL use an explicitly supplied `--dsn` in preference to PostgreSQL configuration. Only omission of `--dsn` SHALL trigger fallback to PostgreSQL configuration, using existing flag, environment, file, and default precedence. Explicit empty, whitespace-only, or syntactically invalid DSNs MUST fail without fallback. An explicit valid DSN MUST NOT require unrelated configuration. Existing migration arguments and embedded migrations MUST remain unchanged. When an explicit DSN omits a positive connection timeout, startup MUST use the existing ten-second default.

#### Scenario: Explicit migration DSN wins

- **WHEN** a valid explicit `--dsn` and conflicting or invalid PostgreSQL configuration are supplied
- **THEN** migration uses the explicit DSN without validating the ignored PostgreSQL configuration

#### Scenario: Migration falls back to configured PostgreSQL

- **WHEN** `--dsn` is omitted and PostgreSQL configuration is valid
- **THEN** the command constructs its connection using existing PostgreSQL flag-over-environment-over-file-over-default precedence and honors the configured connection timeout

#### Scenario: Explicit empty DSN fails

- **WHEN** `--dsn` is explicitly supplied as empty or whitespace-only, even if PostgreSQL configuration is valid
- **THEN** the command fails before connecting and does not fall back

#### Scenario: Explicit invalid DSN fails

- **WHEN** an explicit DSN is syntactically invalid
- **THEN** the command reports a connection configuration error without retrying with PostgreSQL configuration or exposing the raw DSN

#### Scenario: Fallback configuration is invalid

- **WHEN** `--dsn` is omitted and required PostgreSQL settings are invalid
- **THEN** the command reports the PostgreSQL validation error before connecting

### Requirement: Telemetry cleanup on every command exit

Any command that initializes telemetry SHALL invoke its shutdown hook on success, execution failure, and later initialization failure using a bounded context independent of the cancelled execution context. Short-lived commands MUST NOT start health or metrics servers merely to obtain cleanup.

#### Scenario: Short-lived check cleanup

- **WHEN** `authz check` initializes telemetry and then succeeds, returns a denial, fails a backend call, or fails later initialization
- **THEN** telemetry shutdown is attempted once within the configured shutdown budget

#### Scenario: Empty seed input cleanup

- **WHEN** database-writing `seed` initializes telemetry but discovers no seed files
- **THEN** telemetry shutdown still runs before the command returns

#### Scenario: Fatal component error cleanup

- **WHEN** a supervised process stops because a component returns an error
- **THEN** telemetry shutdown is attempted even though the command returns the component error

