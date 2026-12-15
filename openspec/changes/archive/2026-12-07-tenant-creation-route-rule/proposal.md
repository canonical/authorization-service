## Why

The Tenant Service changes who can create a tenant. A user creates a tenant with `POST /api/v0/tenants` and becomes its admin. Before, only platform admins could create a tenant. Two rules name routes that the Tenant Service does not serve: `GET /api/v0/tenants/{tenant_id}` and `PATCH /api/v0/tenants/{tenant_id}/users/{user_id}`.

## What Changes

- `POST /api/v0/tenants` needs `can_access` on `service:portal`, not the `admin` role.
- The 2 rules for routes that do not exist are removed.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

- `tenant-service-route-authorization`: the rule of `POST /api/v0/tenants`.

## Impact

`authz/model/services/tenant-service/rules.yaml`. No change to the model. A platform admin who creates a tenant needs `can_access` on `service:portal`, as for `GET /api/v0/me/tenants`.
