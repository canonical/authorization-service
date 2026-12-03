# command-config-validation Spec Delta

## ADDED Requirements

### Requirement: Offline Validation Commands Bypass Configuration Loading
Offline validation commands (`authz validate` and `authz write-model --dry-run`) SHALL bypass `config.LoadConfigFor` and operate using only CLI flags without requiring OpenFGA, PostgreSQL, or any other environment or component configuration.

#### Scenario: Running authz validate without any environment configuration
- **WHEN** the `authz validate` CLI command is executed with no OpenFGA, PostgreSQL, or other environment variables configured
- **THEN** the command does not fail configuration validation and runs offline model and rules validation using only CLI logging flags

#### Scenario: Running authz write-model --dry-run without OpenFGA configuration
- **WHEN** the `authz write-model --dry-run` CLI command is executed with no OpenFGA address, store ID, or API key configured
- **THEN** the command does not fail configuration validation and runs offline model and rules validation using only CLI logging flags
