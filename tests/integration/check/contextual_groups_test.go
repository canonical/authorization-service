//go:build integration

// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package check

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	envoyAuth "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	envoyType "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/service/authz"
	authzMocks "github.com/canonical/authorization-service/internal/service/authz/mocks"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestCheck_ContextualGroups_Integration(t *testing.T) {
	ctx := context.Background()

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
		t.Fatalf("failed to start OpenFGA container: %v", err)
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

	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: fgaAddr})
	if err != nil {
		t.Fatalf("failed to create OpenFGA client: %v", err)
	}
	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "contextual-groups-store"}).Execute()
	if err != nil {
		t.Fatalf("failed to create OpenFGA store: %v", err)
	}
	storeID := store.GetId()
	fgaClient.SetStoreId(storeID)

	cfg := &config.Config{
		OpenFGA: &config.OpenFGAConfig{Address: fgaAddr, Timeout: 10 * time.Second},
	}
	if err := cmdauthz.WriteAuthorizationModel(ctx, storeID, cfg, suite.TestLogger); err != nil {
		t.Fatalf("failed to write authorization model: %v", err)
	}

	// Write group#member -> role#assignee -> generic-asset:doc-1 + tenant:t-a (no user->group tuple stored).
	tuples := []client.ClientTupleKey{
		{
			User:     "group:g-eng#member",
			Relation: "assignee",
			Object:   "role:r-eng",
			Condition: &openfga.RelationshipCondition{
				Name:    "tenant_match",
				Context: &map[string]interface{}{"tenant": "Canonical"},
			},
		},
		{
			User:     "role:r-eng#assignee",
			Relation: "editor",
			Object:   "generic-asset:doc-1",
		},
		{
			User:     "role:r-tenant-a#assignee",
			Relation: "can_edit",
			Object:   "tenant:t-a",
		},
		{
			User:     "group:g-tenant-a#member",
			Relation: "assignee",
			Object:   "role:r-tenant-a",
		},
	}
	if _, err := fgaClient.Write(ctx).Body(client.ClientWriteRequest{Writes: tuples}).Execute(); err != nil {
		t.Fatalf("failed to write tuples: %v", err)
	}

	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authzMocks.NewMockSecurityTokenServiceClient(ctrl)
	mockVerifier := authzMocks.NewMockoidcVerifier(ctrl)
	mockMapper := authzMocks.NewMockResourceMapperInterface(ctrl)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, req *stsv1.ExchangeRequest, _ ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
			return &stsv1.ExchangeResponse{AccessToken: "jwt-" + req.GetSessionCookie()}, nil
		}).
		Times(7)

	tokens := map[string]*oidc.IDToken{
		"jwt-ok":          newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical", "groups": []string{"g-other", "g-other", "g-eng"}})),
		"jwt-otheronly":   newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical", "groups": []string{"g-other"}})),
		"jwt-mismatch":    newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Ubuntu", "groups": []string{"g-eng"}})),
		"jwt-nogroups":    newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical"})),
		"jwt-emptygroups": newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical", "groups": []string{}})),
		"jwt-crosstenant": newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "t-b", "groups": []string{"g-tenant-a"}})),
		"jwt-badgroup":    newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical", "groups": []string{"g-eng#member"}})),
		"jwt-toomany":     newTestIDToken(t, mustMarshalJSON(t, map[string]any{"sub": "u-charlie", "tenant_id": "Canonical", "groups": makeManyGroups(101)})),
	}
	mockVerifier.EXPECT().
		Verify(gomock.Any(), gomock.Any()).
		DoAndReturn(func(_ context.Context, tok string) (*oidc.IDToken, error) {
			idTok, ok := tokens[tok]
			if !ok {
				return nil, fmt.Errorf("unexpected token %q", tok)
			}
			return idTok, nil
		}).
		Times(7)

	tenantCanonical := "Canonical"
	mockMapper.EXPECT().
		Map(gomock.Any(), "u-charlie", "GET", "/docs/1").
		DoAndReturn(func(_ context.Context, sub, _, _ string) ([]client.ClientBatchCheckItem, *rules.RuleWithTuples, error) {
			return []client.ClientBatchCheckItem{
				{User: "user:" + sub, Relation: "editor", Object: "generic-asset:doc-1", CorrelationId: "0"},
			}, &rules.RuleWithTuples{Id: "rule-docs", Tenant: &tenantCanonical}, nil
		}).
		Times(4)
	mockMapper.EXPECT().
		Map(gomock.Any(), "u-charlie", "GET", "/tenants/t-a").
		DoAndReturn(func(_ context.Context, sub, _, _ string) ([]client.ClientBatchCheckItem, *rules.RuleWithTuples, error) {
			return []client.ClientBatchCheckItem{
				{User: "user:" + sub, Relation: "can_edit", Object: "tenant:t-a", CorrelationId: "0"},
			}, &rules.RuleWithTuples{Id: "rule-tenant-a", Tenant: &tenantCanonical}, nil
		}).
		Times(1)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}
	grpcServer := grpc.NewServer()
	extSvc := authz.NewExternalAuthzService(
		mockVerifier, mockSTS, mockMapper, fgaClient, true, nil, suite.TestLogger, noop.NewTracerProvider().Tracer("test"),
	)
	extSvc.Register(grpcServer)
	go func() { _ = grpcServer.Serve(l) }()
	defer grpcServer.GracefulStop()

	conn, err := grpc.NewClient(l.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("failed to dial gRPC server: %v", err)
	}
	defer conn.Close()
	authClient := envoyAuth.NewAuthorizationClient(conn)

	cases := []struct {
		name     string
		path     string
		cookie   string
		wantCode codes.Code
		wantHTTP envoyType.StatusCode
	}{
		{name: "contextual group authorizes resource", path: "/docs/1", cookie: "ok", wantCode: codes.OK},
		{name: "non-granting group denies ungranted user", path: "/docs/1", cookie: "otheronly", wantCode: codes.PermissionDenied, wantHTTP: envoyType.StatusCode_Forbidden},
		{name: "omitted groups denies ungranted user", path: "/docs/1", cookie: "nogroups", wantCode: codes.PermissionDenied, wantHTTP: envoyType.StatusCode_Forbidden},
		{name: "empty groups denies ungranted user", path: "/docs/1", cookie: "emptygroups", wantCode: codes.PermissionDenied, wantHTTP: envoyType.StatusCode_Forbidden},
		{name: "tenant B token carrying tenant A group is allowed on tenant A resource; isolation relies on hook-service#458", path: "/tenants/t-a", cookie: "crosstenant", wantCode: codes.OK},
		{name: "malformed group denied fail-closed", path: "/docs/1", cookie: "badgroup", wantCode: codes.PermissionDenied, wantHTTP: envoyType.StatusCode_Forbidden},
		{name: "more than 100 unique groups denied fail-closed", path: "/docs/1", cookie: "toomany", wantCode: codes.PermissionDenied, wantHTTP: envoyType.StatusCode_Forbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := authClient.Check(ctx, &envoyAuth.CheckRequest{
				Attributes: &envoyAuth.AttributeContext{
					Request: &envoyAuth.AttributeContext_Request{
						Http: &envoyAuth.AttributeContext_HttpRequest{
							Method:  "GET",
							Path:    tc.path,
							Headers: map[string]string{"cookie": "session_id=" + tc.cookie},
						},
					},
				},
			})
			if err != nil {
				t.Fatalf("Check RPC failed: %v", err)
			}
			if resp.GetStatus().GetCode() != int32(tc.wantCode) {
				t.Fatalf("status code = %d, want %d", resp.GetStatus().GetCode(), tc.wantCode)
			}
			if tc.wantCode == codes.OK {
				if resp.GetOkResponse() == nil {
					t.Fatal("expected OkResponse")
				}
			} else if resp.GetDeniedResponse().GetStatus().GetCode() != tc.wantHTTP {
				t.Errorf("denied HTTP status = %v, want %v", resp.GetDeniedResponse().GetStatus().GetCode(), tc.wantHTTP)
			}
		})
	}
}

func mustMarshalJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal failed: %v", err)
	}
	return b
}

func makeManyGroups(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("g-%03d", i)
	}
	return out
}
