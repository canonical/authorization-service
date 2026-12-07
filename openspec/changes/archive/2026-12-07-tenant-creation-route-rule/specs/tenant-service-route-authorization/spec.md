## ADDED Requirements

### Requirement: Creating a tenant requires access to the portal
The Authorization Service SHALL allow `POST /api/v0/tenants` only when the caller has `can_access` on `service:portal`. The Tenant Service makes the caller the admin of the new tenant, unless the request sets `skip_membership`.

#### Scenario: A portal user creates a tenant
- **WHEN** a caller with `can_access` on `service:portal` sends `POST /api/v0/tenants`
- **THEN** the Authorization Service allows the request

#### Scenario: A caller without access to the portal is denied
- **WHEN** a caller with no `can_access` on `service:portal` sends `POST /api/v0/tenants`
- **THEN** the Authorization Service denies the request
