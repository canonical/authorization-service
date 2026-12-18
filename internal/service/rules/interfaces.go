// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/openfga/go-sdk/client"

	"github.com/canonical/authorization-service/internal/model/rules"
)

type RuleMatcherInterface interface {
	Match(candidates []*rules.RuleWithTuples, path string) (*rules.RuleWithTuples, error)
	ExtractMatches(pathRegex, path string) (rules.RegexMatches, error)
}

type TupleResolverInterface interface {
	Resolve(userID string, rule *rules.RuleWithTuples, matches rules.RegexMatches) ([]*rules.Tuple, error)
}

type ResourceMapperInterface interface {
	Map(ctx context.Context, userID, method, path string) ([]client.ClientBatchCheckItem, *rules.RuleWithTuples, error)
}

// RuleIngestMetrics records Prometheus metrics for dynamic rule ingestion.
type RuleIngestMetrics interface {
	RecordRuleIngest(result string, duration time.Duration)
}

// RuleIngestRepository defines the persistence operations required by RuleIngestionServer.
type RuleIngestRepository interface {
	UpsertFederatedService(ctx context.Context, tx pgx.Tx, slug, description string) (string, error)
	LockFederatedService(ctx context.Context, tx pgx.Tx, serviceID string) error
	GetCurrentRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error)
	GetCurrentRules(ctx context.Context, tx pgx.Tx, serviceID string) (*rules.StoredServiceRules, error)
	ReplaceServiceRules(ctx context.Context, tx pgx.Tx, serviceID, revision string, compiledRules []rules.CompiledRuleWithTuples) error
	GetServiceRulesBySlug(ctx context.Context, slug string) (*rules.StoredServiceRules, error)
	GetActiveRuleMetadata(ctx context.Context, excludeServiceSlug string) ([]rules.RuleMetadata, error)
}
