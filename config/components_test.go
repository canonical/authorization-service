// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fullyPopulatedConfig() *Config {
	return &Config{
		Server:          &ServerConfig{GRPCPort: 9091, HTTPPort: 8070, Host: "0.0.0.0", GracefulShutdownTimeout: time.Second},
		ExtAuthzService: &ExtAuthzServiceConfig{JwkSetURL: "http://localhost:8080/jwks.json"},
		OpenFGA:         &OpenFGAConfig{Address: "http://localhost:8081", StoreID: "01J00000000000000000000000", AuthorizationModelID: "01J00000000000000000000001", ApiKey: "key", Timeout: time.Second},
		Valkey:          &ValkeyConfig{Address: "localhost:6379", PoolSize: 1, Timeout: time.Second},
		STS:             &STSConfig{Address: "localhost:9090", Timeout: time.Second},
		Postgres:        &PostgresConfig{Host: "localhost", Port: 5432, User: "u", DBName: "db", SSLMode: "disable", MaxOpenConns: 1, MaxIdleConns: 1, ConnectTimeout: time.Second},
		Logging:         &LoggingConfig{Level: "info", Format: "json"},
		Telemetry:       &TelemetryConfig{ServiceName: "svc"},
		Kafka:           &KafkaConfig{Brokers: []string{"localhost:9092"}, ConsumerGroup: "g", TopicPartitions: 1, TopicReplicationFactor: 1},
		Listener:        &ListenerConfig{Mode: ListenModePlatform, FederatedServicesStrategy: "auto"},
		Worker:          &WorkerConfig{BatchSize: 1, MaxAttempts: 1},
		Metrics:         &MetricsConfig{Port: 9100, Path: "/metrics"},
	}
}

func TestHasComponent_UnvalidatedConfigSelectsEverySection(t *testing.T) {
	cfg := fullyPopulatedConfig()

	assert.True(t, cfg.HasComponent(ComponentPostgres))
	assert.True(t, cfg.HasComponent(ComponentKafka))
}

func TestValidateComponents_EmptySelectionSelectsNothing(t *testing.T) {
	cfg := fullyPopulatedConfig()

	require.NoError(t, cfg.ValidateComponents())

	for _, comp := range AllComponents {
		assert.False(t, cfg.HasComponent(comp), "component %s must not be selected", comp)
	}
}

func TestValidateComponents_FailureKeepsPreviousSelection(t *testing.T) {
	cfg := fullyPopulatedConfig()
	require.NoError(t, cfg.ValidateComponents(ComponentLogging))

	cfg.Postgres.Host = ""
	require.Error(t, cfg.ValidateComponents(ComponentLogging, ComponentPostgres))

	assert.True(t, cfg.HasComponent(ComponentLogging))
	assert.False(t, cfg.HasComponent(ComponentPostgres))
}

func TestComponentShutdown_Validation(t *testing.T) {
	tests := []struct {
		name    string
		server  *ServerConfig
		wantErr string
	}{
		{name: "missing server section", server: nil, wantErr: "server configuration is missing"},
		{name: "zero timeout", server: &ServerConfig{}, wantErr: "shutdown_timeout must be positive"},
		{name: "negative timeout", server: &ServerConfig{GracefulShutdownTimeout: -time.Second}, wantErr: "shutdown_timeout must be positive"},
		{name: "positive timeout without ports", server: &ServerConfig{GracefulShutdownTimeout: time.Second}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Server: tc.server}
			err := cfg.ValidateComponents(ComponentShutdown)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestComponentServer_RejectsNonPositiveShutdownTimeout(t *testing.T) {
	cfg := fullyPopulatedConfig()
	cfg.Server.GracefulShutdownTimeout = 0

	require.Error(t, cfg.ValidateComponents(ComponentServer))
}

func TestComponentServiceRegistry_Validation(t *testing.T) {
	tests := []struct {
		name     string
		listener *ListenerConfig
		wantErr  string
	}{
		{name: "missing listener section", listener: nil, wantErr: "listener configuration is missing"},
		{name: "unknown strategy", listener: &ListenerConfig{FederatedServicesStrategy: "bogus"}, wantErr: "federated_services_strategy"},
		{name: "config strategy without services", listener: &ListenerConfig{FederatedServicesStrategy: "config"}, wantErr: "federated_services is required"},
		{name: "invalid mode is ignored", listener: &ListenerConfig{Mode: "bogus", FederatedServicesStrategy: "auto"}},
		{name: "empty strategy defaults to auto", listener: &ListenerConfig{}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Listener: tc.listener}
			err := cfg.ValidateComponents(ComponentServiceRegistry)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestComponentKafkaAdmin_Validation(t *testing.T) {
	tests := []struct {
		name    string
		kafka   *KafkaConfig
		wantErr string
	}{
		{name: "missing kafka section", kafka: nil, wantErr: "kafka configuration is missing"},
		{name: "blank brokers", kafka: &KafkaConfig{Brokers: []string{" "}, TopicPartitions: 1, TopicReplicationFactor: 1}, wantErr: "brokers is required"},
		{name: "zero partitions", kafka: &KafkaConfig{Brokers: []string{"b:9092"}, TopicReplicationFactor: 1}, wantErr: "TopicPartitions"},
		{name: "zero replication factor", kafka: &KafkaConfig{Brokers: []string{"b:9092"}, TopicPartitions: 1}, wantErr: "TopicReplicationFactor"},
		{name: "no consumer group required", kafka: &KafkaConfig{Brokers: []string{"b:9092"}, TopicPartitions: 1, TopicReplicationFactor: 1}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{Kafka: tc.kafka}
			err := cfg.ValidateComponents(ComponentKafkaAdmin)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
		})
	}
}

func TestRequestedBackendTimeoutsMustBePositive(t *testing.T) {
	tests := []struct {
		name      string
		component Component
		mutate    func(*Config)
	}{
		{name: "postgres connect timeout", component: ComponentPostgres, mutate: func(c *Config) { c.Postgres.ConnectTimeout = 0 }},
		{name: "openfga timeout", component: ComponentOpenFGA, mutate: func(c *Config) { c.OpenFGA.Timeout = 0 }},
		{name: "openfga model writer timeout", component: ComponentOpenFGAModelWriter, mutate: func(c *Config) { c.OpenFGA.Timeout = -time.Second }},
		{name: "sts timeout", component: ComponentSTS, mutate: func(c *Config) { c.STS.Timeout = 0 }},
		{name: "enabled valkey timeout", component: ComponentValkey, mutate: func(c *Config) { c.Valkey.Enabled = true; c.Valkey.Timeout = 0 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fullyPopulatedConfig()
			require.NoError(t, cfg.ValidateComponents(tc.component))

			tc.mutate(cfg)
			require.ErrorContains(t, cfg.ValidateComponents(tc.component), "timeout")
		})
	}
}

func TestDisabledValkeyIgnoresTimeout(t *testing.T) {
	cfg := fullyPopulatedConfig()
	cfg.Valkey.Enabled = false
	cfg.Valkey.Timeout = 0

	require.NoError(t, cfg.ValidateComponents(ComponentValkey))
}

func TestUnrequestedTimeoutsAreNotValidated(t *testing.T) {
	cfg := fullyPopulatedConfig()
	cfg.Postgres.ConnectTimeout = 0
	cfg.STS.Timeout = 0

	require.NoError(t, cfg.ValidateComponents(ComponentLogging, ComponentServiceRegistry))
}

func TestLoadConfigFor_ServiceRegistryIgnoresIngestionSettings(t *testing.T) {
	for _, mode := range []string{ListenModePlatform, ListenModeStandalone, ListenModeHybrid} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("LISTENER_MODE", mode)
			t.Setenv("EXTAUTHZ_JWK_SET_URL", "not-a-url")
			t.Setenv("KAFKA_CONSUMER_GROUP", " ")
			t.Setenv("LISTENER_FEDERATED_SERVICES_STRATEGY", "config")
			t.Setenv("LISTENER_FEDERATED_SERVICES", "payments")
			cmd := &cobra.Command{}
			cmd.Flags().String("config", "", "")

			cfg, err := LoadConfigFor(cmd, ComponentServiceRegistry)

			require.NoError(t, err)
			assert.Equal(t, []string{"payments"}, cfg.Listener.FederatedServices)
			assert.False(t, cfg.HasComponent(ComponentKafka))
			assert.False(t, cfg.HasComponent(ComponentListener))
		})
	}
}
