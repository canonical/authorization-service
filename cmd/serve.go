// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/version"
	"github.com/canonical/authorization-service/server/grpc"
	"github.com/canonical/authorization-service/server/rest"
)

// serveCmd represents the serve command
var serveCmd = &cobra.Command{
	Use:   "serve",
	Short: "Start the Authorization Service",
	Long: `Start the Authorization Service server.
The server will start both gRPC and REST API endpoints.
Configuration is loaded from environment variables.`,
	RunE: serve,
}

// serve is the main serve command handler
func serve(cmd *cobra.Command, _ []string) error {
	ctx := commandContext(cmd)

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentServer,
		config.ComponentExtAuthz,
		config.ComponentOpenFGA,
		config.ComponentValkey,
		config.ComponentSTS,
		config.ComponentPostgres,
		config.ComponentLogging,
		config.ComponentTelemetry,
		config.ComponentMetrics,
	)
	if err != nil {
		return err
	}

	logger := cfg.Logging.SetupLogger(cfg.Telemetry.ServiceName, version.Version)
	logger.InfoContext(ctx, "Starting Authorization Service", "version", version.Version)

	cleanups := &cleanupStack{}
	defer func() {
		_ = cleanups.runWithin(cfg.Server.GracefulShutdownTimeout)
	}()

	tracer, tracerShutdown, err := cfg.Telemetry.SetupTelemetry(ctx, logger)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to setup telemetry", "error", err)
		return fmt.Errorf("telemetry setup failed: %w", err)
	}
	cleanups.push("telemetry", tracerShutdown)

	integrations, err := config.InitializeIntegrations(ctx, cfg, logger, tracer)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to initialize integrations", "error", err)
		return fmt.Errorf("integration initialization failed: %w", err)
	}
	cleanups.push("integrations", func(cleanupCtx context.Context) error {
		return integrations.CleanupIntegrations(cleanupCtx, logger)
	})

	reg := metrics.NewRegistry()
	services := integrations.InitializeServices(tracer, logger, reg)

	grpcServer, err := grpc.NewServer(
		cfg.Server,
		logger,
		reg,
		grpc.WithPermissionsService(services.Permissions),
		grpc.WithExternalAuthz(services.ExternalAuthz),
	)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to create gRPC server", "error", err)
		return fmt.Errorf("gRPC server creation failed: %w", err)
	}

	restGateway, err := rest.NewGateway(cfg.Server, reg, logger)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to create REST gateway", "error", err)
		return fmt.Errorf("REST gateway creation failed: %w", err)
	}

	components := []component{
		grpcServerComponent("grpc", grpcServer),
		{
			name: "rest",
			run: func(runCtx context.Context) error {
				logger.InfoContext(runCtx, "Starting REST gateway", "address", cfg.Server.GetHTTPAddress())
				if err := restGateway.Start(cfg.Server.GetGRPCAddress()); err != nil && !errors.Is(err, http.ErrServerClosed) {
					return err
				}
				return nil
			},
			stop: restGateway.Shutdown,
		},
	}

	if cfg.Metrics.Enabled {
		metricsServer := metrics.NewServer(cfg.Metrics.GetAddress(cfg.Server.Host), cfg.Metrics.Path, reg)
		components = append(components, httpServerComponent("metrics", metricsServer, logger))
	}

	err = lifecycle{
		logger:          logger,
		shutdownTimeout: cfg.Server.GracefulShutdownTimeout,
		cleanups:        cleanups,
	}.run(ctx, components...)
	if err != nil {
		return err
	}

	logger.InfoContext(ctx, "Authorization Service stopped")
	return nil
}
