// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

func TestPostgresRuleRepository_ReplaceBackfillMappings_Success(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
		WithArgs("svc-1").
		WillReturnResult(pgxmock.NewResult("DELETE", 2))
	pool.ExpectExec("INSERT INTO role_type_mappings").
		WithArgs(pgxmock.AnyArg(), "svc-1", "rev-2", "svc-x/contract", "can_delete", "admin").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	pool.ExpectExec("INSERT INTO role_type_mappings").
		WithArgs(pgxmock.AnyArg(), "svc-1", "rev-2", "svc-x/contract", "can_edit", "editor").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)

	mappings := []rules.CompiledBackfillMapping{
		{ObjectResourceType: "svc-x/contract", RoleTypeSlug: "admin", Relation: "can_delete"},
		{ObjectResourceType: "svc-x/contract", RoleTypeSlug: "editor", Relation: "can_edit"},
	}

	require.NoError(t, repo.ReplaceBackfillMappings(context.Background(), tx, "svc-1", "rev-2", mappings))
	require.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_ReplaceBackfillMappings_EmptyClearsExisting(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
		WithArgs("svc-1").
		WillReturnResult(pgxmock.NewResult("DELETE", 1))

	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)

	require.NoError(t, repo.ReplaceBackfillMappings(context.Background(), tx, "svc-1", "rev-2", nil))
	require.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_ReplaceBackfillMappings_UnknownSlugErrors(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
		WithArgs("svc-1").
		WillReturnResult(pgxmock.NewResult("DELETE", 0))
	pool.ExpectExec("INSERT INTO role_type_mappings").
		WithArgs(pgxmock.AnyArg(), "svc-1", "rev-2", "svc-x/contract", "can_view", "unknown").
		WillReturnResult(pgxmock.NewResult("INSERT", 0))

	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)

	err = repo.ReplaceBackfillMappings(context.Background(), tx, "svc-1", "rev-2", []rules.CompiledBackfillMapping{
		{ObjectResourceType: "svc-x/contract", RoleTypeSlug: "unknown", Relation: "can_view"},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "role_type slug \"unknown\" not found")
	require.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_ReplaceBackfillMappings_OwnerConflictErrors(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
		WithArgs("svc-2").
		WillReturnResult(pgxmock.NewResult("DELETE", 0))
	pool.ExpectExec("INSERT INTO role_type_mappings").
		WithArgs(pgxmock.AnyArg(), "svc-2", "rev-1", "tenant", "can_delete", "admin").
		WillReturnError(&pgconn.PgError{
			Code:           pgUniqueViolation,
			ConstraintName: "uq_role_type_mappings_owner_rule",
		})

	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)

	err = repo.ReplaceBackfillMappings(context.Background(), tx, "svc-2", "rev-1", []rules.CompiledBackfillMapping{
		{ObjectResourceType: "tenant", RoleTypeSlug: "admin", Relation: "can_delete"},
	})
	require.Error(t, err)
	var pgErr *pgconn.PgError
	require.True(t, errors.As(err, &pgErr))
	require.Equal(t, pgUniqueViolation, pgErr.Code)
	require.NoError(t, pool.ExpectationsWereMet())
}
