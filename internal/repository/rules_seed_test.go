// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

func TestPostgresRuleRepository_GetCurrentBackfillRevision(t *testing.T) {
	t.Run("found", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectQuery("SELECT revision FROM role_type_mappings WHERE service_id = \\$1 LIMIT 1").
			WithArgs("svc-1").
			WillReturnRows(pgxmock.NewRows([]string{"revision"}).AddRow("2.0.0"))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		rev, found, err := repo.GetCurrentBackfillRevision(context.Background(), tx, "svc-1")
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, "2.0.0", rev)
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("not found", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectQuery("SELECT revision FROM role_type_mappings WHERE service_id = \\$1 LIMIT 1").
			WithArgs("svc-1").
			WillReturnError(pgx.ErrNoRows)

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		rev, found, err := repo.GetCurrentBackfillRevision(context.Background(), tx, "svc-1")
		require.NoError(t, err)
		require.False(t, found)
		require.Empty(t, rev)
		require.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestPostgresRuleRepository_ReplaceBackfillMappings_Success(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectQuery("SELECT rtm.object_resource_type, fs.slug").
		WithArgs([]string{"svc-x/contract"}, "svc-1").
		WillReturnError(pgx.ErrNoRows)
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
	pool.ExpectQuery("SELECT rtm.object_resource_type, fs.slug").
		WithArgs([]string{"svc-x/contract"}, "svc-1").
		WillReturnError(pgx.ErrNoRows)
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
	t.Run("disjoint triple owned by another service", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectQuery("SELECT rtm.object_resource_type, fs.slug").
			WithArgs([]string{"generic-asset"}, "svc-2").
			WillReturnRows(pgxmock.NewRows([]string{"object_resource_type", "slug"}).AddRow("generic-asset", "asset-service"))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		err = repo.ReplaceBackfillMappings(context.Background(), tx, "svc-2", "rev-1", []rules.CompiledBackfillMapping{
			{ObjectResourceType: "generic-asset", RoleTypeSlug: "viewer", Relation: "can_view"},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "already owned by service \"asset-service\"")
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("unique constraint violation on insert", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectQuery("SELECT rtm.object_resource_type, fs.slug").
			WithArgs([]string{"generic-asset"}, "svc-2").
			WillReturnError(pgx.ErrNoRows)
		pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
			WithArgs("svc-2").
			WillReturnResult(pgxmock.NewResult("DELETE", 0))
		pool.ExpectExec("INSERT INTO role_type_mappings").
			WithArgs(pgxmock.AnyArg(), "svc-2", "rev-1", "generic-asset", "can_delete", "admin").
			WillReturnError(&pgconn.PgError{
				Code:           pgUniqueViolation,
				ConstraintName: "uq_role_type_mappings_owner_rule",
			})

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		err = repo.ReplaceBackfillMappings(context.Background(), tx, "svc-2", "rev-1", []rules.CompiledBackfillMapping{
			{ObjectResourceType: "generic-asset", RoleTypeSlug: "admin", Relation: "can_delete"},
		})
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, pgUniqueViolation, pgErr.Code)
		require.NoError(t, pool.ExpectationsWereMet())
	})
}
