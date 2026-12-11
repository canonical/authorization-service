// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package grpc

import (
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/service/rules"
)

func TestNewServer_RegistersRuleIngestion(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	cfg := &config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0}
	ingestion := rules.NewRuleIngestionServer(nil, "", nil, nil, nil, logger)

	server, err := NewServer(cfg, logger, metrics.NewRegistry(), WithRuleIngestionService(ingestion))
	require.NoError(t, err)
	require.NotNil(t, server)
	server.GracefulStop()
}
