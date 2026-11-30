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

func TestEnsureTopics_AllModesIgnoreJWKSAndConsumerGroup(t *testing.T) {
	for _, mode := range []string{config.ListenModePlatform, config.ListenModeStandalone, config.ListenModeHybrid} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LISTENER_MODE", mode)
			t.Setenv("EXTAUTHZ_JWK_SET_URL", "not-a-url")
			t.Setenv("KAFKA_CONSUMER_GROUP", "")
			t.Setenv("KAFKA_BROKERS", "127.0.0.1:1")
			t.Setenv("LISTENER_FEDERATED_SERVICES_STRATEGY", "config")
			t.Setenv("LISTENER_FEDERATED_SERVICES", "billing")

			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			ensureTopicsCmd.SetContext(ctx)
			t.Cleanup(func() { ensureTopicsCmd.SetContext(context.Background()) })

			start := time.Now()
			err := runEnsureTopics(ensureTopicsCmd, nil)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to ensure topics")
			assert.Less(t, time.Since(start), 2*time.Second)
		})
	}
}
