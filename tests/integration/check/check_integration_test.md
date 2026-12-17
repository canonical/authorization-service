# Envoy External Authorisation Integration Test

This document provides a brief explanation of how the Envoy External Authorisation integration test suite works.

The integration test suite is located in [check_integration_test.go](file:///home/barco/GolandProjects/authorization-service/tests/integration/check/check_integration_test.go).

---

## Architecture Overview

The purpose of this test is to validate the full, end-to-end network contract and protocol translation between **Envoy Proxy**, **Authorization-service (ExternalAuthzService)**, and **OpenFGA**.

Rather than spinning up a heavy Kubernetes cluster or a service mesh like Istio, the test sets up a lightweight, containerised environment locally using `testcontainers-go`.

```mermaid
sequenceDiagram
    autonumber
    actor Client as HTTP Client
    participant Envoy as Envoy Proxy (Docker Container)
    participant Authorization-service as Authorization-service gRPC Server (Host Loopback)
    participant STS as STS (Mock)
    participant FGA as OpenFGA (Docker Container)

    Client->>Envoy: HTTP GET /api/resource (with session Cookie)
    Note over Envoy: ext_authz HTTP filter intercepts request
    Envoy->>Authorization-service: gRPC CheckRequest (Headers and Cookies)
    Authorization-service->>STS: ExchangeSession(Cookie)
    STS-->>Authorization-service: Access Token (JWT)
    Note over Authorization-service: Extract 'sub', 'tenant_id', and 'groups' from TokenClaims
    Authorization-service->>FGA: BatchCheck (with contextual group tuples)
    FGA-->>Authorization-service: BatchCheckResponse (Allowed)
    Authorization-service-->>Envoy: gRPC CheckResponse (OK, adds Authorization Bearer)
    Envoy->>Client: HTTP 200 OK (forwarded upstream)
```

---

## Key Components of the Test

### 1. OpenFGA Container
- A temporary, real OpenFGA docker container is spawned.
- The compiled modular authorization model is uploaded to a temporary test store.
- Relationship tuples `(user:alice, assignee, role:r1)`, `(group:11111111-1111-4111-8111-111111111111#member, assignee, role:r-eng)`, and `(role:r-eng#assignee, can_edit, generic-asset:doc-1)` are persisted in OpenFGA without conditions.

### 2. Local gRPC Server
- Authorization-service's `ExternalAuthzService` is instantiated on the host machine.
- It is registered onto a standard Go `grpc.Server` listening on a dynamic, free TCP port on `0.0.0.0` (to accept bridge gateway interface connections from Docker).
- Dependencies like STS, OIDC ID Token Verifier, and Resource Mapper are mocked using `gomock` to isolate session exchanges and JWT validation, whilst keeping the OpenFGA integration 100% real.

### 3. Envoy Container
- An official `envoyproxy/envoy:v1.30.0` container is spawned.
- A dynamic, minimised bootstrap configuration is passed into the container using Testcontainers' `Files` field, mapping it to `/etc/envoy/envoy.yaml`.
- The `ext_authz` filter is configured to point back to the local host's gRPC port via `host.testcontainers.internal`.
- **Mock Upstream:** To avoid launching another dummy container to act as the backend application, we route Envoy's routing table to Envoy's own administration server (`127.0.0.1:9901`). When authorisation is successful, Envoy forwards the request internally, resulting in an HTTP `200 OK` response.

---

## Scenarios Tested

The suite verifies four distinct behaviours:

### Scenario A: Authenticated Allow
- **Setup:** The mocked user token contains `"sub": "alice@example.com"` and `"tenant_id": "Canonical"`.
- **Action:** An HTTP request with a valid cookie is sent to Envoy.
- **Assertion:** The persisted `(user:alice, assignee, role:r1)` tuple satisfies the OpenFGA check, `allow`/`ok` is recorded, and Envoy returns `200 OK`.

### Scenario D: Contextual Groups From STS TokenClaims
- **Setup:** Global tenancy is enabled. The mocked user token contains `"tenant_id": "Canonical"` and `"groups": ["11111111-1111-4111-8111-111111111111", "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"]`. No `user -> group` tuple is persisted in OpenFGA.
- **Action:** An HTTP request for `/ready` is sent to Envoy.
- **Assertion:** Authorization-service deduplicates the groups, injects `(user:charlie@example.com, member, group:11111111-1111-4111-8111-111111111111)` and `(user:charlie@example.com, member, group:22222222-2222-4222-8222-222222222222)` as contextual tuples, resolves `group:11111111-1111-4111-8111-111111111111#member -> role:r-eng#assignee -> generic-asset:doc-1`, records `allow`/`ok`, and Envoy returns `200 OK`.

### Scenario E: Omitted Groups Claim
- **Setup:** The mocked user token omits `groups`.
- **Action:** An HTTP request for `/ready` is sent to Envoy.
- **Assertion:** No contextual tuples are injected, `deny`/`openfga_denied` is recorded, and Envoy returns `403 Forbidden`.

### Scenario F: Malformed or Excessive Groups Claim
- **Setup:** The mocked user token contains `"groups": ["11111111-1111-4111-8111-111111111111", "g-eng"]` or 101 unique groups.
- **Action:** An HTTP request for `/ready` is sent to Envoy.
- **Assertion:** Authorization-service denies the request fail-closed with `403 Forbidden` (`invalid_groups_claim`) before calling OpenFGA.
