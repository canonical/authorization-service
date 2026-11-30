// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/health"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/version"
	"github.com/canonical/authorization-service/server/grpc"
)

// kafkaStatsPollInterval is how often kafka-go's per-connection reader stats
// (offset, lag, queue length, deltas) are sampled and exported.
const kafkaStatsPollInterval = 15 * time.Second

var listenCmd = &cobra.Command{
	Use:   "listen",
	Short: "Start the permission-update listener",
	Long: `Start the permission-update listener in platform (Kafka), standalone (gRPC),
or hybrid (Kafka + gRPC) mode to validate and durably persist permission-update
envelopes into the PostgreSQL work table for downstream tuple application.
Configuration is loaded from environment variables.`,
	RunE: runListen,
}

func runListen(cmd *cobra.Command, _ []string) error {
	ctx := commandContext(cmd)

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentServer,
		config.ComponentPostgres,
		config.ComponentLogging,
		config.ComponentTelemetry,
		config.ComponentMetrics,
		config.ComponentListener,
	)
	if err != nil {
		return err
	}

	mode := cfg.Listener.GetMode()
	runKafka := mode == config.ListenModePlatform || mode == config.ListenModeHybrid
	runGRPC := mode == config.ListenModeStandalone || mode == config.ListenModeHybrid

	logger := cfg.Logging.SetupLogger(cfg.Telemetry.ServiceName, version.Version)
	logger.InfoContext(ctx, "Starting permission-update listener", "version", version.Version, "mode", mode)

	// Automatically ensure topics exist before starting Kafka listener unless --no-topics is set.
	if runKafka && !noTopics {
		if err := ensureTopics(ctx, cfg, logger); err != nil {
			return fmt.Errorf("ensuring topics failed: %w", err)
		}
	}

	cleanups := &cleanupStack{}
	defer func() {
		_ = cleanups.runWithin(cfg.Server.GracefulShutdownTimeout)
	}()

	tracer, tracerShutdown, err := cfg.Telemetry.SetupTelemetry(ctx, logger)
	if err != nil {
		return fmt.Errorf("telemetry setup failed: %w", err)
	}
	cleanups.push("telemetry", tracerShutdown)

	integrations, err := config.InitializeIntegrations(ctx, cfg, logger, tracer)
	if err != nil {
		return fmt.Errorf("integration initialization failed: %w", err)
	}
	cleanups.push("integrations", func(cleanupCtx context.Context) error {
		return integrations.CleanupIntegrations(cleanupCtx, logger)
	})

	if err := integrations.InitServiceRegistry(cfg); err != nil {
		return fmt.Errorf("service registry initialization failed: %w", err)
	}

	if runKafka {
		if err := integrations.InitKafkaConsumer(ctx, cfg, logger); err != nil {
			return fmt.Errorf("kafka consumer initialization failed: %w", err)
		}
	}

	reg := metrics.NewRegistry()

	workRepo := repository.NewPostgresPermissionWorkRepository(integrations.Postgres, metrics.NewRepositoryRecorder(reg))
	ingestor := listen.NewIngestionService(
		integrations.ServiceRegistry,
		listen.NewDecoder(),
		listen.NewValidator(),
		workRepo,
		metrics.NewIngestRecorder(reg),
		logger,
	)

	healthServer := health.NewServer(cfg.Server.GetHTTPAddress())
	components := []component{
		httpServerComponent("health", healthServer, logger),
	}

	if runKafka {
		listener := listen.NewListener(
			integrations.KafkaConsumer,
			ingestor,
			logger,
		)
		statsRecorder := metrics.NewKafkaStatsRecorder(reg)
		components = append(components,
			component{name: "listener", run: listener.Run},
			component{
				name: "kafka_stats",
				run: func(runCtx context.Context) error {
					return metrics.PollKafkaStats(runCtx, integrations.KafkaConsumer, statsRecorder, kafkaStatsPollInterval)
				},
			},
		)
	}

	if runGRPC {
		verifierCtx, stopVerifier := context.WithCancel(ctx)
		cleanups.push("oidc_verifier", func(context.Context) error {
			stopVerifier()
			return nil
		})
		verifier := config.NewOIDCVerifier(verifierCtx, integrations.JWKSetURL())
		grpcIngestServer := listen.NewGRPCIngestionServer(verifier, ingestor, logger)
		grpcServer, err := grpc.NewServer(
			cfg.Server,
			logger,
			reg,
			grpc.WithPermissionIngestionService(grpcIngestServer),
		)
		if err != nil {
			return fmt.Errorf("gRPC server creation failed: %w", err)
		}
		components = append(components, grpcServerComponent("grpc", grpcServer))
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

	logger.InfoContext(ctx, "Listener stopped")
	return nil
}

var noTopics bool

func init() {
	listenCmd.Flags().BoolVar(&noTopics, "no-topics", false, "Disable automatic topic creation before listening")
	listenCmd.Flags().String("mode", config.ListenModePlatform, "Listener operating mode (platform, standalone, hybrid)")
}
