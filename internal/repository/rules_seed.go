// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/canonical/authorization-service/internal/model/rules"
)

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

// ReplaceServiceRules atomically replaces all route rules for a service.
func (r *PostgresRuleRepository) ReplaceServiceRules(ctx context.Context, tx pgx.Tx, serviceID, revision string, compiledRules []rules.CompiledRuleWithTuples) error {
	// 1. Delete existing tuples explicitly (not strictly required due to cascade, but requested and safer)
	_, err := tx.Exec(ctx, `
		DELETE FROM authorization_rule_tuple 
		WHERE rule_id IN (SELECT id FROM authorization_rule WHERE service_id = $1)
	`, serviceID)
	if err != nil {
		return fmt.Errorf("failed to delete existing tuples: %w", err)
	}

	// 2. Delete existing rules
	_, err = tx.Exec(ctx, "DELETE FROM authorization_rule WHERE service_id = $1", serviceID)
	if err != nil {
		return fmt.Errorf("failed to delete existing rules: %w", err)
	}

	// 3. Insert new rules and tuples
	for _, cr := range compiledRules {
		ruleID := uuid.New().String()
		_, err := tx.Exec(ctx, `
			INSERT INTO authorization_rule (id, revision, service_id, method, segment_count, static_prefix, path_regex, priority)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, ruleID, revision, serviceID, cr.Method, cr.SegmentCount, cr.StaticPrefix, cr.PathRegex, cr.Priority)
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

// ReplaceBackfillMappings atomically replaces all role_type_mappings rows for a service.
func (r *PostgresRuleRepository) ReplaceBackfillMappings(ctx context.Context, tx pgx.Tx, serviceID, revision string, mappings []rules.CompiledBackfillMapping) error {
	if len(mappings) > 0 {
		objectTypes := make([]string, 0, len(mappings))
		for _, m := range mappings {
			if !slices.Contains(objectTypes, m.ObjectResourceType) {
				objectTypes = append(objectTypes, m.ObjectResourceType)
			}
		}
		slices.Sort(objectTypes)

		var conflictType, conflictOwner string
		err := tx.QueryRow(ctx, `
			SELECT rtm.object_resource_type, fs.slug
			FROM role_type_mappings rtm
			JOIN federated_service fs ON fs.id = rtm.service_id
			WHERE rtm.object_resource_type = ANY($1) AND rtm.service_id <> $2
			ORDER BY rtm.object_resource_type ASC
			LIMIT 1
		`, objectTypes, serviceID).Scan(&conflictType, &conflictOwner)
		if err == nil {
			return fmt.Errorf("backfill objectResourceType %q is already owned by service %q", conflictType, conflictOwner)
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("failed to check backfill ownership: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, "DELETE FROM role_type_mappings WHERE service_id = $1", serviceID); err != nil {
		return fmt.Errorf("failed to delete existing role_type_mappings: %w", err)
	}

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
