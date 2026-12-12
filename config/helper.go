// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/canonical/authorization-service/authz/model"
	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	kafkaintegration "github.com/canonical/authorization-service/internal/integration/kafka"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/integration/sts"
	"github.com/canonical/authorization-service/internal/integration/valkey"
	"github.com/canonical/authorization-service/internal/metrics"
	permissions_model "github.com/canonical/authorization-service/internal/model/permissions"
	ruleRepository "github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/authz"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/management"
	"github.com/canonical/authorization-service/internal/service/permissions"
	"github.com/canonical/authorization-service/internal/service/rules"
	"github.com/coreos/go-oidc/v3/oidc"
	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/go-sdk/credentials"
	"github.com/prometheus/client_golang/prometheus"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
)

type ClosableClientConnInterface interface {
	io.Closer
	grpc.ClientConnInterface
}

// ServiceOptions controls optional service construction.
type ServiceOptions struct {
	// Management enables construction of the ReBAC management service.
	Management bool
}

// CloneHTTPClient copies an HTTP client and applies timeout without mutating
// the source client. It preserves the transport, redirect policy, and cookie
// jar. A nil source returns a client with only timeout set.
func CloneHTTPClient(base *http.Client, timeout time.Duration) *http.Client {
	if base == nil {
		return &http.Client{Timeout: timeout}
	}
	return &http.Client{
		Transport:     base.Transport,
		CheckRedirect: base.CheckRedirect,
		Jar:           base.Jar,
		Timeout:       timeout,
	}
}

// Services holds all business logic services
type Services struct {
	Permissions     *permissions.Service
	ExternalAuthz   *authz.ExternalAuthzService
	RebacManagement *management.GRPCServer
	RuleIngestion   *rules.RuleIngestionServer
}

// Integrations holds all external service clients
type Integrations struct {
	jwkSetUrl       string
	openFGAModelID  string
	openFGATimeout  time.Duration
	OpenFGA         openfga.OpenFGAClientInterface
	Valkey          valkey.CacheClientInterface
	STS             stsv1.SecurityTokenServiceClient
	Postgres        postgres.DBClientInterface
	KafkaConsumer   kafkaintegration.ConsumerInterface
	ServiceRegistry *listen.ServiceRegistry

	stsConn ClosableClientConnInterface
}

func InitializeIntegrations(cfg *Config, logger *slog.Logger, tracer trace.Tracer) (*Integrations, error) {
	var err error
	integrations := &Integrations{}

	if cfg.ExtAuthzService != nil && (cfg.HasComponent(ComponentExtAuthz) || cfg.HasComponent(ComponentListener)) {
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
				return nil, fmt.Errorf("error loading OpenFGA auth credentials: %v", err)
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
			return nil, fmt.Errorf("failed to create OpenFGA SDK client: %w", err)
		}

		if cfg.OpenFGA.StoreID != "" {
			if err := openfgaClient.SetStoreId(cfg.OpenFGA.StoreID); err != nil {
				return nil, fmt.Errorf("failed to set OpenFGA store ID: %w", err)
			}
		}
		if cfg.OpenFGA.Timeout > 0 {
			sdkConfig := openfgaClient.GetConfig()
			sdkConfig.HTTPClient = CloneHTTPClient(sdkConfig.HTTPClient, cfg.OpenFGA.Timeout)
		}

		integrations.OpenFGA = openfgaClient
		integrations.openFGAModelID = cfg.OpenFGA.AuthorizationModelID
		integrations.openFGATimeout = cfg.OpenFGA.Timeout
	}

	// Initialize Valkey
	if cfg.HasComponent(ComponentValkey) {
		if cfg.Valkey != nil && cfg.Valkey.Enabled {
			integrations.Valkey, err = valkey.NewClient(
				valkey.Config{
					Address:  cfg.Valkey.Address,
					Username: cfg.Valkey.Username,
					Password: cfg.Valkey.Password,
					DB:       cfg.Valkey.DB,
					PoolSize: cfg.Valkey.PoolSize,
					Timeout:  cfg.Valkey.Timeout,
					UseTLS:   cfg.Valkey.UseTLS,
				},
				logger,
			)

			if err != nil {
				return nil, fmt.Errorf("failed to create Valkey client: %w", err)
			}
		} else {
			logger.Info("Valkey disabled, using no-op client")
			integrations.Valkey = valkey.NewNoopClient(logger)
		}
	}

	// Initialize Postgres
	if cfg.Postgres != nil && cfg.HasComponent(ComponentPostgres) {
		integrations.Postgres, err = postgres.NewClient(
			postgres.Config{
				Host:            cfg.Postgres.Host,
				Port:            cfg.Postgres.Port,
				User:            cfg.Postgres.User,
				Password:        cfg.Postgres.Password,
				DBName:          cfg.Postgres.DBName,
				SSLMode:         cfg.Postgres.SSLMode,
				MaxOpenConns:    cfg.Postgres.MaxOpenConns,
				MaxIdleConns:    cfg.Postgres.MaxIdleConns,
				ConnMaxLifetime: cfg.Postgres.ConnMaxLifetime,
				ConnMaxIdleTime: cfg.Postgres.ConnMaxIdleTime,
				ConnectTimeout:  cfg.Postgres.ConnectTimeout,
			},
			logger,
			tracer,
		)

		if err != nil {
			return nil, fmt.Errorf("failed to create Postgres client: %w", err)
		}
	}

	// Initialize STS
	if cfg.STS != nil && cfg.HasComponent(ComponentSTS) {
		integrations.stsConn, err = cfg.STS.CreateSTSConnection()
		if err != nil {
			return nil, fmt.Errorf("failed to create STS connection: %w", err)
		}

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
		return listen.NewServiceRegistryFromFS(model.ModelFS, "services", "dummy", "core", "authorization-service")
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

// openfgaModelReader adapts the OpenFGA SDK client to the ModelInspector's
// AuthorizationModelReader contract by reading a specific model by ID.
type openfgaModelReader struct {
	client openfga.OpenFGAClientInterface
}

// ReadAuthorizationModel reads the authorization model with the given ID.
func (r *openfgaModelReader) ReadAuthorizationModel(ctx context.Context, modelID string) (*openfgav1.AuthorizationModel, error) {
	resp, err := r.client.ReadAuthorizationModelExecute(
		r.client.ReadAuthorizationModel(ctx).Options(client.ClientReadAuthorizationModelOptions{
			AuthorizationModelId: &modelID,
		}),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to read authorization model %q: %w", modelID, err)
	}
	// The SDK model type aliases the proto model's JSON shape; round-trip through
	// protojson into the proto type the ModelInspector consumes.
	sdkModel := resp.GetAuthorizationModel()
	raw, err := json.Marshal(sdkModel)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal authorization model %q: %w", modelID, err)
	}
	var model openfgav1.AuthorizationModel
	if err := protojson.Unmarshal(raw, &model); err != nil {
		return nil, fmt.Errorf("failed to decode authorization model %q: %w", modelID, err)
	}
	return &model, nil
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
func (i *Integrations) InitKafkaConsumer(cfg *Config, logger *slog.Logger) error {
	mode := ListenModePlatform
	if cfg != nil && cfg.Listener != nil {
		mode = cfg.Listener.GetMode()
	}
	kafkaActive := cfg != nil && cfg.Kafka != nil && (mode == ListenModePlatform || mode == ListenModeHybrid)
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
		logger.Info("Kafka disabled, using no-op client")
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
// internal/metrics.NewRegistry() per process. opts controls optional
// management-plane construction.
func (i *Integrations) InitializeServices(tracer trace.Tracer, serviceLogger *slog.Logger, reg *prometheus.Registry, opts ServiceOptions) (*Services, error) {
	repoMetrics := metrics.NewRepositoryRecorder(reg)
	ruleRepo := ruleRepository.NewPostgresRuleRepository(i.Postgres, repoMetrics)
	matcher := rules.NewRuleMatcher()
	resolver := rules.NewTupleResolver()
	resourceMapper := rules.NewResourceMapper(ruleRepo, matcher, resolver)

	verifier := NewOIDCVerifier(context.Background(), i.jwkSetUrl)

	extAuthz := authz.NewExternalAuthzService(verifier, i.STS, resourceMapper, i.OpenFGA, metrics.NewCheckRecorder(reg), serviceLogger, tracer)

	services := &Services{
		Permissions:   permissions.NewService(i.Valkey, metrics.NewPermissionsRecorder(reg), serviceLogger),
		ExternalAuthz: extAuthz,
		RuleIngestion: rules.NewRuleIngestionServer(i.OpenFGA, i.openFGAModelID, i.Postgres, ruleRepo, metrics.NewRuleIngestRecorder(reg), serviceLogger),
	}

	if !opts.Management {
		return services, nil
	}

	// ReBAC management service is only constructed when OpenFGA, Postgres, and a
	// configured authorization model are all present (serve component).
	if i.OpenFGA == nil || i.Postgres == nil || i.openFGAModelID == "" {
		serviceLogger.Info("ReBAC management service disabled: OpenFGA, Postgres or authorization model ID not configured")
		return services, nil
	}

	ctx := context.Background()
	cancel := func() {}
	if i.openFGATimeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, i.openFGATimeout)
	}
	defer cancel()

	insp, err := permissions_model.NewModelInspectorFromReader(ctx, &openfgaModelReader{client: i.OpenFGA}, i.openFGAModelID)
	if err != nil {
		return nil, fmt.Errorf("failed to build authorization model inspector: %w", err)
	}

	mgmtRepo := ruleRepository.NewPostgresManagementRepository(i.Postgres, repoMetrics)
	workRepo := ruleRepository.NewPostgresPermissionWorkRepository(i.Postgres, repoMetrics)
	mgmtSvc := management.NewService(
		management.NewOIDCVerifierAdapter(func(ctx context.Context, token string) (management.TokenClaimsCarrier, error) {
			return verifier.Verify(ctx, token)
		}),
		i.OpenFGA,
		mgmtRepo,
		workRepo,
		insp,
		metrics.NewManagementRecorder(reg),
		serviceLogger,
	)
	services.RebacManagement = management.NewGRPCServer(mgmtSvc)

	return services, nil
}

func (i *Integrations) CleanupIntegrations(logger *slog.Logger) {

	if i.KafkaConsumer != nil {
		if err := i.KafkaConsumer.Close(); err != nil {
			logger.Error("Failed to close Kafka consumer", "error", err)
		}
	}

	if i.Valkey != nil {
		if err := i.Valkey.Close(); err != nil {
			logger.Error("Failed to close Valkey client", "error", err)
		}
	}

	if i.Postgres != nil {
		i.Postgres.Close()
	}

	if i.stsConn != nil {
		if err := i.stsConn.Close(); err != nil {
			logger.Error("Failed to close STS connection", "error", err)
		}
	}
}
