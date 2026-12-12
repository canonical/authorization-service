// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package grpc

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/management"
	"github.com/canonical/authorization-service/internal/service/rules"
)

// Server represents the gRPC server
type Server struct {
	grpcServer          *grpc.Server
	listener            net.Listener
	externalAuthz       *authz.ExternalAuthzService
	batchCheck          *authz.BatchCheckService
	permissionIngestion *listen.GRPCIngestionServer
	rebacManagement     *management.GRPCServer
	ruleIngestion       *rules.RuleIngestionServer

	logger *slog.Logger
}

// ServerOption is a functional option for configuring the Server
type ServerOption func(*Server)

// WithExternalAuthz sets the external authorization service
func WithExternalAuthz(svc *authz.ExternalAuthzService) ServerOption {
	return func(s *Server) {
		s.externalAuthz = svc
	}
}

// WithBatchCheckService sets the raw BatchCheck service
func WithBatchCheckService(svc *authz.BatchCheckService) ServerOption {
	return func(s *Server) {
		s.batchCheck = svc
	}
}

// WithPermissionIngestionService sets the permission ingestion service
func WithPermissionIngestionService(svc *listen.GRPCIngestionServer) ServerOption {
	return func(s *Server) {
		s.permissionIngestion = svc
	}
}

// WithRebacManagementService sets the ReBAC management service
func WithRebacManagementService(svc *management.GRPCServer) ServerOption {
	return func(s *Server) {
		s.rebacManagement = svc
	}
}

// WithRuleIngestionService sets the rule ingestion service
func WithRuleIngestionService(svc *rules.RuleIngestionServer) ServerOption {
	return func(s *Server) {
		s.ruleIngestion = svc
	}
}

// rebacManagementMethodPrefix is the fully-qualified method prefix for the
// RebacManagementService.
const rebacManagementMethodPrefix = "/authorization.service.api.v1.RebacManagementService/"

// managementMetricsInterceptor restricts next to RebacManagementService RPCs
// so other services do not record management operation metrics.
func managementMetricsInterceptor(next grpc.UnaryServerInterceptor) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if !strings.HasPrefix(info.FullMethod, rebacManagementMethodPrefix) {
			return handler(ctx, req)
		}
		return next(ctx, req, info, handler)
	}
}

// NewServer creates a new gRPC server. reg registers the request-count and
// latency collectors; pass a fresh internal/metrics.NewRegistry() per process.
func NewServer(cfg *config.ServerConfig, logger *slog.Logger, reg *prometheus.Registry, opts ...ServerOption) (*Server, error) {
	listener, err := net.Listen("tcp", cfg.GetGRPCAddress())
	if err != nil {
		return nil, fmt.Errorf("failed to create listener: %w", err)
	}

	grpcMetrics := metrics.NewGRPCMetrics(reg)
	server := &Server{
		listener: listener,
		logger:   logger,
	}

	for _, opt := range opts {
		opt(server)
	}

	interceptors := []grpc.UnaryServerInterceptor{
		requestIDInterceptor(),
		loggingInterceptor(logger),
		recoveryInterceptor(logger),
		grpcMetrics.UnaryServerInterceptor(),
	}
	if server.rebacManagement != nil {
		interceptors = append(interceptors, managementMetricsInterceptor(server.rebacManagement.UnaryInterceptor()))
	}
	server.grpcServer = grpc.NewServer(grpc.ChainUnaryInterceptor(interceptors...))
	grpcServer := server.grpcServer

	// Health check service
	healthServer := health.NewServer()
	grpc_health_v1.RegisterHealthServer(grpcServer, healthServer)
	healthServer.SetServingStatus("", grpc_health_v1.HealthCheckResponse_SERVING)

	reflection.Register(grpcServer)

	if server.externalAuthz != nil {
		server.externalAuthz.Register(grpcServer)
		logger.Info("Registered Envoy External Authorization service")
	}

	if server.batchCheck != nil {
		server.batchCheck.Register(grpcServer)
		logger.Info("Registered Authorization Check service")
	}

	if server.permissionIngestion != nil {
		server.permissionIngestion.Register(grpcServer)
		logger.Info("Registered Permission Ingestion service")
	}

	if server.rebacManagement != nil {
		server.rebacManagement.Register(grpcServer)
		logger.Info("Registered ReBAC Management service")
	}

	if server.ruleIngestion != nil {
		server.ruleIngestion.Register(grpcServer)
		logger.Info("Registered Rule Ingestion service")
	}

	return server, nil
}

// Addr returns the network address the gRPC server is listening on.
func (s *Server) Addr() string {
	if s == nil || s.listener == nil {
		return ""
	}
	return s.listener.Addr().String()
}

// Start starts the gRPC server
func (s *Server) Start() error {
	s.logger.Info("gRPC server listening", "address", s.listener.Addr().String())
	return s.grpcServer.Serve(s.listener)
}

// GracefulStop gracefully stops the server
func (s *Server) GracefulStop() {
	s.logger.Info("Gracefully stopping gRPC server")
	s.grpcServer.GracefulStop()
}

// Stop immediately stops the server
func (s *Server) Stop() {
	s.logger.Info("Stopping gRPC server")
	s.grpcServer.Stop()
}
