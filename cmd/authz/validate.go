// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"

	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/authz/model"
	"github.com/canonical/authorization-service/config"
	authzservice "github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/version"
)

var validateCmd = &cobra.Command{
	Use:   "validate",
	Short: "Validate the OpenFGA authorization model and route rules",
	Long: `Validate the modular OpenFGA authorization model (fga.mod and *.fga),
route rules (services/*/rules.yaml), and cross-check rules against the compiled
OpenFGA model without requiring OpenFGA, database, or environment configurations.`,
	Args: cobra.NoArgs,
	RunE: runAuthzValidate,
}

func init() {
	validateCmd.Flags().StringP("dir", "d", "", "Directory containing fga.mod and services/ to validate (if not specified, validates embedded model and rules)")
}

func runAuthzValidate(cmd *cobra.Command, _ []string) error {
	logger := getOfflineLogger(cmd)
	logger.Info("Starting authorization model and route rules validation")

	dir, _ := cmd.Flags().GetString("dir")
	dirSpecified := cmd.Flags().Changed("dir")

	var fsys fs.FS
	if (cmd.Name() == "validate" && dir != "") || (cmd.Name() != "validate" && dirSpecified && dir != "") {
		logger.Info("Validating authorization model and rules from physical directory", "directory", dir)
		fsys = os.DirFS(dir)
	} else {
		logger.Info("Validating embedded authorization model and rules")
		fsys = model.ModelFS
	}

	if err := authzservice.ValidateModelAndRulesFS(fsys, logger); err != nil {
		logger.Error("Validation failed", "error", err)
		return fmt.Errorf("authorization validation failed: %w", err)
	}

	logger.Info("Validation completed successfully")
	return nil
}

// getOfflineLogger builds a logger for offline validation commands from CLI flags alone,
// avoiding config.LoadConfigFor so validation works with zero environment configuration.
func getOfflineLogger(cmd *cobra.Command) *slog.Logger {
	logCfg := &config.LoggingConfig{
		Level:  "info",
		Format: "json",
	}
	if level, err := cmd.Flags().GetString("log-level"); err == nil && level != "" {
		logCfg.Level = level
	}
	if format, err := cmd.Flags().GetString("log-format"); err == nil && format != "" {
		logCfg.Format = format
	}
	return logCfg.SetupLogger("authorization-service", version.Version)
}
