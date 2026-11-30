// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"context"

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

type RuleSeedRepository interface {
	GetCurrentRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error)
	UpsertFederatedService(ctx context.Context, tx pgx.Tx, slug, description string) (string, error)
	ReplaceServiceRules(ctx context.Context, tx pgx.Tx, serviceID, revision string, compiledRules []rules.CompiledRuleWithTuples) error
}

