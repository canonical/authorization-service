// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/go-sdk/credentials"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"

	"github.com/canonical/authorization-service/authz/model"
	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	kafkaintegration "github.com/canonical/authorization-service/internal/integration/kafka"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/integration/sts"
	"github.com/canonical/authorization-service/internal/integration/valkey"
	"github.com/canonical/authorization-service/internal/metrics"
	ruleRepository "github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/permissions"
	"github.com/canonical/authorization-service/internal/service/rules"
)

type ClosableClientConnInterface interface {
	io.Closer
	grpc.ClientConnInterface
}

// Services holds all business logic services
type Services struct {
	Permissions   *permissions.Service
	ExternalAuthz *authz.ExternalAuthzService
}

// Integrations holds all external service clients
type Integrations struct {
	jwkSetUrl           string
	MultitenancyEnabled bool
	OpenFGA             openfga.OpenFGAClientInterface
	Valkey              valkey.CacheClientInterface
	STS                 stsv1.SecurityTokenServiceClient
	Postgres            postgres.DBClientInterface
	KafkaConsumer       kafkaintegration.ConsumerInterface
	ServiceRegistry     *listen.ServiceRegistry

	stsConn ClosableClientConnInterface
}

// JWKSetURL returns the derived JWKS endpoint URL when external authorization
// or standalone/hybrid listener ingestion is active.
func (i *Integrations) JWKSetURL() string {
	return i.jwkSetUrl
}

func needsJWKSetURL(cfg *Config) bool {
	if cfg.ExtAuthzService == nil {
		return false
	}
	if cfg.HasComponent(ComponentExtAuthz) {
		return true
	}
	if cfg.HasComponent(ComponentListener) && cfg.Listener != nil {
		mode := cfg.Listener.GetMode()
		return mode == ListenModeStandalone || mode == ListenModeHybrid
	}
	return false
}

func InitializeIntegrations(ctx context.Context, cfg *Config, logger *slog.Logger, tracer trace.Tracer) (*Integrations, error) {
	var err error
	integrations := &Integrations{
		MultitenancyEnabled: cfg.MultitenancyEnabled,
	}

	cleanupOnError := func(cause error) (*Integrations, error) {
		if cleanupErr := integrations.CleanupIntegrations(ctx, logger); cleanupErr != nil {
			return nil, errors.Join(cause, cleanupErr)
		}
		return nil, cause
	}

	if needsJWKSetURL(cfg) {
		integrations.jwkSetUrl = cfg.ExtAuthzService.JwkSetURL
	}

	// Initialize OpenFGA
	if cfg.OpenFGA != nil && (cfg.HasComponent(ComponentOpenFGA) || cfg.HasComponent(ComponentOpenFGAModelWriter)) {
		var creds *credentials.Credentials
		if cfg.OpenFGA.ApiKey != "" {
			creds, err = credentials.NewCredentials(credentials.Credentials{
				Method: credentials.CredentialsMethodApiToken,
				Config: &credentials.Config{
					ApiToken: cfg.OpenFGA.ApiKey,
				},
			})
			if err != nil {
				return cleanupOnError(fmt.Errorf("error loading OpenFGA auth credentials: %w", err))
			}
		}

		openfgaClient, err := client.NewSdkClient(
			&client.ClientConfiguration{
				ApiUrl:               cfg.OpenFGA.Address,
				Credentials:          creds,
				AuthorizationModelId: cfg.OpenFGA.AuthorizationModelID,
				Telemetry:            nil,
			},
		)
		if err != nil {
			return cleanupOnError(fmt.Errorf("failed to create OpenFGA SDK client: %w", err))
		}

		if cfg.OpenFGA.Timeout > 0 && openfgaClient.GetConfig().HTTPClient != nil {
			hc := *openfgaClient.GetConfig().HTTPClient
			hc.Timeout = cfg.OpenFGA.Timeout
			openfgaClient.GetConfig().HTTPClient = &hc
		}

		if cfg.OpenFGA.StoreID != "" {
			if err := openfgaClient.SetStoreId(cfg.OpenFGA.StoreID); err != nil {
				return cleanupOnError(fmt.Errorf("failed to set OpenFGA store ID: %w", err))
			}
		}

		integrations.OpenFGA = openfgaClient
	}

	// Initialize Valkey
	if cfg.HasComponent(ComponentValkey) {
		if cfg.Valkey != nil && cfg.Valkey.Enabled {
			valkeyClient, err := valkey.NewClient(ctx, cfg.Valkey.ToClientConfig(), logger)
			if err != nil {
				return cleanupOnError(fmt.Errorf("failed to create Valkey client: %w", err))
			}
			integrations.Valkey = valkeyClient
		} else {
			logger.InfoContext(ctx, "Valkey disabled, using no-op client")
			integrations.Valkey = valkey.NewNoopClient(logger)
		}
	}

	// Initialize Postgres
	if cfg.Postgres != nil && cfg.HasComponent(ComponentPostgres) {
		pgClient, err := postgres.NewClient(ctx, cfg.Postgres.ToClientConfig(), logger, tracer)
		if err != nil {
			return cleanupOnError(fmt.Errorf("failed to create Postgres client: %w", err))
		}
		integrations.Postgres = pgClient
	}

	// Initialize STS
	if cfg.STS != nil && cfg.HasComponent(ComponentSTS) {
		stsConn, err := sts.NewConnection(ctx, cfg.STS.ToClientConfig())
		if err != nil {
			return cleanupOnError(fmt.Errorf("failed to create STS connection: %w", err))
		}
		integrations.stsConn = stsConn

		integrations.STS = sts.NewSTSClientWrapper(
			stsv1.NewSecurityTokenServiceClient(integrations.stsConn),
			logger,
			tracer,
		)
	}

	return integrations, nil
}

// BuildServiceRegistry constructs a listen.ServiceRegistry based on ListenerConfig
// strategy settings (auto, fs, config) and model.ModelFS.
func BuildServiceRegistry(cfg *ListenerConfig) (*listen.ServiceRegistry, error) {
	if cfg == nil {
		return listen.NewServiceRegistry(nil)
	}

	strategy := cfg.FederatedServicesStrategy
	if strategy == "" {
		strategy = "auto"
	}

	useFS := false
	switch strategy {
	case "fs":
		useFS = true
	case "config":
		useFS = false
	case "auto":
		useFS = len(cfg.FederatedServices) == 0
	default:
		return nil, fmt.Errorf("unknown federated services strategy: %q", strategy)
	}

	if useFS {
		return listen.NewServiceRegistryFromFS(model.ModelFS, "services", "dummy", "core")
	}

	return listen.NewServiceRegistry(cfg.FederatedServices)
}

// InitServiceRegistry initializes the federated service registry on Integrations.
func (i *Integrations) InitServiceRegistry(cfg *Config) error {
	var listenerCfg *ListenerConfig
	if cfg != nil {
		listenerCfg = cfg.Listener
	}
	registry, err := BuildServiceRegistry(listenerCfg)
	if err != nil {
		return fmt.Errorf("failed to build federated service registry: %w", err)
	}
	i.ServiceRegistry = registry
	return nil
}

// NewOIDCVerifier constructs an OIDC token verifier backed by the remote JWKS URL.
func NewOIDCVerifier(ctx context.Context, jwkSetURL string) authz.OidcVerifier {
	keySet := oidc.NewRemoteKeySet(ctx, jwkSetURL)
	return oidc.NewVerifier("", keySet, &oidc.Config{
		SkipClientIDCheck:    true,
		SkipIssuerCheck:      true,
		SupportedSigningAlgs: []string{oidc.RS256, oidc.ES256},
	})
}

// InitKafkaConsumer initializes the Kafka consumer and service registry for the listener component.
// It is kept separate from InitializeIntegrations so that non-listening components (worker, serve, reaper)
// do not join the consumer group and partition-starve active listeners.
func (i *Integrations) InitKafkaConsumer(ctx context.Context, cfg *Config, logger *slog.Logger) error {
	if i.KafkaConsumer != nil {
		if err := i.KafkaConsumer.Close(); err != nil {
			return fmt.Errorf("failed to close previous Kafka consumer: %w", err)
		}
		i.KafkaConsumer = nil
	}

	mode := ListenModePlatform
	if cfg != nil && cfg.Listener != nil {
		mode = cfg.Listener.GetMode()
	}
	kafkaActive := cfg != nil && cfg.HasComponent(ComponentListener) && cfg.Kafka != nil && (mode == ListenModePlatform || mode == ListenModeHybrid)
	if kafkaActive && len(cfg.Kafka.Brokers) > 0 && cfg.Kafka.ConsumerGroup != "" {
		if i.ServiceRegistry == nil {
			if err := i.InitServiceRegistry(cfg); err != nil {
				return err
			}
		}

		kafkaClient, err := kafkaintegration.NewClient(
			kafkaintegration.Config{
				Brokers:       cfg.Kafka.Brokers,
				ConsumerGroup: cfg.Kafka.ConsumerGroup,
				Topics:        i.ServiceRegistry.Topics(),
			},
			logger,
		)
		if err != nil {
			return fmt.Errorf("failed to create Kafka client: %w", err)
		}
		i.KafkaConsumer = kafkaClient
	} else {
		logger.InfoContext(ctx, "Kafka disabled, using no-op client")
		i.KafkaConsumer = kafkaintegration.NewNoopClient(logger)
		if i.ServiceRegistry == nil {
			emptyRegistry, _ := listen.NewServiceRegistry(nil)
			i.ServiceRegistry = emptyRegistry
		}
	}

	return nil
}

// InitializeServices builds the business-logic services. reg registers the
// recorders backing each service's Metrics seam; pass a fresh
// internal/metrics.NewRegistry() per process.
func (i *Integrations) InitializeServices(tracer trace.Tracer, serviceLogger *slog.Logger, reg *prometheus.Registry) *Services {
	ruleRepo := ruleRepository.NewPostgresRuleRepository(i.Postgres, metrics.NewRepositoryRecorder(reg))
	matcher := rules.NewRuleMatcher()
	resolver := rules.NewTupleResolver()
	resourceMapper := rules.NewResourceMapper(ruleRepo, matcher, resolver)

	verifier := NewOIDCVerifier(context.Background(), i.jwkSetUrl)

	extAuthz := authz.NewExternalAuthzService(verifier, i.STS, resourceMapper, i.OpenFGA, i.MultitenancyEnabled, metrics.NewCheckRecorder(reg), serviceLogger, tracer)

	return &Services{
		Permissions:   permissions.NewService(i.Valkey, metrics.NewPermissionsRecorder(reg), serviceLogger),
		ExternalAuthz: extAuthz,
	}
}

// CleanupIntegrations closes all initialized clients and returns any joined errors.
func (i *Integrations) CleanupIntegrations(ctx context.Context, logger *slog.Logger) error {
	var errs []error

	if i.KafkaConsumer != nil {
		if err := i.KafkaConsumer.Close(); err != nil {
			logger.ErrorContext(ctx, "Failed to close Kafka consumer", "error", err)
			errs = append(errs, fmt.Errorf("kafka consumer close: %w", err))
		}
	}

	if i.Valkey != nil {
		if err := i.Valkey.Close(); err != nil {
			logger.ErrorContext(ctx, "Failed to close Valkey client", "error", err)
			errs = append(errs, fmt.Errorf("valkey close: %w", err))
		}
	}

	if i.Postgres != nil {
		i.Postgres.Close()
	}

	if i.stsConn != nil {
		if err := i.stsConn.Close(); err != nil {
			logger.ErrorContext(ctx, "Failed to close STS connection", "error", err)
			errs = append(errs, fmt.Errorf("sts connection close: %w", err))
		}
	}

	return errors.Join(errs...)
}
