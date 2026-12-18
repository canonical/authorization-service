// Copyright 2025 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"cmp"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/migrations"
)

// migrateCmd performs DB migrations
var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Run database migrations",
	Long:  `Run database migrations`,
	Args:  customValidArgs(),
	RunE:  runMigrate(),
}

func customValidArgs() func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) == 0 {
			return nil
		}

		if err := cobra.RangeArgs(0, 2)(cmd, args); err != nil {
			return err
		}

		first := args[0]
		switch first {
		case "up", "down", "status":
			// valid first argument
		default:
			return fmt.Errorf("invalid first argument: %v", first)
		}

		// If two arguments are provided, the first must be "down" and second a non-negative int
		if len(args) == 2 {
			if first != "down" {
				return fmt.Errorf("invalid argument combination: %v", args)
			}

			if version, err := strconv.Atoi(args[1]); err != nil || version < 0 {
				return fmt.Errorf("invalid version number: %v", args[1])
			}
		}

		return nil
	}
}

func resolveMigrateDSN(cmd *cobra.Command) (string, time.Duration, error) {
	if cmd.Flags().Changed("dsn") {
		dsn, _ := cmd.Flags().GetString("dsn")
		if strings.TrimSpace(dsn) == "" {
			return "", 0, fmt.Errorf("explicit --dsn cannot be empty")
		}
		return dsn, 0, nil
	}

	cfg, err := config.LoadConfigFor(cmd, config.ComponentPostgres)
	if err != nil {
		return "", 0, err
	}
	pgCfg := cfg.Postgres.ToClientConfig()
	return pgCfg.DSN(), pgCfg.ConnectTimeout, nil
}

func runMigrate() func(cmd *cobra.Command, args []string) error {
	return func(cmd *cobra.Command, args []string) error {
		command := "up"
		if len(args) > 0 {
			command = args[0]
		}

		version := -1
		if len(args) > 1 {
			version, _ = strconv.Atoi(args[1])
		}

		dsn, connectTimeout, err := resolveMigrateDSN(cmd)
		if err != nil {
			return err
		}

		ctx := cmd.Context()
		if ctx == nil {
			ctx = context.Background()
		}
		return migrate(ctx, dsn, connectTimeout, command, version)
	}
}

func init() {
	migrateCmd.Flags().String("dsn", "", "PostgreSQL DSN connection string (defaults to configured PostgreSQL settings when omitted)")
}

func migrate(ctx context.Context, dsn string, connectTimeout time.Duration, command string, version int) error {
	poolCfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return fmt.Errorf("failed to parse postgres config: %w", postgres.SanitizeError(err, ""))
	}

	effectiveTimeout := postgres.EffectiveConnectTimeout(cmp.Or(connectTimeout, poolCfg.ConnConfig.ConnectTimeout))
	poolCfg.ConnConfig.ConnectTimeout = effectiveTimeout

	startupCtx, cancelStartup := context.WithTimeout(ctx, effectiveTimeout)
	defer cancelStartup()

	pool, err := pgxpool.NewWithConfig(startupCtx, poolCfg)
	if err != nil {
		return fmt.Errorf("failed to create pgx pool: %w", err)
	}
	defer pool.Close()

	db := stdlib.OpenDBFromPool(pool)
	defer func() {
		_ = db.Close()
	}()

	if err := db.PingContext(startupCtx); err != nil {
		return fmt.Errorf("DB connection failed, shutting down, err: %w", err)
	}

	goose.SetBaseFS(migrations.EmbedMigrations)

	if err := goose.SetDialect("postgres"); err != nil {
		return err
	}

	switch command {
	case "up":
		// up to most recent migration
		err = goose.UpContext(ctx, db, ".", goose.WithNoColor(true))
	case "down":
		if version == -1 {
			// no version arg was passed, downgrade to previous version
			return goose.DownContext(ctx, db, ".", goose.WithNoColor(true))
		}

		err = goose.DownToContext(ctx, db, ".", int64(version), goose.WithNoColor(true))
	case "status":
		err = goose.StatusContext(ctx, db, ".", goose.WithNoColor(true))
	}

	return err
}
