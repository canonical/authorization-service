// Copyright 2025 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/openfga/go-sdk/client"
	"github.com/openfga/go-sdk/credentials"
	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/authz/model"
	"github.com/canonical/authorization-service/config"
	authzservice "github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/version"
)

// writeModelCmd represents the write-model command
var writeModelCmd = &cobra.Command{
	Use:   "write-model [store-id]",
	Short: "Write the OpenFGA authorization model to the OpenFGA instance",
	Long: `Write the OpenFGA authorization model to the OpenFGA instance.
This command compiles the modular authorization model from the embedded authz/model/ core manifest (fga.mod)
and uploads it to the specified OpenFGA store.

Use --dry-run to validate the OpenFGA model and route rules offline without requiring a store ID or OpenFGA configuration.`,
	Args: cobra.MaximumNArgs(1),
	RunE: writeModel,
}

func init() {
	writeModelCmd.Flags().Bool("dry-run", false, "Only validate the OpenFGA model and route rules without uploading to OpenFGA")
	writeModelCmd.Flags().StringP("dir", "d", "", "Directory containing fga.mod and services/ to validate (only valid with --dry-run)")
}

// writeModel is the handler for the write-model command
func writeModel(cmd *cobra.Command, args []string) error {
	dryRun, _ := cmd.Flags().GetBool("dry-run")
	if dryRun {
		return runAuthzValidate(cmd, args)
	}

	if cmd.Flags().Changed("dir") {
		return fmt.Errorf("the --dir / -d flag can only be used during dry-run validation")
	}

	if len(args) == 0 || args[0] == "" {
		return fmt.Errorf("store-id is required when not running with --dry-run")
	}
	storeID := args[0]

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentOpenFGAModelWriter,
		config.ComponentLogging,
		config.ComponentTelemetry,
	)
	if err != nil {
		return err
	}

	// Setup logger
	logger := cfg.Logging.SetupLogger(cfg.Telemetry.ServiceName, version.Version)

	if err := WriteAuthorizationModel(cmd.Context(), storeID, cfg, logger); err != nil {
		logger.Error("Failed to write authorization model", "error", err)
		return err
	}

	return nil
}

// WriteAuthorizationModel writes the authorization model to OpenFGA
func WriteAuthorizationModel(ctx context.Context, storeID string, cfg *config.Config, logger *slog.Logger) error {

	if storeID == "" {
		return fmt.Errorf("store-id is required")
	}

	logger.Info("Writing authorization model to OpenFGA",
		"store_id", storeID,
		"address", cfg.OpenFGA.Address,
	)

	// Compile the modular model from the embedded FS
	_, body, err := authzservice.CompileModularModelFromFS(model.ModelFS)
	if err != nil {
		return fmt.Errorf("failed to compile modular authorization model: %w", err)
	}

	var creds *credentials.Credentials
	if cfg.OpenFGA.ApiKey != "" {
		creds, err = credentials.NewCredentials(credentials.Credentials{
			Method: credentials.CredentialsMethodApiToken,
			Config: &credentials.Config{
				ApiToken: cfg.OpenFGA.ApiKey,
			},
		})
		if err != nil {
			return fmt.Errorf("failed to create OpenFGA credentials: %w", err)
		}
	}

	// Create OpenFGA SDK client
	clientConfig := &client.ClientConfiguration{
		ApiUrl:      cfg.OpenFGA.Address,
		StoreId:     storeID,
		Credentials: creds,
	}

	fgaClient, err := client.NewSdkClient(clientConfig)
	if err != nil {
		return fmt.Errorf("failed to create OpenFGA client: %w", err)
	}

	if cfg.OpenFGA.Timeout > 0 {
		sdkConfig := fgaClient.GetConfig()
		sdkConfig.HTTPClient = config.CloneHTTPClient(sdkConfig.HTTPClient, cfg.OpenFGA.Timeout)
	}

	// Write the authorization model via the SDK
	resp, err := fgaClient.WriteAuthorizationModel(ctx).Body(*body).Execute()
	if err != nil {
		return fmt.Errorf("failed to write authorization model: %w", err)
	}

	logger.Info("Authorization model written successfully",
		"store_id", storeID,
		"model_id", resp.GetAuthorizationModelId(),
	)

	return nil
}
