// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package migrations_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/testutil"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestPostgresStartup_SpecialCharactersAndTimeout(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pgCtr, dsn, _, err := suite.StartPostgres(ctx)
	require.NoError(t, err, "failed to start Postgres container")
	defer testutil.StopContainer(ctx, pgCtr)

	parsedCfg, err := pgxpool.ParseConfig(dsn)
	require.NoError(t, err)

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	adminCfg := postgres.Config{
		Host:           parsedCfg.ConnConfig.Host,
		Port:           int(parsedCfg.ConnConfig.Port),
		User:           parsedCfg.ConnConfig.User,
		Password:       parsedCfg.ConnConfig.Password,
		DBName:         parsedCfg.ConnConfig.Database,
		SSLMode:        "disable",
		MaxOpenConns:   2,
		MaxIdleConns:   1,
		ConnectTimeout: 5 * time.Second,
	}
	adminClient, err := postgres.NewClient(ctx, adminCfg, logger, tracer)
	require.NoError(t, err)
	defer adminClient.Close()

	const specialPassword = `p@ss 'word' \1`
	_, err = adminClient.Exec(ctx, `CREATE USER special_user WITH PASSWORD 'p@ss ''word'' \1' SUPERUSER`)
	require.NoError(t, err)

	specialCfg := adminCfg
	specialCfg.User = "special_user"
	specialCfg.Password = specialPassword
	specialClient, err := postgres.NewClient(ctx, specialCfg, logger, tracer)
	require.NoError(t, err)
	defer specialClient.Close()

	var one int
	require.NoError(t, specialClient.QueryRow(ctx, "SELECT 1").Scan(&one))
	assert.Equal(t, 1, one)

	// Stalled connection must honor custom timeout.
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
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	stalledPort, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	stalledCfg := adminCfg
	stalledCfg.Host = host
	stalledCfg.Port = stalledPort
	stalledCfg.ConnectTimeout = 200 * time.Millisecond

	start := time.Now()
	stalledClient, err := postgres.NewClient(ctx, stalledCfg, logger, tracer)
	require.Error(t, err)
	assert.Nil(t, stalledClient)
	assert.Less(t, time.Since(start), 2*time.Second)
}
