# Spec Delta

## ADDED Requirements

### Requirement: Optional Per-Rule Tenant Match Flag in Route Rules
Route rules in `rules.yaml` SHALL support an optional boolean `tenant_match` (`tenantMatch`) field that defaults to `false`, and the rule seeder SHALL persist that flag on the compiled `authorization_rule` record.

#### Scenario: Omitting tenant_match defaults to false
- **WHEN** a `rules.yaml` file defines a route rule without `tenant_match`
- **THEN** validation succeeds and `seed` persists the compiled `authorization_rule` with `tenant_match = false`

#### Scenario: Enabling tenant_match on a session-scoped route rule
- **WHEN** a `rules.yaml` file defines a route rule with `tenant_match: true` (or `tenantMatch: true`)
- **THEN** validation succeeds and `seed` persists the compiled `authorization_rule` with `tenant_match = true`
