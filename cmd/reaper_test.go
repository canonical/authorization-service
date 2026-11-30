// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReaper_RejectsNonPositiveShutdownTimeout(t *testing.T) {
	t.Setenv("SERVER_SHUTDOWN_TIMEOUT", "0s")

	err := runReaperCmd(reaperCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "shutdown_timeout must be positive")
}

func TestReaper_IgnoresUnrelatedBackendsAndHonorsCancellation(t *testing.T) {
	t.Setenv("OPENFGA_STORE_ID", "")
	t.Setenv("OPENFGA_API_KEY", "")
	t.Setenv("EXTAUTHZ_JWK_SET_URL", "not-a-url")
	t.Setenv("KAFKA_BROKERS", "")
	t.Setenv("POSTGRES_HOST", "127.0.0.1")
	t.Setenv("POSTGRES_PORT", "1")
	t.Setenv("POSTGRES_CONNECT_TIMEOUT", "5s")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	reaperCmd.SetContext(ctx)
	t.Cleanup(func() { reaperCmd.SetContext(context.Background()) })

	start := time.Now()
	err := runReaperCmd(reaperCmd, nil)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integration initialization failed")
	assert.Less(t, time.Since(start), 2*time.Second)
}
