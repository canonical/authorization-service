# Spec Delta

## ADDED Requirements

### Requirement: Per-Decision Tenant Match Evaluation on Route Rules
The external authorization service SHALL disable tenant condition enforcement by default (`tenant_enabled = false`) across route evaluations and SHALL enable `tenant_enabled = true` with `user_tenant = claims.GetTenantId()` only when the matched route rule sets `tenant_match: true`.

#### Scenario: Default route rule disables tenant condition enforcement
- **WHEN** an incoming request matches a route rule that omits `tenant_match` or sets `tenant_match: false`, and the caller's STS JWT (`sts.v1.TokenClaims`) has an empty `tenant_id` claim or a different `tenant_id` claim than a conditioned role tuple
- **THEN** the external authorization service evaluates OpenFGA checks with `tenant_enabled = false` and permits the request when the graph relation holds

#### Scenario: Opt-in route rule enforces matching session tenant
- **WHEN** an incoming request matches a route rule with `tenant_match: true` and the caller's STS JWT carries `tenant_id = "300"` matching the conditioned tuple's `tenant = "300"` (or a global tuple with `tenant = ""`)
- **THEN** the external authorization service evaluates OpenFGA checks with `tenant_enabled = true` and `user_tenant = "300"` and permits the request

#### Scenario: Opt-in route rule denies mismatched or empty session tenant
- **WHEN** an incoming request matches a route rule with `tenant_match: true` and the caller relies on a tuple conditioned on `tenant = "300"`, while the STS JWT carries `tenant_id = "400"` or an empty `tenant_id` claim
- **THEN** the external authorization service evaluates OpenFGA checks with `tenant_enabled = true` and denies the request with HTTP `403 Forbidden` and metric reason `openfga_denied`
