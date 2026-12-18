# Spec Delta: external-authorization

## MODIFIED Requirements

### Requirement: Ephemeral Core Group Memberships Without Persistence
Core `type group` `member` relations SHALL stay ephemeral contextual tuples and SHALL NOT be persisted. Ingestion and `worker` SHALL reject persisted `(group:*, member)` operations and non-UUID `group:<id>` targets. Persisted `can_view`, `can_edit`, and `can_delete` grants on `group:<uuid>` and `group:<uuid>#member` subjects SHALL be allowed.

#### Scenario: Rejecting persisted writes targeting core type group
- **WHEN** an ingestion envelope or worker row contains a write or delete operation targeting `(group:*, member)` or a non-UUID `group:<id>` object
- **THEN** ingestion validation and the async worker permanently reject the operation without applying it to OpenFGA
