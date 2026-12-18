# Spec Delta: rebac-management-api

## MODIFIED Requirements

### Requirement: Role Assignee Listing
The service SHALL expose `GET /api/v1/roles/{role_id}/users` returning user IDs directly assigned to an active role in the target tenant. The service SHALL expose `GET /api/v1/roles/{role_id}/groups` returning canonical group UUIDs directly assigned to an active role in the target tenant. Both endpoints SHALL use cursor pagination (`after`, `page_size`). Reads SHALL require tenant read access and SHALL exclude soft-deleted roles and group-inherited user assignments.

#### Scenario: Listing users assigned to a role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` for an active role in the target tenant
- **THEN** `serve` returns HTTP `200 OK` with the directly assigned user IDs ordered by cursor sequence and a `next_cursor` when more results exist

#### Scenario: Listing groups assigned to a role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/groups` for an active role in the target tenant
- **THEN** `serve` returns HTTP `200 OK` with the directly assigned canonical group UUIDs ordered by cursor sequence and a `next_cursor` when more results exist

#### Scenario: Rejecting role-assignee listing for an unknown or deleted role
- **WHEN** an authorized caller invokes `GET /api/v1/roles/{role_id}/users` or `GET /api/v1/roles/{role_id}/groups` for a role that does not exist, belongs to another tenant, or is soft-deleted
- **THEN** `serve` returns HTTP `404 Not Found` / gRPC `NotFound`
