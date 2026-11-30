// Copyright 2025 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCustomValidArgs(t *testing.T) {
	tests := []struct {
		name      string
		args      []string
		wantError bool
	}{
		{
			name:      "Empty args",
			args:      []string{},
			wantError: false,
		},
		{
			name:      "Valid up",
			args:      []string{"up"},
			wantError: false,
		},
		{
			name:      "Valid down without version",
			args:      []string{"down"},
			wantError: false,
		},
		{
			name:      "Valid down with version 0",
			args:      []string{"down", "0"},
			wantError: false,
		},
		{
			name:      "Valid down with version 5",
			args:      []string{"down", "5"},
			wantError: false,
		},
		{
			name:      "Valid status",
			args:      []string{"status"},
			wantError: false,
		},
		{
			name:      "Invalid command",
			args:      []string{"invalid"},
			wantError: true,
		},
		{
			name:      "Invalid second arg with up",
			args:      []string{"up", "extra"},
			wantError: true,
		},
		{
			name:      "Invalid second arg with status",
			args:      []string{"status", "extra"},
			wantError: true,
		},
		{
			name:      "Invalid non-down command with 2 args",
			args:      []string{"up", "1"},
			wantError: true,
		},
		{
			name:      "Down with negative number",
			args:      []string{"down", "-1"},
			wantError: true,
		},
		{
			name:      "Down with non-numeric second arg",
			args:      []string{"down", "abc"},
			wantError: true,
		},
		{
			name:      "Too many args",
			args:      []string{"down", "1", "extra"},
			wantError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := &cobra.Command{}
			err := customValidArgs()(cmd, tt.args)
			if (err != nil) != tt.wantError {
				t.Errorf("ValidateCLIArgs() error = %v, wantError %v", err, tt.wantError)
			}
		})
	}
}

func newTestMigrateCmd() *cobra.Command {
	cmd := &cobra.Command{}
	cmd.Flags().String("config", "", "")
	cmd.Flags().String("db-host", "localhost", "")
	cmd.Flags().Int("db-port", 5432, "")
	cmd.Flags().String("db-name", "authorization-service", "")
	cmd.Flags().String("db-user", "authz", "")
	cmd.Flags().String("dsn", "", "")
	return cmd
}

func TestResolveMigrateDSN(t *testing.T) {
	t.Run("explicit dsn wins over invalid postgres config", func(t *testing.T) {
		t.Setenv("POSTGRES_HOST", "")
		t.Setenv("POSTGRES_CONNECT_TIMEOUT", "0s")
		cmd := newTestMigrateCmd()
		require.NoError(t, cmd.Flags().Set("dsn", "postgres://u:***@localhost:5432/db"))

		dsn, connectTimeout, err := resolveMigrateDSN(cmd)
		require.NoError(t, err)
		assert.Equal(t, "postgres://u:***@localhost:5432/db", dsn)
		assert.Zero(t, connectTimeout)
	})

	t.Run("explicit empty dsn fails without fallback", func(t *testing.T) {
		t.Setenv("POSTGRES_HOST", "localhost")
		cmd := newTestMigrateCmd()
		require.NoError(t, cmd.Flags().Set("dsn", "   "))

		_, _, err := resolveMigrateDSN(cmd)
		require.ErrorContains(t, err, "explicit --dsn cannot be empty")
	})

	t.Run("omitted dsn falls back to postgres config with escaping", func(t *testing.T) {
		t.Setenv("POSTGRES_HOST", "db.internal")
		t.Setenv("POSTGRES_PASSWORD", "p@ss '1' \\x")
		t.Setenv("POSTGRES_CONNECT_TIMEOUT", "3s")
		cmd := newTestMigrateCmd()

		dsn, connectTimeout, err := resolveMigrateDSN(cmd)
		require.NoError(t, err)
		assert.Equal(t, 3*time.Second, connectTimeout)

		parsed, err := pgxpool.ParseConfig(dsn)
		require.NoError(t, err)
		assert.Equal(t, "db.internal", parsed.ConnConfig.Host)
		assert.Equal(t, "p@ss '1' \\x", parsed.ConnConfig.Password)
		assert.Equal(t, 3*time.Second, parsed.ConnConfig.ConnectTimeout)
	})

	t.Run("omitted dsn preserves sub-second connect timeout", func(t *testing.T) {
		t.Setenv("POSTGRES_HOST", "db.internal")
		t.Setenv("POSTGRES_CONNECT_TIMEOUT", "250ms")
		cmd := newTestMigrateCmd()

		_, connectTimeout, err := resolveMigrateDSN(cmd)
		require.NoError(t, err)
		assert.Equal(t, 250*time.Millisecond, connectTimeout)
	})

	t.Run("omitted dsn with invalid postgres config fails", func(t *testing.T) {
		t.Setenv("POSTGRES_CONNECT_TIMEOUT", "0s")
		cmd := newTestMigrateCmd()

		_, _, err := resolveMigrateDSN(cmd)
		require.ErrorContains(t, err, "connect_timeout")
	})
}

func TestMigrate_InvalidDSNRedactsSecretsAndStalledServerHonorsTimeout(t *testing.T) {
	err := migrate(context.Background(), "not a valid dsn password=sentinel-secret", 0, "up", -1)
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "sentinel-secret")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()

	start := time.Now()
	err = migrate(context.Background(), "postgres://authz:***@"+ln.Addr().String()+"/db?sslmode=disable", 150*time.Millisecond, "up", -1)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}
