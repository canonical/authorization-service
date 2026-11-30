// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/config"
)

func TestServe_ScopedConfigIgnoresKafkaAndHonorsCancelledContext(t *testing.T) {
	t.Setenv("OPENFGA_STORE_ID", "01J00000000000000000000000")
	t.Setenv("OPENFGA_AUTHORIZATION_MODEL_ID", "01J00000000000000000000001")
	t.Setenv("OPENFGA_API_KEY", "test-key")
	t.Setenv("EXTAUTHZ_JWK_SET_URL", "http://localhost:8080/jwks.json")
	// Invalid Kafka config must be ignored by serve.
	t.Setenv("KAFKA_BROKERS", "")
	t.Setenv("KAFKA_CONSUMER_GROUP", "")
	t.Setenv("POSTGRES_CONNECT_TIMEOUT", "5s")

	cfg, err := config.LoadConfigFor(serveCmd,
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
	require.NoError(t, err)
	assert.False(t, cfg.HasComponent(config.ComponentKafka))
	assert.False(t, cfg.HasComponent(config.ComponentListener))

	// Cancelled parent context must stop serve during integration init without hanging.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	serveCmd.SetContext(ctx)
	t.Cleanup(func() { serveCmd.SetContext(context.Background()) })

	start := time.Now()
	err = serve(serveCmd, nil)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}
