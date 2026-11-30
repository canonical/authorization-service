// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/integration/sts"
	"github.com/canonical/authorization-service/internal/integration/valkey"
)

func TestBuildServiceRegistry_Strategies(t *testing.T) {
	t.Run("strategy fs uses ModelFS scanning excluding dummy and core", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "fs",
			FederatedServices:         []string{"custom-ignored"},
		}
		reg, err := BuildServiceRegistry(cfg)
		require.NoError(t, err)
		assert.Contains(t, reg.Slugs(), "tenant-service")
		assert.NotContains(t, reg.Slugs(), "dummy")
		assert.NotContains(t, reg.Slugs(), "core")
		assert.NotContains(t, reg.Slugs(), "custom-ignored")
	})

	t.Run("strategy config uses explicit slice", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "config",
			FederatedServices:         []string{"payments", "invoicing"},
		}
		reg, err := BuildServiceRegistry(cfg)
		require.NoError(t, err)
		assert.Equal(t, []string{"payments", "invoicing"}, reg.Slugs())
	})

	t.Run("strategy auto with empty slice falls back to FS scanning", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "auto",
			FederatedServices:         nil,
		}
		reg, err := BuildServiceRegistry(cfg)
		require.NoError(t, err)
		assert.Contains(t, reg.Slugs(), "tenant-service")
		assert.NotContains(t, reg.Slugs(), "dummy")
		assert.NotContains(t, reg.Slugs(), "core")
	})

	t.Run("strategy auto with non-empty slice uses config slice", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "auto",
			FederatedServices:         []string{"billing"},
		}
		reg, err := BuildServiceRegistry(cfg)
		require.NoError(t, err)
		assert.Equal(t, []string{"billing"}, reg.Slugs())
	})

	t.Run("unknown strategy returns error", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "invalid",
		}
		_, err := BuildServiceRegistry(cfg)
		assert.Error(t, err)
	})
}

func TestInitServiceRegistry_And_NewOIDCVerifier(t *testing.T) {
	integrations := &Integrations{}
	cfg := &Config{
		Listener: &ListenerConfig{
			FederatedServicesStrategy: "config",
			FederatedServices:         []string{"payments"},
		},
	}

	require.NoError(t, integrations.InitServiceRegistry(cfg))
	require.NotNil(t, integrations.ServiceRegistry)
	assert.Equal(t, []string{"payments"}, integrations.ServiceRegistry.Slugs())

	verifier := NewOIDCVerifier(context.Background(), "http://localhost:8080/.well-known/jwks.json")
	assert.NotNil(t, verifier)
}

func TestInitializeIntegrations_ComponentScoped(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	// GIVEN a Config populated with STS (eager check on invalid port), OpenFGA, and Valkey,
	// but validated ONLY for ComponentListener (standalone mode)
	cfg := &Config{
		Listener: &ListenerConfig{
			Mode:                      ListenModeStandalone,
			FederatedServicesStrategy: "auto",
		},
		ExtAuthzService: &ExtAuthzServiceConfig{
			JwkSetURL: "http://localhost:8080/.well-known/jwks.json",
		},
		OpenFGA: &OpenFGAConfig{
			Address: "http://localhost:8081",
			StoreID: "01J00000000000000000000000",
			ApiKey:  "secret",
		},
		Valkey: &ValkeyConfig{
			Enabled: false,
		},
		STS: &STSConfig{
			Address:              "127.0.0.1:1",
			EagerConnectionCheck: true,
		},
	}
	require.NoError(t, cfg.ValidateComponents(ComponentListener))

	// WHEN InitializeIntegrations is called
	integrations, err := InitializeIntegrations(context.Background(), cfg, logger, tracer)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, integrations.CleanupIntegrations(context.Background(), logger))
	}()

	// THEN OpenFGA, Valkey, and STS are NOT initialized because their components were not requested
	assert.Nil(t, integrations.OpenFGA)
	assert.Nil(t, integrations.Valkey)
	assert.Nil(t, integrations.STS)
	assert.Equal(t, "http://localhost:8080/.well-known/jwks.json", integrations.JWKSetURL())
}

func TestConfig_ToClientConfigConversions(t *testing.T) {
	pgCfg := &PostgresConfig{
		Host:            "db.internal",
		Port:            5433,
		User:            "authz",
		Password:        "p@ss",
		DBName:          "authzdb",
		SSLMode:         "verify-full",
		MaxOpenConns:    25,
		MaxIdleConns:    5,
		ConnMaxLifetime: 10 * time.Minute,
		ConnMaxIdleTime: 2 * time.Minute,
		ConnectTimeout:  3 * time.Second,
	}
	assert.Equal(t, postgres.Config{
		Host:            "db.internal",
		Port:            5433,
		User:            "authz",
		Password:        "p@ss",
		DBName:          "authzdb",
		SSLMode:         "verify-full",
		MaxOpenConns:    25,
		MaxIdleConns:    5,
		ConnMaxLifetime: 10 * time.Minute,
		ConnMaxIdleTime: 2 * time.Minute,
		ConnectTimeout:  3 * time.Second,
	}, pgCfg.ToClientConfig())

	stsCfg := &STSConfig{
		Address:              "sts.internal:9090",
		UseTLS:               true,
		Timeout:              4 * time.Second,
		EagerConnectionCheck: true,
	}
	assert.Equal(t, sts.Config{
		Address:              "sts.internal:9090",
		UseTLS:               true,
		Timeout:              4 * time.Second,
		EagerConnectionCheck: true,
	}, stsCfg.ToClientConfig())

	vkCfg := &ValkeyConfig{
		Address:  "valkey.internal:6379",
		Username: "default",
		Password: "secret",
		DB:       2,
		PoolSize: 8,
		Timeout:  6 * time.Second,
		UseTLS:   true,
	}
	assert.Equal(t, valkey.Config{
		Address:  "valkey.internal:6379",
		Username: "default",
		Password: "secret",
		DB:       2,
		PoolSize: 8,
		Timeout:  6 * time.Second,
		UseTLS:   true,
	}, vkCfg.ToClientConfig())
}

func TestInitializeIntegrations_AppliesOpenFGATimeout(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")
	defaultTimeoutBefore := http.DefaultClient.Timeout

	for _, comp := range []Component{ComponentOpenFGA, ComponentOpenFGAModelWriter} {
		t.Run(string(comp), func(t *testing.T) {
			cfg := fullyPopulatedConfig()
			cfg.OpenFGA.Timeout = 7 * time.Second
			require.NoError(t, cfg.ValidateComponents(comp))

			integrations, err := InitializeIntegrations(context.Background(), cfg, logger, tracer)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, integrations.CleanupIntegrations(context.Background(), logger))
			}()

			sdkClient, ok := integrations.OpenFGA.(*client.OpenFgaClient)
			require.True(t, ok)
			require.NotNil(t, sdkClient.GetConfig().HTTPClient)
			assert.NotSame(t, http.DefaultClient, sdkClient.GetConfig().HTTPClient)
			assert.Equal(t, 7*time.Second, sdkClient.GetConfig().HTTPClient.Timeout)
			assert.Equal(t, defaultTimeoutBefore, http.DefaultClient.Timeout)
			assert.Nil(t, integrations.Valkey)
			assert.Nil(t, integrations.Postgres)
			assert.Nil(t, integrations.STS)
		})
	}
}

func TestInitializeIntegrations_EmptySelectionInitializesNothing(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	cfg := fullyPopulatedConfig()
	cfg.STS.EagerConnectionCheck = true
	cfg.STS.Address = "127.0.0.1:1"
	require.NoError(t, cfg.ValidateComponents())

	integrations, err := InitializeIntegrations(context.Background(), cfg, logger, tracer)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, integrations.CleanupIntegrations(context.Background(), logger))
	}()

	assert.Nil(t, integrations.OpenFGA)
	assert.Nil(t, integrations.Valkey)
	assert.Nil(t, integrations.Postgres)
	assert.Nil(t, integrations.STS)
	assert.Empty(t, integrations.JWKSetURL())
}

func TestInitializeIntegrations_PlatformListenerDoesNotDeriveJWKSetURL(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	cfg := fullyPopulatedConfig()
	cfg.Listener.Mode = ListenModePlatform
	cfg.Postgres = nil // isolate JWKS derivation
	require.NoError(t, cfg.ValidateComponents(ComponentLogging))

	// Re-validate with Listener (platform) + dummy nil postgres won't pass ComponentPostgres,
	// so validate ComponentListener alone.
	require.NoError(t, cfg.ValidateComponents(ComponentListener))

	integrations, err := InitializeIntegrations(context.Background(), cfg, logger, tracer)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, integrations.CleanupIntegrations(context.Background(), logger))
	}()

	assert.Empty(t, integrations.JWKSetURL())
}

func TestInitializeIntegrations_CancelledContextFailsPostgresQuickly(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	cfg := fullyPopulatedConfig()
	host, portStr, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	var port int
	_, err = fmt.Sscanf(portStr, "%d", &port)
	require.NoError(t, err)
	cfg.Postgres.Host = host
	cfg.Postgres.Port = port
	cfg.Postgres.ConnectTimeout = 5 * time.Second
	require.NoError(t, cfg.ValidateComponents(ComponentPostgres))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	integrations, err := InitializeIntegrations(ctx, cfg, logger, tracer)
	require.Error(t, err)
	assert.Nil(t, integrations)
	assert.Less(t, time.Since(start), time.Second)
}

func TestInitializeIntegrations_PartialFailureCleansUpValkey(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = ln.Close() }()

	connClosed := make(chan struct{})
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer func() {
			_ = conn.Close()
			close(connClosed)
		}()
		buf := make([]byte, 256)
		for {
			n, readErr := conn.Read(buf)
			if n > 0 {
				_, _ = conn.Write([]byte("+PONG\r\n"))
			}
			if readErr != nil {
				return
			}
		}
	}()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	cfg := fullyPopulatedConfig()
	cfg.Valkey.Enabled = true
	cfg.Valkey.Address = ln.Addr().String()
	cfg.Valkey.Timeout = time.Second
	cfg.STS.Address = "127.0.0.1:1"
	cfg.STS.EagerConnectionCheck = true
	cfg.STS.Timeout = 100 * time.Millisecond
	require.NoError(t, cfg.ValidateComponents(ComponentValkey, ComponentSTS))

	integrations, err := InitializeIntegrations(context.Background(), cfg, logger, tracer)
	require.Error(t, err)
	assert.Nil(t, integrations)

	select {
	case <-connClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected Valkey connection to be closed when STS initialization failed")
	}
}
