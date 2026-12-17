// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/canonical/authorization-service/internal/metrics"
)

const (
	testModelID   = "01J00000000000000000000001"
	testModelJSON = `{"authorization_model":{"id":"01J00000000000000000000001","schema_version":"1.1","type_definitions":[{"type":"user"},{"type":"tenant","relations":{"can_edit":{"this":{}}},"metadata":{"relations":{"can_edit":{"directly_related_user_types":[{"type":"user"}]}}}}]}}`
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
		assert.NotContains(t, reg.Slugs(), "authorization-service")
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
		assert.NotContains(t, reg.Slugs(), "authorization-service")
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
	t.Run("strategy config rejects reserved authorization-service slug", func(t *testing.T) {
		cfg := &ListenerConfig{
			FederatedServicesStrategy: "config",
			FederatedServices:         []string{"authorization-service"},
		}
		_, err := BuildServiceRegistry(cfg)
		assert.Error(t, err)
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

func TestInitializeServices_RuleIngestionHasNoAuthDependencies(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	integrations := &Integrations{}

	services, err := integrations.InitializeServices(noop.NewTracerProvider().Tracer("test"), logger, metrics.NewRegistry(), ServiceOptions{})
	require.NoError(t, err)
	require.NotNil(t, services.RuleIngestion)
	assert.Empty(t, integrations.jwkSetUrl)
	assert.Nil(t, integrations.STS)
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
	integrations, err := InitializeIntegrations(cfg, logger, tracer)
	require.NoError(t, err)
	defer integrations.CleanupIntegrations(logger)

	// THEN OpenFGA, Valkey, and STS are NOT initialized because their components were not requested
	assert.Nil(t, integrations.OpenFGA)
	assert.Nil(t, integrations.Valkey)
	assert.Nil(t, integrations.STS)
	assert.Equal(t, "http://localhost:8080/.well-known/jwks.json", integrations.jwkSetUrl)
}

// stubDB satisfies postgres.DBClientInterface for wiring tests. The management
// branch only constructs repositories; it does not issue queries.
type stubDB struct{}

func (stubDB) Query(context.Context, string, ...interface{}) (pgx.Rows, error) { return nil, nil }
func (stubDB) QueryRow(context.Context, string, ...interface{}) pgx.Row        { return nil }
func (stubDB) Exec(context.Context, string, ...interface{}) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (stubDB) Begin(context.Context) (pgx.Tx, error) { return nil, nil }
func (stubDB) Builder() sq.StatementBuilderType {
	return sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
}
func (stubDB) Ping(context.Context) error { return nil }
func (stubDB) Close()                     {}

func TestInitializeServices_ManagementBranchSharesRepositoryRecorder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(testModelJSON))
	}))
	defer srv.Close()

	sdk, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: srv.URL})
	require.NoError(t, err)
	require.NoError(t, sdk.SetStoreId("01J00000000000000000000000"))

	integrations := &Integrations{
		OpenFGA:        sdk,
		Postgres:       stubDB{},
		openFGAModelID: testModelID,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	services, err := integrations.InitializeServices(tracer, logger, metrics.NewRegistry(), ServiceOptions{Management: true})
	require.NoError(t, err)
	require.NotNil(t, services)
	assert.NotNil(t, services.RebacManagement)
}

func TestInitializeServices_ManagementDisabledSkipsModelRead(t *testing.T) {
	var modelReads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		modelReads.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(testModelJSON))
	}))
	defer srv.Close()

	sdk, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: srv.URL})
	require.NoError(t, err)
	require.NoError(t, sdk.SetStoreId("01J00000000000000000000000"))

	integrations := &Integrations{
		OpenFGA:        sdk,
		Postgres:       stubDB{},
		openFGAModelID: testModelID,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	// authz check disables management, so it must not read the model even though
	// OpenFGA, Postgres, and a model ID are present.
	services, err := integrations.InitializeServices(tracer, logger, metrics.NewRegistry(), ServiceOptions{Management: false})
	require.NoError(t, err)
	require.NotNil(t, services)
	assert.Nil(t, services.RebacManagement)
	assert.Zero(t, modelReads.Load())
}

func TestInitializeServices_ManagementEnabledFailsOnModelReadError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"code":"internal_error","message":"model read failed"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()

	sdk, err := client.NewSdkClient(&client.ClientConfiguration{
		ApiUrl:      srv.URL,
		RetryParams: &fgaSdk.RetryParams{MaxRetry: 0, MinWaitInMs: 1},
	})
	require.NoError(t, err)
	require.NoError(t, sdk.SetStoreId("01J00000000000000000000000"))

	integrations := &Integrations{
		OpenFGA:        sdk,
		Postgres:       stubDB{},
		openFGAModelID: testModelID,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	// serve enables management, so a model-read failure must abort startup.
	services, err := integrations.InitializeServices(tracer, logger, metrics.NewRegistry(), ServiceOptions{Management: true})
	require.Error(t, err)
	assert.Nil(t, services)
	assert.Contains(t, err.Error(), "failed to build authorization model inspector")
}

func TestInitializeIntegrations_OpenFGATimeoutDoesNotMutateDefaultClient(t *testing.T) {
	originalDefault := http.DefaultClient
	transport := &http.Transport{}
	http.DefaultClient = &http.Client{
		Transport: transport,
		Timeout:   7 * time.Second,
	}
	t.Cleanup(func() { http.DefaultClient = originalDefault })

	cfg := &Config{
		OpenFGA: &OpenFGAConfig{
			Address: "http://127.0.0.1:1",
			Timeout: 250 * time.Millisecond,
		},
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	integrations, err := InitializeIntegrations(cfg, logger, tracer)
	require.NoError(t, err)
	defer integrations.CleanupIntegrations(logger)

	require.NotNil(t, integrations.OpenFGA)
	sdkClient, ok := integrations.OpenFGA.(*client.OpenFgaClient)
	require.True(t, ok)
	sdkHTTPClient := sdkClient.GetConfig().HTTPClient
	require.NotNil(t, sdkHTTPClient)

	assert.Equal(t, 250*time.Millisecond, sdkHTTPClient.Timeout)
	assert.Same(t, transport, sdkHTTPClient.Transport)
	assert.NotSame(t, http.DefaultClient, sdkHTTPClient)
	assert.Equal(t, 7*time.Second, http.DefaultClient.Timeout)
}
