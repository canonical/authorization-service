// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/canonical/authorization-service/internal/metrics"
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
	integrations := &Integrations{jwkSetUrl: "http://localhost:8080/.well-known/jwks.json"}

	services, err := integrations.InitializeServices(noop.NewTracerProvider().Tracer("test"), logger, metrics.NewRegistry())
	require.NoError(t, err)
	require.NotNil(t, services.RuleIngestion)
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
	const modelID = "01J00000000000000000000001"
	const modelJSON = `{"authorization_model":{"id":"01J00000000000000000000001","schema_version":"1.1","type_definitions":[{"type":"user"},{"type":"tenant","relations":{"can_edit":{"this":{}}},"metadata":{"relations":{"can_edit":{"directly_related_user_types":[{"type":"user"}]}}}}]}}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(modelJSON))
	}))
	defer srv.Close()

	sdk, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: srv.URL})
	require.NoError(t, err)
	require.NoError(t, sdk.SetStoreId("01J00000000000000000000000"))

	integrations := &Integrations{
		OpenFGA:        sdk,
		Postgres:       stubDB{},
		openFGAModelID: modelID,
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	tracer := noop.NewTracerProvider().Tracer("test")

	services, err := integrations.InitializeServices(tracer, logger, metrics.NewRegistry())
	require.NoError(t, err)
	require.NotNil(t, services)
	assert.NotNil(t, services.RebacManagement)
}
