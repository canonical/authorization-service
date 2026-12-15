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

func TestPostgresRuleRepository_DeleteAndInsertBackfillMappings(t *testing.T) {
	t.Run("delete clears existing mappings", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectExec("DELETE FROM role_type_mappings WHERE service_id = \\$1").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 2))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		require.NoError(t, repo.DeleteBackfillMappings(context.Background(), tx, "svc-1"))
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("insert writes all mappings", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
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
		require.NoError(t, repo.InsertBackfillMappings(context.Background(), tx, "svc-1", "rev-2", mappings))
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("insert rejects unknown role_type slug", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectExec("INSERT INTO role_type_mappings").
			WithArgs(pgxmock.AnyArg(), "svc-1", "rev-2", "svc-x/contract", "can_view", "unknown").
			WillReturnResult(pgxmock.NewResult("INSERT", 0))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		err = repo.InsertBackfillMappings(context.Background(), tx, "svc-1", "rev-2", []rules.CompiledBackfillMapping{
			{ObjectResourceType: "svc-x/contract", RoleTypeSlug: "unknown", Relation: "can_view"},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "role_type slug \"unknown\" not found")
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("insert surfaces unique constraint violation", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectExec("INSERT INTO role_type_mappings").
			WithArgs(pgxmock.AnyArg(), "svc-2", "rev-1", "generic-asset", "can_delete", "admin").
			WillReturnError(&pgconn.PgError{
				Code:           pgUniqueViolation,
				ConstraintName: "uq_role_type_mappings_owner_rule",
			})

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)

		err = repo.InsertBackfillMappings(context.Background(), tx, "svc-2", "rev-1", []rules.CompiledBackfillMapping{
			{ObjectResourceType: "generic-asset", RoleTypeSlug: "admin", Relation: "can_delete"},
		})
		require.Error(t, err)
		var pgErr *pgconn.PgError
		require.True(t, errors.As(err, &pgErr))
		require.Equal(t, pgUniqueViolation, pgErr.Code)
		require.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestPostgresRuleRepository_PruneAndVerifyBackfillOwnership(t *testing.T) {
	t.Run("prunes removed services", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectExec("DELETE FROM role_type_mappings WHERE NOT \\(service_id = ANY\\(\\$1\\)\\)").
			WithArgs([]string{"svc-1", "svc-2"}).
			WillReturnResult(pgxmock.NewResult("DELETE", 2))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)
		require.NoError(t, repo.PruneBackfillMappingsExcept(context.Background(), tx, []string{"svc-1", "svc-2"}))
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("verify ownership reports conflicting services", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)

		pool.ExpectBegin()
		pool.ExpectQuery("HAVING count\\(DISTINCT rtm\\.service_id\\) > 1").
			WillReturnRows(pgxmock.NewRows([]string{"object_resource_type", "owners"}).
				AddRow("generic-asset", []string{"svc-a", "svc-b"}))

		tx, err := pool.Begin(context.Background())
		require.NoError(t, err)
		err = repo.VerifyBackfillOwnership(context.Background(), tx)
		require.Error(t, err)
		require.Contains(t, err.Error(), "generic-asset")
		require.Contains(t, err.Error(), "svc-a")
		require.NoError(t, pool.ExpectationsWereMet())
	})
}
