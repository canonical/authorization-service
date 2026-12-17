// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package grpc

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/rules"
	"github.com/canonical/authorization-service/internal/testutil"
)

func TestNewServer_UnconditionalReflection(t *testing.T) {
	logger, _ := testutil.CapturingLogger(t)
	cfg := &config.ServerConfig{
		Host:        "127.0.0.1",
		GRPCPort:    0,
		Development: false,
	}

	extAuthz := authz.NewExternalAuthzService(nil, nil, nil, nil, nil, logger, noop.NewTracerProvider().Tracer("test"))
	ingestionSvc := listen.NewGRPCIngestionServer(nil, nil, logger)

	srv, err := NewServer(
		cfg,
		logger,
		metrics.NewRegistry(),
		WithExternalAuthz(extAuthz),
		WithPermissionIngestionService(ingestionSvc),
	)
	require.NoError(t, err)

	go func() {
		_ = srv.Start()
	}()
	t.Cleanup(func() {
		srv.Stop()
	})

	conn, err := grpc.NewClient(srv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client := reflectionpb.NewServerReflectionClient(conn)
	stream, err := client.ServerReflectionInfo(ctx)
	require.NoError(t, err)

	require.NoError(t, stream.Send(&reflectionpb.ServerReflectionRequest{
		MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{
			ListServices: "",
		},
	}))

	resp, err := stream.Recv()
	require.NoError(t, err)

	listResp := resp.GetListServicesResponse()
	require.NotNil(t, listResp)

	names := make([]string, 0, len(listResp.GetService()))
	for _, s := range listResp.GetService() {
		names = append(names, s.GetName())
	}

	assert.Contains(t, names, "envoy.service.auth.v3.Authorization")
	assert.Contains(t, names, "authorization.service.api.v1.PermissionIngestionService")
	assert.Contains(t, names, "grpc.health.v1.Health")
}

func TestNewServer_RegistersRuleIngestion(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0}
	ingestion := rules.NewRuleIngestionServer(nil, "", nil, nil, nil, logger)

	server, err := NewServer(cfg, logger, metrics.NewRegistry(), WithRuleIngestionService(ingestion))
	require.NoError(t, err)
	require.NotNil(t, server)
	info := server.grpcServer.GetServiceInfo()
	require.Contains(t, info, "authorization.service.api.v1.RuleIngestionService")
	server.GracefulStop()
}
