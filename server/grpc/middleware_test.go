// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	promtestutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/management"
	"github.com/canonical/authorization-service/internal/testutil"
)

// fakeServerTransportStream is a minimal grpc.ServerTransportStream fake so
// grpc.SetHeader has somewhere to record headers in tests.
type fakeServerTransportStream struct {
	header metadata.MD
}

func (f *fakeServerTransportStream) Method() string { return "/svc.Method/Call" }

func (f *fakeServerTransportStream) SetHeader(md metadata.MD) error {
	f.header = metadata.Join(f.header, md)
	return nil
}

func (f *fakeServerTransportStream) SendHeader(md metadata.MD) error { return f.SetHeader(md) }

func (f *fakeServerTransportStream) SetTrailer(metadata.MD) error { return nil }

func contextWithFakeStream(ctx context.Context) (context.Context, *fakeServerTransportStream) {
	stream := &fakeServerTransportStream{}
	return grpc.NewContextWithServerTransportStream(ctx, stream), stream
}

func decodeLogLine(t *testing.T, raw []byte) map[string]any {
	t.Helper()
	var entry map[string]any
	require.NoError(t, json.Unmarshal(raw, &entry))
	return entry
}

func TestRequestIDInterceptor_GeneratesIDWhenAbsent(t *testing.T) {
	ctx, stream := contextWithFakeStream(context.Background())
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.Method/Call"}

	var seenRequestID string
	handler := func(ctx context.Context, _ interface{}) (interface{}, error) {
		seenRequestID = logging.RequestIDFromContext(ctx)
		return nil, nil
	}

	_, err := requestIDInterceptor()(ctx, nil, info, handler)
	require.NoError(t, err)

	require.NotEmpty(t, seenRequestID)
	assert.Equal(t, seenRequestID, stream.header.Get(requestIDMetadataKey)[0])
}

func TestRequestIDInterceptor_ReusesIncomingID(t *testing.T) {
	ctx, stream := contextWithFakeStream(context.Background())
	ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(requestIDMetadataKey, "req-123"))
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.Method/Call"}

	var seenRequestID string
	handler := func(ctx context.Context, _ interface{}) (interface{}, error) {
		seenRequestID = logging.RequestIDFromContext(ctx)
		return nil, nil
	}

	_, err := requestIDInterceptor()(ctx, nil, info, handler)
	require.NoError(t, err)

	assert.Equal(t, "req-123", seenRequestID)
	assert.Equal(t, "req-123", stream.header.Get(requestIDMetadataKey)[0])
}

func TestLoggingInterceptor_LogsRequestFields(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	ctx := logging.ContextWithRequestID(context.Background(), "req-abc")
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.Method/Call"}
	handler := func(ctx context.Context, _ interface{}) (interface{}, error) {
		return nil, status.Error(codes.NotFound, "nope")
	}

	_, err := loggingInterceptor(logger)(ctx, nil, info, handler)
	require.Error(t, err)

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, "gRPC request", entry["msg"])
	assert.Equal(t, info.FullMethod, entry["method"])
	assert.Equal(t, "req-abc", entry["request_id"])
	assert.Equal(t, float64(codes.NotFound), entry["code"])
	assert.Contains(t, entry, "duration_ms")
}

func TestRecoveryInterceptor_RecoversPanicAndLogs(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	ctx := logging.ContextWithRequestID(context.Background(), "req-abc")
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.Method/Call"}
	handler := func(context.Context, interface{}) (interface{}, error) {
		panic("boom")
	}

	_, err := recoveryInterceptor(logger)(ctx, nil, info, handler)
	require.Error(t, err)
	st, ok := status.FromError(err)
	require.True(t, ok)
	assert.Equal(t, codes.Internal, st.Code())

	entry := decodeLogLine(t, buf.Bytes())
	assert.Equal(t, "Panic recovered", entry["msg"])
	assert.Equal(t, "req-abc", entry["request_id"])
	assert.Equal(t, "boom", entry["panic"])
}

func TestRecoveryInterceptor_NoPanicPassesThrough(t *testing.T) {
	logger, buf := testutil.CapturingLogger(t)
	info := &grpc.UnaryServerInfo{FullMethod: "/svc.Method/Call"}
	wantErr := errors.New("boom")
	handler := func(context.Context, interface{}) (interface{}, error) {
		return "resp", wantErr
	}

	resp, err := recoveryInterceptor(logger)(context.Background(), nil, info, handler)
	assert.Equal(t, "resp", resp)
	assert.Equal(t, wantErr, err)
	assert.Empty(t, buf.Bytes())
}

func TestNewServer_WithPermissionIngestionService(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	reg := metrics.NewRegistry()
	ingestSrv := listen.NewGRPCIngestionServer(nil, nil, logger)

	srv, err := NewServer(
		&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0},
		logger,
		reg,
		WithPermissionIngestionService(ingestSrv),
	)
	require.NoError(t, err)
	defer srv.Stop()

	info := srv.grpcServer.GetServiceInfo()
	assert.Contains(t, info, messagesv1.PermissionIngestionService_ServiceDesc.ServiceName)
	assert.NotEmpty(t, srv.Addr())
}

func TestNewServer_ManagementMetricsSkipNonManagementRPCs(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	reg := metrics.NewRegistry()
	recorder := metrics.NewManagementRecorder(reg)
	mgmtSrv := management.NewGRPCServer(
		management.NewService(nil, nil, nil, nil, nil, recorder, logger),
	)

	srv, err := NewServer(
		&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0},
		logger,
		reg,
		WithRebacManagementService(mgmtSrv),
	)
	require.NoError(t, err)
	defer srv.Stop()

	go func() { _ = srv.Start() }()

	conn, err := grpc.NewClient(
		srv.Addr(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err = grpc_health_v1.NewHealthClient(conn).Check(
		ctx,
		&grpc_health_v1.HealthCheckRequest{},
		grpc.WaitForReady(true),
	)
	require.NoError(t, err)

	count, err := promtestutil.GatherAndCount(reg,
		"authz_management_operations_total",
		"authz_management_operation_duration_seconds",
		"authz_management_payload_inspection_duration_seconds",
	)
	require.NoError(t, err)
	assert.Zero(t, count)
}
