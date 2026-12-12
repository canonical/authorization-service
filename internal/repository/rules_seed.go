// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/canonical/authorization-service/internal/model/rules"
)

// ErrServiceRulesNotFound is returned when no route rules exist for a service slug.
var ErrServiceRulesNotFound = errors.New("service rules not found")

const serviceRulesSelect = `
	SELECT
		fs.slug,
		COALESCE(fs.description, ''),
		ar.id,
		ar.revision,
		ar.method::text,
		ar.match,
		ar.priority,
		art.user_resource_type,
		art.permission,
		art.object_resource_type,
		art.object_resource_id
	FROM federated_service fs
	JOIN authorization_rule ar ON ar.service_id = fs.id
	JOIN authorization_rule_tuple art ON art.rule_id = ar.id
`

const serviceRulesOrder = `
	ORDER BY ar.priority ASC, ar.method ASC, ar.match ASC,
		art.user_resource_type ASC, art.permission ASC,
		art.object_resource_type ASC, art.object_resource_id ASC
`

// GetCurrentRevision retrieves the current revision from the DB for a service.
// Returns (revision, found, error).
func (r *PostgresRuleRepository) GetCurrentRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error) {
	var revision string
	err := tx.QueryRow(ctx, "SELECT revision FROM authorization_rule WHERE service_id = $1 LIMIT 1", serviceID).Scan(&revision)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get current revision: %w", err)
	}
	return revision, true, nil
}

// GetCurrentBackfillRevision retrieves the current role_type_mappings revision
// from the DB for a service. Returns (revision, found, error).
func (r *PostgresRuleRepository) GetCurrentBackfillRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error) {
	var revision string
	err := tx.QueryRow(ctx, "SELECT revision FROM role_type_mappings WHERE service_id = $1 LIMIT 1", serviceID).Scan(&revision)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to get current backfill revision: %w", err)
	}
	return revision, true, nil
}

// GetCurrentRules retrieves the active rule set inside tx. The caller must hold
// the service row lock when it needs a stable comparison.
func (r *PostgresRuleRepository) GetCurrentRules(ctx context.Context, tx pgx.Tx, serviceID string) (*rules.StoredServiceRules, error) {
	rows, err := tx.Query(ctx, serviceRulesSelect+" WHERE ar.service_id = $1 "+serviceRulesOrder, serviceID)
	if err != nil {
		return nil, fmt.Errorf("failed to query current service rules: %w", err)
	}
	defer rows.Close()

	return scanStoredServiceRules(rows)
}

// UpsertFederatedService upserts the federated service by its slug.
// If it already exists, its description is updated. Returns the service ID.
func (r *PostgresRuleRepository) UpsertFederatedService(ctx context.Context, tx pgx.Tx, slug, description string) (string, error) {
	var id string
	newID := uuid.New().String()

	err := tx.QueryRow(ctx, `
		INSERT INTO federated_service (id, slug, description, tenant)
		VALUES ($1, $2, $3, NULL)
		ON CONFLICT (slug) DO UPDATE
		SET description = EXCLUDED.description
		RETURNING id
	`, newID, slug, description).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("failed to upsert federated service: %w", err)
	}
	return id, nil
}

// LockFederatedService acquires a row-level FOR UPDATE lock on the federated_service
// row for the duration of tx so concurrent rule updates for the same service serialize.
func (r *PostgresRuleRepository) LockFederatedService(ctx context.Context, tx pgx.Tx, serviceID string) error {
	var lockedID string
	if err := tx.QueryRow(ctx, "SELECT id FROM federated_service WHERE id = $1 FOR UPDATE", serviceID).Scan(&lockedID); err != nil {
		return fmt.Errorf("failed to lock federated service: %w", err)
	}
	return nil
}

// ReplaceServiceRules atomically replaces all route rules for a service.
func (r *PostgresRuleRepository) ReplaceServiceRules(ctx context.Context, tx pgx.Tx, serviceID, revision string, compiledRules []rules.CompiledRuleWithTuples) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM authorization_rule_tuple
		WHERE rule_id IN (SELECT id FROM authorization_rule WHERE service_id = $1)
	`, serviceID)
	if err != nil {
		return fmt.Errorf("failed to delete existing tuples: %w", err)
	}

	_, err = tx.Exec(ctx, "DELETE FROM authorization_rule WHERE service_id = $1", serviceID)
	if err != nil {
		return fmt.Errorf("failed to delete existing rules: %w", err)
	}

	for _, cr := range compiledRules {
		ruleID := uuid.New().String()
		_, err := tx.Exec(ctx, `
			INSERT INTO authorization_rule (id, revision, service_id, method, match, segment_count, static_prefix, path_regex, priority)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`, ruleID, revision, serviceID, cr.Method, cr.Match, cr.SegmentCount, cr.StaticPrefix, cr.PathRegex, cr.Priority)
		if err != nil {
			return fmt.Errorf("failed to insert rule: %w", err)
		}

		for _, ct := range cr.Tuples {
			tupleID := uuid.New().String()
			_, err := tx.Exec(ctx, `
				INSERT INTO authorization_rule_tuple (id, rule_id, user_resource_type, permission, object_resource_type, object_resource_id)
				VALUES ($1, $2, $3, $4, $5, $6)
			`, tupleID, ruleID, ct.UserResourceType, ct.Permission, ct.ObjectResourceType, ct.ObjectResourceId)
			if err != nil {
				return fmt.Errorf("failed to insert rule tuple: %w", err)
			}
		}
	}

	return nil
}

// DeleteBackfillMappings removes all role_type_mappings rows owned by serviceID.
func (r *PostgresRuleRepository) DeleteBackfillMappings(ctx context.Context, tx pgx.Tx, serviceID string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM role_type_mappings WHERE service_id = $1", serviceID); err != nil {
		return fmt.Errorf("failed to delete existing role_type_mappings: %w", err)
	}
	return nil
}

// InsertBackfillMappings inserts compiled role_type_mappings rows for serviceID.
func (r *PostgresRuleRepository) InsertBackfillMappings(ctx context.Context, tx pgx.Tx, serviceID, revision string, mappings []rules.CompiledBackfillMapping) error {
	for _, m := range mappings {
		id, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("failed to generate UUIDv7 for role_type_mapping: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO role_type_mappings (id, service_id, revision, object_resource_type, role_type_id, relation)
			SELECT $1, $2, $3, $4, rt.id, $5
			FROM role_types rt
			WHERE rt.slug = $6
		`, id.String(), serviceID, revision, m.ObjectResourceType, m.Relation, m.RoleTypeSlug)
		if err != nil {
			return fmt.Errorf("failed to insert role_type_mapping (%s, %s, %s): %w", m.ObjectResourceType, m.RoleTypeSlug, m.Relation, err)
		}
		if tag.RowsAffected() == 0 {
			return fmt.Errorf("role_type slug %q not found", m.RoleTypeSlug)
		}
	}
	return nil
}

// PruneBackfillMappingsExcept deletes role_type_mappings for any service whose
// ID is not in keepServiceIDs (used when reconciling the full embedded catalog).
func (r *PostgresRuleRepository) PruneBackfillMappingsExcept(ctx context.Context, tx pgx.Tx, keepServiceIDs []string) error {
	if len(keepServiceIDs) == 0 {
		if _, err := tx.Exec(ctx, "DELETE FROM role_type_mappings"); err != nil {
			return fmt.Errorf("failed to prune role_type_mappings: %w", err)
		}
		return nil
	}
	if _, err := tx.Exec(ctx, "DELETE FROM role_type_mappings WHERE NOT (service_id = ANY($1))", keepServiceIDs); err != nil {
		return fmt.Errorf("failed to prune role_type_mappings for removed services: %w", err)
	}
	return nil
}

// VerifyBackfillOwnership enforces that every object_resource_type in
// role_type_mappings is owned by at most one service.
func (r *PostgresRuleRepository) VerifyBackfillOwnership(ctx context.Context, tx pgx.Tx) error {
	var conflictType string
	var owners []string
	err := tx.QueryRow(ctx, `
		SELECT rtm.object_resource_type, array_agg(DISTINCT fs.slug ORDER BY fs.slug)
		FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		GROUP BY rtm.object_resource_type
		HAVING count(DISTINCT rtm.service_id) > 1
		ORDER BY rtm.object_resource_type ASC
		LIMIT 1
	`).Scan(&conflictType, &owners)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to verify backfill ownership: %w", err)
	}
	return fmt.Errorf("backfill objectResourceType %q is claimed by multiple services: %v", conflictType, owners)
}

// GetServiceRulesBySlug retrieves the active revision, description, and route rules
// for a federated service slug. Returns ErrServiceRulesNotFound if no rules exist.
func (r *PostgresRuleRepository) GetServiceRulesBySlug(ctx context.Context, slug string) (*rules.StoredServiceRules, error) {
	rows, err := r.db.Query(ctx, serviceRulesSelect+" WHERE fs.slug = $1 "+serviceRulesOrder, slug)
	if err != nil {
		return nil, fmt.Errorf("failed to query service rules: %w", err)
	}
	defer rows.Close()

	return scanStoredServiceRules(rows)
}

// GetActiveRuleMetadata returns path-matching metadata for every active rule
// that belongs to a service other than excludeServiceSlug.
func (r *PostgresRuleRepository) GetActiveRuleMetadata(ctx context.Context, excludeServiceSlug string) ([]rules.RuleMetadata, error) {
	rows, err := r.db.Query(ctx, `
		SELECT fs.slug, ar.method::text, ar.match, ar.static_prefix, ar.segment_count
		FROM authorization_rule ar
		JOIN federated_service fs ON fs.id = ar.service_id
		WHERE fs.slug <> $1
		ORDER BY fs.slug ASC, ar.priority ASC, ar.method ASC, ar.match ASC, ar.id ASC
	`, excludeServiceSlug)
	if err != nil {
		return nil, fmt.Errorf("failed to query active rule metadata: %w", err)
	}
	defer rows.Close()

	var result []rules.RuleMetadata
	indexes := make(map[string]int)
	for rows.Next() {
		var md rules.RuleMetadata
		if err := rows.Scan(&md.ServiceSlug, &md.Method, &md.Match, &md.StaticPrefix, &md.SegmentCount); err != nil {
			return nil, fmt.Errorf("failed to scan active rule metadata: %w", err)
		}
		md.RuleIndex = indexes[md.ServiceSlug]
		indexes[md.ServiceSlug]++
		result = append(result, md)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating active rule metadata: %w", err)
	}
	return result, nil
}

func scanStoredServiceRules(rows pgx.Rows) (*rules.StoredServiceRules, error) {
	var result *rules.StoredServiceRules
	ruleIdxByID := make(map[string]int)

	for rows.Next() {
		var (
			slug     string
			desc     string
			ruleID   string
			revision string
			method   string
			match    string
			priority int
			userType string
			perm     string
			objType  string
			objID    string
		)
		if err := rows.Scan(&slug, &desc, &ruleID, &revision, &method, &match, &priority, &userType, &perm, &objType, &objID); err != nil {
			return nil, fmt.Errorf("failed to scan service rule: %w", err)
		}

		if result == nil {
			result = &rules.StoredServiceRules{
				Service:     slug,
				Revision:    revision,
				Description: desc,
			}
		}

		idx, exists := ruleIdxByID[ruleID]
		if !exists {
			idx = len(result.Rules)
			ruleIdxByID[ruleID] = idx
			result.Rules = append(result.Rules, rules.SeedRule{
				Method:   method,
				Match:    match,
				Priority: priority,
			})
		}
		result.Rules[idx].Tuples = append(result.Rules[idx].Tuples, rules.SeedTuple{
			UserResourceType:   userType,
			Permission:         perm,
			ObjectResourceType: objType,
			ObjectResourceId:   objID,
		})
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating service rules: %w", err)
	}
	if result == nil {
		return nil, ErrServiceRulesNotFound
	}
	return result, nil
}
