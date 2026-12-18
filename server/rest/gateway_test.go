// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rest

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/testutil"
)

type stubServerConfig struct {
	addr string
}

func (s stubServerConfig) GetHTTPAddress() string {
	return s.addr
}

type fakeManagementServer struct {
	messagesv1.UnimplementedRebacManagementServiceServer
	metadata         chan metadata.MD
	listCalls        int
	gotRoleSlugs     []string
	gotRoleGroupsReq *messagesv1.ListRoleGroupsRequest
}

func (f *fakeManagementServer) ListRoleGroups(_ context.Context, req *messagesv1.ListRoleGroupsRequest) (*messagesv1.ListRoleGroupsResponse, error) {
	f.gotRoleGroupsReq = req
	return &messagesv1.ListRoleGroupsResponse{
		GroupIds: []string{"11111111-1111-4111-8111-111111111111"},
	}, nil
}

func (f *fakeManagementServer) ListRoleTypes(_ context.Context, _ *messagesv1.ListRoleTypesRequest) (*messagesv1.ListRoleTypesResponse, error) {
	f.listCalls++
	return &messagesv1.ListRoleTypesResponse{
		RoleTypes: []*messagesv1.RoleType{{Slug: "admin", IsBuiltin: true}},
	}, nil
}

func (f *fakeManagementServer) GetRoleType(_ context.Context, req *messagesv1.GetRoleTypeRequest) (*messagesv1.GetRoleTypeResponse, error) {
	f.gotRoleSlugs = append(f.gotRoleSlugs, req.GetSlug())
	return &messagesv1.GetRoleTypeResponse{
		RoleType: &messagesv1.RoleType{Slug: req.GetSlug()},
	}, nil
}

func (f *fakeManagementServer) DeleteRole(ctx context.Context, _ *messagesv1.DeleteRoleRequest) (*messagesv1.MutationAccepted, error) {
	md, _ := metadata.FromIncomingContext(ctx)
	f.metadata <- md.Copy()
	_ = grpc.SetHeader(ctx, metadata.Pairs(
		"location", "/api/v1/operations/op-1",
		"x-http-status", "202",
	))
	return &messagesv1.MutationAccepted{OperationId: "op-1", Status: "pending"}, nil
}

func TestNewGateway_HealthzEndpoint(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()

	gw.server.Handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	assert.Equal(t, `{"status":"SERVING"}`, rec.Body.String())
}

func TestGateway_RuleIngestionNotExposed(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	// NewGateway registers only /healthz; service handlers are added in Start().
	// Verify /healthz is reachable as a control.
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRec := httptest.NewRecorder()
	gw.server.Handler.ServeHTTP(healthRec, healthReq)
	assert.Equal(t, http.StatusOK, healthRec.Code, "/healthz")

	paths := []string{
		"/authorization.service.api.v1.RuleIngestionService/IngestServiceRules",
		"/authorization.service.api.v1.RuleIngestionService/GetServiceRules",
		"/v1/rules:ingest",
	}
	for _, path := range paths {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		rec := httptest.NewRecorder()
		gw.server.Handler.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusNotFound, rec.Code, path)
	}
}

func decodeLogLine(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var entry map[string]any
	require.NoError(t, json.Unmarshal(raw, &entry))
	return entry
}

func TestRequestIDMiddleware_GeneratesIDWhenAbsent(t *testing.T) {
	var seenRequestID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRequestID = logging.RequestIDFromContext(r.Context())
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	requestIDMiddleware(next).ServeHTTP(rec, req)

	require.NotEmpty(t, seenRequestID)
	assert.Equal(t, seenRequestID, rec.Header().Get(requestIDHeader))
	assert.Equal(t, seenRequestID, req.Header.Get(requestIDHeader))
}

func TestRequestIDMiddleware_ReusesIncomingID(t *testing.T) {
	var seenRequestID string
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenRequestID = logging.RequestIDFromContext(r.Context())
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(requestIDHeader, "req-123")
	rec := httptest.NewRecorder()

	requestIDMiddleware(next).ServeHTTP(rec, req)

	assert.Equal(t, "req-123", seenRequestID)
	assert.Equal(t, "req-123", rec.Header().Get(requestIDHeader))
}

func TestRequestIDAnnotator_ForwardsIncomingHeader(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(requestIDHeader, "req-123")

	md := requestIDAnnotator(req.Context(), req)

	require.NotNil(t, md)
	assert.Equal(t, []string{"req-123"}, md.Get(requestIDMetadataKey))
}

func TestRequestIDAnnotator_NoHeaderReturnsNil(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	md := requestIDAnnotator(req.Context(), req)

	assert.Nil(t, md)
}

func TestLoggingMiddleware_LogsRequestFields(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	req := httptest.NewRequest(http.MethodGet, "/foo/bar", nil)
	req = req.WithContext(logging.ContextWithRequestID(req.Context(), "req-abc"))
	rec := httptest.NewRecorder()

	loggingMiddleware(next, logger).ServeHTTP(rec, req)

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, "HTTP request", entry["msg"])
	assert.Equal(t, http.MethodGet, entry["method"])
	assert.Equal(t, "/foo/bar", entry["path"])
	assert.Equal(t, float64(http.StatusNotFound), entry["status"])
	assert.Equal(t, "req-abc", entry["request_id"])
	assert.Contains(t, entry, "duration_ms")
}

func TestLoggingMiddleware_DefaultsStatusOKWhenNotWritten(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	loggingMiddleware(next, logger).ServeHTTP(rec, req)

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, float64(http.StatusOK), entry["status"])
}

func TestManagementHeaderMatcher(t *testing.T) {
	cases := []struct {
		header string
		key    string
		ok     bool
	}{
		{header: "Authorization", key: "", ok: false},
		{header: "Idempotency-Key", key: "idempotency-key", ok: true},
		{header: "Grpc-Metadata-Authorization", key: "", ok: false},
		{header: "Grpc-Metadata-Idempotency-Key", key: "", ok: false},
		{header: "X-Request-Id", key: "", ok: false},
		{header: "Accept", key: "grpcgateway-Accept", ok: true},
	}
	for _, tc := range cases {
		key, ok := managementHeaderMatcher(tc.header)
		assert.Equal(t, tc.ok, ok, tc.header)
		assert.Equal(t, tc.key, key, tc.header)
	}
}

func TestAcceptedStatusModifier_UsesServerMetadata(t *testing.T) {
	md := runtime.ServerMetadata{HeaderMD: metadata.Pairs(
		"location", "/api/v1/operations/op-1",
		"x-http-status", "202",
	)}
	ctx := runtime.NewServerMetadataContext(context.Background(), md)
	rec := httptest.NewRecorder()
	rec.Header().Set("Grpc-Metadata-Location", "leaked")
	rec.Header().Set("Grpc-Metadata-X-Http-Status", "leaked")

	require.NoError(t, acceptedStatusModifier(ctx, rec, nil))
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, "/api/v1/operations/op-1", rec.Header().Get("Location"))
	assert.Empty(t, rec.Header().Get("Grpc-Metadata-Location"))
	assert.Empty(t, rec.Header().Get("Grpc-Metadata-X-Http-Status"))
}

func TestAcceptedStatusModifier_NoServerMetadata(t *testing.T) {
	rec := httptest.NewRecorder()
	require.NoError(t, acceptedStatusModifier(context.Background(), rec, nil))
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Empty(t, rec.Header().Get("Location"))
}

func TestGateway_ManagementHeadersAndAcceptedResponse(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	fake := &fakeManagementServer{metadata: make(chan metadata.MD, 1)}
	require.NoError(t, messagesv1.RegisterRebacManagementServiceHandlerServer(context.Background(), gw.mux, fake))

	ts := httptest.NewServer(gw.server.Handler)
	defer ts.Close()

	req, err := http.NewRequest(http.MethodDelete, ts.URL+"/api/v1/roles/role-1", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Idempotency-Key", "idem-123")
	// A client-supplied Grpc-Metadata-* header must not smuggle a second
	// authorization value into the gRPC metadata.
	req.Header.Set("Grpc-Metadata-Authorization", "Bearer smuggled")

	resp, err := ts.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.Equal(t, http.StatusAccepted, resp.StatusCode)
	assert.Equal(t, "/api/v1/operations/op-1", resp.Header.Get("Location"))
	assert.Empty(t, resp.Header.Get("Grpc-Metadata-Location"))
	assert.Empty(t, resp.Header.Get("Grpc-Metadata-X-Http-Status"))

	select {
	case md := <-fake.metadata:
		assert.Equal(t, []string{"Bearer token"}, md.Get("authorization"))
		assert.Equal(t, []string{"idem-123"}, md.Get("idempotency-key"))
		assert.Empty(t, md.Get("grpcgateway-authorization"))
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for management metadata")
	}
}

func TestNewGateway_BatchCheckNotExposed(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPost, "/authorization.service.api.v1.AuthorizationCheckService/BatchCheck", nil)
	rec := httptest.NewRecorder()

	gw.server.Handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestGateway_RoleTypesRouting(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	fake := &fakeManagementServer{metadata: make(chan metadata.MD, 1)}
	require.NoError(t, messagesv1.RegisterRebacManagementServiceHandlerServer(context.Background(), gw.mux, fake))

	ts := httptest.NewServer(gw.server.Handler)
	defer ts.Close()

	// List endpoint must hit ListRoleTypes, not GetRoleType(slug="").
	listResp, err := ts.Client().Get(ts.URL + "/api/v1/role-types")
	require.NoError(t, err)
	defer func() { _ = listResp.Body.Close() }()
	assert.Equal(t, http.StatusOK, listResp.StatusCode)
	assert.Equal(t, 1, fake.listCalls)
	assert.Empty(t, fake.gotRoleSlugs)

	// Built-in slug and GCP-style service-scoped slug both hit GetRoleType.
	for _, slug := range []string{"admin", "support.approver"} {
		resp, err := ts.Client().Get(ts.URL + "/api/v1/role-types/" + slug)
		require.NoError(t, err)
		_ = resp.Body.Close()
		assert.Equal(t, http.StatusOK, resp.StatusCode)
	}
	assert.Equal(t, 1, fake.listCalls)
	assert.Equal(t, []string{"admin", "support.approver"}, fake.gotRoleSlugs)
}

func TestGateway_RoleGroupsRouting(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	fake := &fakeManagementServer{metadata: make(chan metadata.MD, 1)}
	require.NoError(t, messagesv1.RegisterRebacManagementServiceHandlerServer(context.Background(), gw.mux, fake))

	ts := httptest.NewServer(gw.server.Handler)
	defer ts.Close()

	const roleID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	resp, err := ts.Client().Get(ts.URL + "/api/v1/roles/" + roleID + "/groups?after=5&page_size=10")
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	require.NotNil(t, fake.gotRoleGroupsReq)
	assert.Equal(t, roleID, fake.gotRoleGroupsReq.GetRoleId())
	assert.Equal(t, "5", fake.gotRoleGroupsReq.GetAfter())
	assert.Equal(t, int32(10), fake.gotRoleGroupsReq.GetPageSize())
}

func TestGateway_Shutdown_UsesContextLogging(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	ctx := logging.ContextWithRequestID(httptest.NewRequest(http.MethodGet, "/", nil).Context(), "req-shutdown-ctx-1")
	require.NoError(t, gw.Shutdown(ctx))

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, "Shutting down REST gateway", entry["msg"])
	assert.Equal(t, "req-shutdown-ctx-1", entry["request_id"])
}

func TestGateway_TraceAndRequestCorrelation_NoDuplicateRequestID(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set(requestIDHeader, "req-gateway-corr-1")
	rec := httptest.NewRecorder()

	gw.server.Handler.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "req-gateway-corr-1", rec.Header().Get(requestIDHeader))

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, "HTTP request", entry["msg"])
	assert.Equal(t, "req-gateway-corr-1", entry["request_id"])
}

func TestGateway_Shutdown_ForcesCloseOnExpiredContext(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	gw, err := NewGateway(stubServerConfig{addr: "127.0.0.1:0"}, metrics.NewRegistry(), logger)
	require.NoError(t, err)

	reqStarted := make(chan struct{})
	releaseReq := make(chan struct{})
	t.Cleanup(func() { close(releaseReq) })

	gw.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(reqStarted)
		<-releaseReq
		w.WriteHeader(http.StatusOK)
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- gw.server.Serve(ln)
	}()

	clientErrCh := make(chan error, 1)
	go func() {
		resp, reqErr := http.Get("http://" + ln.Addr().String() + "/slow")
		if resp != nil {
			_ = resp.Body.Close()
		}
		clientErrCh <- reqErr
	}()

	<-reqStarted

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	err = gw.Shutdown(shutdownCtx)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, <-serveErrCh, http.ErrServerClosed)

	clientErr := <-clientErrCh
	require.Error(t, clientErr)
	assert.False(t, errors.Is(clientErr, context.DeadlineExceeded))
}
