// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/version"
)

var reaperCmd = &cobra.Command{
	Use:   "reaper",
	Short: "Run a one-off stale-row reclamation",
	Long: `Run a one-off scan of the permission_update_work table to reclaim rows
stuck in the 'processing' state for longer than the configured timeout (WORKER_STALE_TIMEOUT)
and return them to 'received'.
This command is suitable for manual execution or external scheduling (e.g. cron).`,
	RunE: runReaperCmd,
}

func runReaperCmd(cmd *cobra.Command, _ []string) error {
	ctx := commandContext(cmd)

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentPostgres,
		config.ComponentWorker,
		config.ComponentLogging,
		config.ComponentTelemetry,
		config.ComponentShutdown,
	)
	if err != nil {
		return err
	}

	logger := cfg.Logging.SetupLogger(cfg.Telemetry.ServiceName, version.Version)
	logger.InfoContext(ctx, "Starting one-off stale-row reaper run")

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

	// This is a one-off batch job, not continuously scraped, so no metrics recorder is wired.
	workRepo := repository.NewPostgresPermissionWorkRepository(integrations.Postgres, nil)

	return lifecycle{
		logger:          logger,
		shutdownTimeout: cfg.Server.GracefulShutdownTimeout,
		cleanups:        cleanups,
	}.run(ctx, component{
		name:    "reaper",
		oneShot: true,
		run: func(runCtx context.Context) error {
			logger.InfoContext(runCtx, "Reclaiming stale rows...", "stale_timeout", cfg.Worker.StaleTimeout.String())
			count, err := workRepo.ReclaimStale(runCtx, cfg.Worker.StaleTimeout)
			if err != nil {
				logger.ErrorContext(runCtx, "Failed to reclaim stale rows", "error", err)
				return err
			}

			logger.InfoContext(runCtx, "One-off stale-row reaper completed successfully", "reclaimed_count", count)
			return nil
		},
	})
}
