//go:build integration

package check

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unsafe"

	"github.com/coreos/go-oidc/v3/oidc"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/model/rules"
	authz "github.com/canonical/authorization-service/internal/service/authz"
	authzMocks "github.com/canonical/authorization-service/internal/service/authz/mocks"
	"github.com/canonical/authorization-service/tests/integration/suite"
)


type recordedCheckMetric struct {
	result   string
	reason   string
	authType string
}

type recordingAuthzMetrics struct {
	mu     sync.Mutex
	checks []recordedCheckMetric
}

func (m *recordingAuthzMetrics) RecordCheck(result, reason, authType string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.checks = append(m.checks, recordedCheckMetric{result: result, reason: reason, authType: authType})
}
func (m *recordingAuthzMetrics) ObserveSTSExchange(string, time.Duration) {}
func (m *recordingAuthzMetrics) ObserveResourceMap(time.Duration)         {}
func (m *recordingAuthzMetrics) ObserveOpenFGACheck(time.Duration)        {}

func (m *recordingAuthzMetrics) reset() []recordedCheckMetric {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.checks
	m.checks = nil
	return out
}
// newTestIDToken creates an *oidc.IDToken with the given claims JSON set via reflection.
func newTestIDToken(t *testing.T, claimsJSON []byte) *oidc.IDToken {
	t.Helper()
	token := &oidc.IDToken{}
	rv := reflect.ValueOf(token).Elem()
	f := rv.FieldByName("claims")
	f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	f.Set(reflect.ValueOf(claimsJSON))
	return token
}

func TestCheck_EnvoyIntegration(t *testing.T) {
	ctx := context.Background()

	// 1. Start a temporary OpenFGA container
	fgaReq := testcontainers.ContainerRequest{
		Image:        "openfga/openfga:v1.14.1",
		ExposedPorts: []string{"8080/tcp"},
		Cmd:          []string{"run"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
	}
	fgaCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: fgaReq,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("failed to start OpenFGA: %v", err)
	}
	defer func() { _ = fgaCtr.Terminate(ctx) }()

	fgaPort, err := fgaCtr.MappedPort(ctx, "8080/tcp")
	if err != nil {
		t.Fatalf("failed to get OpenFGA port: %v", err)
	}
	fgaHost, err := fgaCtr.Host(ctx)
	if err != nil {
		t.Fatalf("failed to get OpenFGA host: %v", err)
	}
	fgaAddr := fmt.Sprintf("http://%s", net.JoinHostPort(fgaHost, fgaPort.Port()))

	// 2. Initialize OpenFGA test store and upload modular model
	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: fgaAddr})
	if err != nil {
		t.Fatalf("failed to create OpenFGA client: %v", err)
	}
	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "check-test-store"}).Execute()
	if err != nil {
		t.Fatalf("failed to create OpenFGA store: %v", err)
	}
	storeID := store.GetId()
	fgaClient.SetStoreId(storeID)

	cfg := &config.Config{
		OpenFGA: &config.OpenFGAConfig{
			Address: fgaAddr,
			Timeout: 10 * time.Second,
		},
	}
	err = cmdauthz.WriteAuthorizationModel(ctx, storeID, cfg, suite.TestLogger)
	if err != nil {
		t.Fatalf("failed to write authorization model: %v", err)
	}

	// 3. Write test tuples (role:r1 assignee for Alice, plus group->role->asset chain)
	testTuples := []client.ClientTupleKey{
		{
			User:     "user:alice",
			Relation: "assignee",
			Object:   "role:r1",
			Condition: &openfga.RelationshipCondition{
				Name: "tenant_match",
				Context: &map[string]interface{}{
					"tenant": "Canonical",
				},
			},
		},
		{
			User:     "group:g-eng#member",
			Relation: "assignee",
			Object:   "role:r-eng",
			Condition: &openfga.RelationshipCondition{
				Name: "tenant_match",
				Context: &map[string]interface{}{
					"tenant": "Canonical",
				},
			},
		},
		{
			User:     "role:r-eng#assignee",
			Relation: "editor",
			Object:   "generic-asset:doc-1",
		},
	}
	_, err = fgaClient.Write(ctx).Body(client.ClientWriteRequest{Writes: testTuples}).Execute()
	if err != nil {
		t.Fatalf("failed to write test tuples: %v", err)
	}

	// 4. Set up the local gRPC server listening on 0.0.0.0 (dynamic port)
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("failed to listen on all interfaces: %v", err)
	}
	grpcPort := l.Addr().(*net.TCPAddr).Port

	grpcServer := grpc.NewServer()

	// Set up Gomock controller and mock dependencies
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authzMocks.NewMockSecurityTokenServiceClient(ctrl)
	mockVerifier := authzMocks.NewMockoidcVerifier(ctrl)
	mockResourceMapper := authzMocks.NewMockResourceMapperInterface(ctrl)

	// Configure mock expectations for STS cookie-to-token exchange and verifier verification
	accessTokenAlice := "alice.token"
	accessTokenBob := "bob.token"
	accessTokenCharlieGroups := "charlie.groups.token"
	accessTokenCharlieNoGroups := "charlie.nogroups.token"
	accessTokenCharlieBadGroup := "charlie.badgroup.token"
	accessTokenCharlieTooManyGroups := "charlie.toomanygroups.token"

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, req *stsv1.ExchangeRequest, opts ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
			switch req.GetSessionCookie() {
			case "valid-session-alice":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenAlice}, nil
			case "valid-session-bob":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenBob}, nil
			case "valid-session-charlie-groups":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenCharlieGroups}, nil
			case "valid-session-charlie-nogroups":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenCharlieNoGroups}, nil
			case "valid-session-charlie-badgroup":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenCharlieBadGroup}, nil
			case "valid-session-charlie-toomanygroups":
				return &stsv1.ExchangeResponse{AccessToken: accessTokenCharlieTooManyGroups}, nil
			default:
				return nil, fmt.Errorf("invalid session cookie: %s", req.GetSessionCookie())
			}
		}).
		AnyTimes()

	claimsAliceJSON, _ := json.Marshal(map[string]any{"sub": "alice@example.com", "tenant_id": "Canonical"})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenAlice).
		Return(newTestIDToken(t, claimsAliceJSON), nil).
		AnyTimes()

	claimsBobJSON, _ := json.Marshal(map[string]any{"sub": "bob@example.com", "tenant_id": "Ubuntu"})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenBob).
		Return(newTestIDToken(t, claimsBobJSON), nil).
		AnyTimes()

	claimsCharlieGroupsJSON, _ := json.Marshal(map[string]any{
		"sub":       "charlie@example.com",
		"tenant_id": "Canonical",
		"groups":    []string{"g-eng", "g-eng", "g-other"},
	})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenCharlieGroups).
		Return(newTestIDToken(t, claimsCharlieGroupsJSON), nil).
		AnyTimes()

	claimsCharlieNoGroupsJSON, _ := json.Marshal(map[string]any{
		"sub":       "charlie-nogroups@example.com",
		"tenant_id": "Canonical",
	})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenCharlieNoGroups).
		Return(newTestIDToken(t, claimsCharlieNoGroupsJSON), nil).
		AnyTimes()

	claimsCharlieBadGroupJSON, _ := json.Marshal(map[string]any{
		"sub":       "charlie-badgroup@example.com",
		"tenant_id": "Canonical",
		"groups":    []string{"g-eng#member"},
	})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenCharlieBadGroup).
		Return(newTestIDToken(t, claimsCharlieBadGroupJSON), nil).
		AnyTimes()

	excessGroups := make([]string, 101)
	for i := range excessGroups {
		excessGroups[i] = fmt.Sprintf("g-%03d", i)
	}
	claimsCharlieTooManyGroupsJSON, _ := json.Marshal(map[string]any{
		"sub":       "charlie-toomanygroups@example.com",
		"tenant_id": "Canonical",
		"groups":    excessGroups,
	})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessTokenCharlieTooManyGroups).
		Return(newTestIDToken(t, claimsCharlieTooManyGroupsJSON), nil).
		AnyTimes()

	tenantCanonical := "Canonical"

	// Mock resource mapper mapping HTTP request to our written relation tuple
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "alice@example.com", "GET", "/ready").
		Return([]client.ClientBatchCheckItem{
			{User: "user:alice", Relation: "assignee", Object: "role:r1", CorrelationId: "corr-alice"},
		}, &rules.RuleWithTuples{Id: "rule-alice", Tenant: &tenantCanonical}, nil).
		AnyTimes()

	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "bob@example.com", "GET", "/ready").
		Return([]client.ClientBatchCheckItem{
			{User: "user:alice", Relation: "assignee", Object: "role:r1", CorrelationId: "corr-bob"}, // bob tries to evaluate Alice's access
		}, &rules.RuleWithTuples{Id: "rule-bob", Tenant: &tenantCanonical}, nil).
		AnyTimes()

	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "charlie@example.com", "GET", "/ready").
		Return([]client.ClientBatchCheckItem{
			{User: "user:charlie@example.com", Relation: "editor", Object: "generic-asset:doc-1", CorrelationId: "corr-charlie"},
		}, &rules.RuleWithTuples{Id: "rule-docs", Tenant: &tenantCanonical}, nil).
		AnyTimes()

	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "charlie-nogroups@example.com", "GET", "/ready").
		Return([]client.ClientBatchCheckItem{
			{User: "user:charlie-nogroups@example.com", Relation: "editor", Object: "generic-asset:doc-1", CorrelationId: "corr-charlie-nogroups"},
		}, &rules.RuleWithTuples{Id: "rule-docs", Tenant: &tenantCanonical}, nil).
		AnyTimes()

	// Instantiate ExternalAuthzService with MultitenancyEnabled = true and register
	metrics := &recordingAuthzMetrics{}
	extSvcMultitenant := authz.NewExternalAuthzService(
		mockVerifier,
		mockSTS,
		mockResourceMapper,
		fgaClient,
		true, // multitenancyEnabled = true
		metrics,
		suite.TestLogger,
		noop.NewTracerProvider().Tracer("test"),
	)
	extSvcMultitenant.Register(grpcServer)

	go func() {
		if err := grpcServer.Serve(l); err != nil {
			t.Logf("gRPC server stopped: %v", err)
		}
	}()
	defer grpcServer.GracefulStop()

	// 5. Start a temporary Envoy container with ext_authz pointing to our local gRPC server
	envoyConfigYAML := fmt.Sprintf(`
admin:
  address:
    socket_address:
      address: 0.0.0.0
      port_value: 9901
static_resources:
  listeners:
  - name: listener_0
    address:
      socket_address:
        address: 0.0.0.0
        port_value: 10000
    filter_chains:
    - filters:
      - name: envoy.filters.network.http_connection_manager
        typed_config:
          "@type": type.googleapis.com/envoy.extensions.filters.network.http_connection_manager.v3.HttpConnectionManager
          stat_prefix: ingress_http
          route_config:
            name: local_route
            virtual_hosts:
            - name: local_service
              domains: ["*"]
              routes:
              - match:
                  prefix: "/"
                route:
                  cluster: mock_upstream
          http_filters:
          - name: envoy.filters.http.ext_authz
            typed_config:
              "@type": type.googleapis.com/envoy.extensions.filters.http.ext_authz.v3.ExtAuthz
              grpc_service:
                envoy_grpc:
                  cluster_name: authorization-service_authz
                timeout: 5s
              transport_api_version: V3
          - name: envoy.filters.http.router
            typed_config:
              "@type": type.googleapis.com/envoy.extensions.filters.http.router.v3.Router
  clusters:
  - name: authorization-service_authz
    type: LOGICAL_DNS
    dns_lookup_family: V4_ONLY
    lb_policy: ROUND_ROBIN
    http2_protocol_options: {}
    load_assignment:
      cluster_name: authorization-service_authz
      endpoints:
      - lb_endpoints:
        - endpoint:
            address:
              socket_address:
                address: host.testcontainers.internal
                port_value: %d
  - name: mock_upstream
    type: LOGICAL_DNS
    dns_lookup_family: V4_ONLY
    lb_policy: ROUND_ROBIN
    load_assignment:
      cluster_name: mock_upstream
      endpoints:
      - lb_endpoints:
        - endpoint:
            address:
              socket_address:
                address: 127.0.0.1
                port_value: 9901
`, grpcPort)

	envoyReq := testcontainers.ContainerRequest{
		Image:           "envoyproxy/envoy:v1.30.0",
		ExposedPorts:    []string{"10000/tcp"},
		HostAccessPorts: []int{grpcPort},
		Files: []testcontainers.ContainerFile{
			{
				Reader:            strings.NewReader(envoyConfigYAML),
				ContainerFilePath: "/etc/envoy/envoy.yaml",
				FileMode:          0644,
			},
		},
		WaitingFor: wait.ForLog("starting workers").WithStartupTimeout(30 * time.Second),
	}

	envoyCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: envoyReq,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("failed to start Envoy: %v", err)
	}
	defer func() { _ = envoyCtr.Terminate(ctx) }()

	envoyHost, err := envoyCtr.Host(ctx)
	if err != nil {
		t.Fatalf("failed to get Envoy host: %v", err)
	}
	envoyPort, err := envoyCtr.MappedPort(ctx, "10000/tcp")
	if err != nil {
		t.Fatalf("failed to get Envoy mapped port: %v", err)
	}
	envoyAddr := fmt.Sprintf("http://%s", net.JoinHostPort(envoyHost, envoyPort.Port()))

	// 6. Run Test Cases

	// --- Case A: Multitenancy Enabled - Matching tenant (Canonical) ---
	reqA, _ := http.NewRequest("GET", envoyAddr+"/ready", nil)
	reqA.Header.Set("Cookie", "session_id=valid-session-alice")
	respA, err := http.DefaultClient.Do(reqA)
	if err != nil {
		t.Fatalf("Case A failed: %v", err)
	}
	defer respA.Body.Close()

	if respA.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(respA.Body)
		t.Errorf("Case A: expected status %d, got %d. Body: %s", http.StatusOK, respA.StatusCode, string(body))
	}
	// Assert Authorization header was forwarded to mock_upstream (which is Envoy's admin port, and returns 200)
	if respA.StatusCode == http.StatusOK {
		t.Log("Case A: successfully authenticated and authorised")
	}
	if got := metrics.reset(); !reflect.DeepEqual(got, []recordedCheckMetric{{result: "allow", reason: "ok", authType: "cookie"}}) {
		t.Errorf("Case A: recorded metrics = %+v, want allow/ok", got)
	}

	// --- Case B: Multitenancy Enabled - Mismatched tenant (Ubuntu) ---
	reqB, _ := http.NewRequest("GET", envoyAddr+"/ready", nil)
	reqB.Header.Set("Cookie", "session_id=valid-session-bob")
	respB, err := http.DefaultClient.Do(reqB)
	if err != nil {
		t.Fatalf("Case B failed: %v", err)
	}
	defer respB.Body.Close()

	if respB.StatusCode != http.StatusForbidden {
		t.Errorf("Case B: expected status %d, got %d", http.StatusForbidden, respB.StatusCode)
	} else {
		body, _ := io.ReadAll(respB.Body)
		expectedBody := "access denied for user bob@example.com"
		if string(body) != expectedBody {
			t.Errorf("Case B: expected body %q, got %q", expectedBody, string(body))
		}
		t.Log("Case B: successfully blocked access with 403 Forbidden on tenant mismatch")
	}

	// --- Case D: Contextual groups (deduplicated) -> role#assignee -> generic-asset ---
	reqD, _ := http.NewRequest("GET", envoyAddr+"/ready", nil)
	reqD.Header.Set("Cookie", "session_id=valid-session-charlie-groups")
	respD, err := http.DefaultClient.Do(reqD)
	if err != nil {
		t.Fatalf("Case D failed: %v", err)
	}
	bodyD, _ := io.ReadAll(respD.Body)
	respD.Body.Close()
	if respD.StatusCode != http.StatusOK {
		t.Errorf("Case D: expected status %d, got %d. Body: %s", http.StatusOK, respD.StatusCode, string(bodyD))
	}
	if got := metrics.reset(); !reflect.DeepEqual(got, []recordedCheckMetric{{result: "allow", reason: "ok", authType: "cookie"}}) {
		t.Errorf("Case D: recorded metrics = %+v, want allow/ok", got)
	}

	// --- Case E: Empty groups omits contextual tuples -> denied ---
	reqE, _ := http.NewRequest("GET", envoyAddr+"/ready", nil)
	reqE.Header.Set("Cookie", "session_id=valid-session-charlie-nogroups")
	respE, err := http.DefaultClient.Do(reqE)
	if err != nil {
		t.Fatalf("Case E failed: %v", err)
	}
	respE.Body.Close()
	if respE.StatusCode != http.StatusForbidden {
		t.Errorf("Case E: expected status %d, got %d", http.StatusForbidden, respE.StatusCode)
	}
	if got := metrics.reset(); !reflect.DeepEqual(got, []recordedCheckMetric{{result: "deny", reason: "openfga_denied", authType: "cookie"}}) {
		t.Errorf("Case E: recorded metrics = %+v, want deny/openfga_denied", got)
	}

	// --- Case F: Malformed or >100 groups denied fail-closed before OpenFGA ---
	for _, cookie := range []string{"valid-session-charlie-badgroup", "valid-session-charlie-toomanygroups"} {
		reqF, _ := http.NewRequest("GET", envoyAddr+"/ready", nil)
		reqF.Header.Set("Cookie", "session_id="+cookie)
		respF, err := http.DefaultClient.Do(reqF)
		if err != nil {
			t.Fatalf("Case F (%s) failed: %v", cookie, err)
		}
		respF.Body.Close()
		if respF.StatusCode != http.StatusForbidden {
			t.Errorf("Case F (%s): expected status %d, got %d", cookie, http.StatusForbidden, respF.StatusCode)
		}
		if got := metrics.reset(); !reflect.DeepEqual(got, []recordedCheckMetric{{result: "deny", reason: "invalid_groups_claim", authType: "cookie"}}) {
			t.Errorf("Case F (%s): recorded metrics = %+v, want deny/invalid_groups_claim", cookie, got)
		}
	}

	// 7. Tear down the multitenant server and spin up a non-multitenant one to test bypass
	grpcServer.Stop()

	l2, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatalf("failed to listen on all interfaces: %v", err)
	}
	grpcPort2 := l2.Addr().(*net.TCPAddr).Port

	grpcServer2 := grpc.NewServer()

	extSvcSingleTenant := authz.NewExternalAuthzService(
		mockVerifier,
		mockSTS,
		mockResourceMapper,
		fgaClient,
		false, // multitenancyEnabled = false
		nil,
		suite.TestLogger,
		noop.NewTracerProvider().Tracer("test"),
	)
	extSvcSingleTenant.Register(grpcServer2)

	go func() {
		if err := grpcServer2.Serve(l2); err != nil {
			t.Logf("gRPC server 2 stopped: %v", err)
		}
	}()
	defer grpcServer2.GracefulStop()

	// Start a second Envoy pointing to the non-multitenant gRPC port
	envoyConfigYAML2 := strings.ReplaceAll(envoyConfigYAML, fmt.Sprintf("port_value: %d", grpcPort), fmt.Sprintf("port_value: %d", grpcPort2))
	envoyReq2 := testcontainers.ContainerRequest{
		Image:           "envoyproxy/envoy:v1.30.0",
		ExposedPorts:    []string{"10000/tcp"},
		HostAccessPorts: []int{grpcPort2},
		Files: []testcontainers.ContainerFile{
			{
				Reader:            strings.NewReader(envoyConfigYAML2),
				ContainerFilePath: "/etc/envoy/envoy.yaml",
				FileMode:          0644,
			},
		},
		WaitingFor: wait.ForLog("starting workers").WithStartupTimeout(30 * time.Second),
	}

	envoyCtr2, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: envoyReq2,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("failed to start Envoy 2: %v", err)
	}
	defer func() { _ = envoyCtr2.Terminate(ctx) }()

	envoyHost2, err := envoyCtr2.Host(ctx)
	if err != nil {
		t.Fatalf("failed to get Envoy 2 host: %v", err)
	}
	envoyPort2, err := envoyCtr2.MappedPort(ctx, "10000/tcp")
	if err != nil {
		t.Fatalf("failed to get Envoy 2 mapped port: %v", err)
	}
	envoyAddr2 := fmt.Sprintf("http://%s", net.JoinHostPort(envoyHost2, envoyPort2.Port()))

	// --- Case C: Multitenancy Disabled - Bob's token (Ubuntu) bypasses match constraint ---
	reqC, _ := http.NewRequest("GET", envoyAddr2+"/ready", nil)
	reqC.Header.Set("Cookie", "session_id=valid-session-bob")
	respC, err := http.DefaultClient.Do(reqC)
	if err != nil {
		t.Fatalf("Case C failed: %v", err)
	}
	defer respC.Body.Close()

	if respC.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(respC.Body)
		t.Errorf("Case C: expected status %d, got %d. Body: %s", http.StatusOK, respC.StatusCode, string(body))
	} else {
		t.Log("Case C: successfully bypassed tenant mismatch check because global tenancy is disabled")
	}
}
