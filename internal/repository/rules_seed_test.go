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
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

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

func TestPostgresRuleRepository_LockFederatedService(t *testing.T) {
	mockDB, pool := setupMocks(t)
	mockDB.EXPECT().Begin(gomock.Any()).DoAndReturn(func(ctx context.Context) (pgx.Tx, error) {
		return pool.Begin(ctx)
	})
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectQuery(`SELECT id FROM federated_service WHERE id = \$1 FOR UPDATE`).
		WithArgs("svc-1").
		WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("svc-1"))
	pool.ExpectRollback()

	tx, err := mockDB.Begin(context.Background())
	require.NoError(t, err)

	err = repo.LockFederatedService(context.Background(), tx, "svc-1")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback(context.Background()))
	assert.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_ReplaceServiceRules_InsertsMatch(t *testing.T) {
	mockDB, pool := setupMocks(t)
	mockDB.EXPECT().Begin(gomock.Any()).DoAndReturn(func(ctx context.Context) (pgx.Tx, error) {
		return pool.Begin(ctx)
	})
	repo := NewPostgresRuleRepository(mockDB, nil)

	pool.ExpectBegin()
	pool.ExpectExec(`DELETE FROM authorization_rule_tuple`).WithArgs("svc-1").WillReturnResult(pgxmock.NewResult("DELETE", 0))
	pool.ExpectExec(`DELETE FROM authorization_rule`).WithArgs("svc-1").WillReturnResult(pgxmock.NewResult("DELETE", 0))
	pool.ExpectExec(`INSERT INTO authorization_rule`).
		WithArgs(pgxmock.AnyArg(), "1.0.0", "svc-1", "GET", "/api/v1/items/{id}", 4, "/api/v1/items/", `^/api/v1/items/(?P<id>[^/]+)$`, 100).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	pool.ExpectExec(`INSERT INTO authorization_rule_tuple`).
		WithArgs(pgxmock.AnyArg(), pgxmock.AnyArg(), "user", "viewer", "item", "{id}").
		WillReturnResult(pgxmock.NewResult("INSERT", 1))
	pool.ExpectCommit()

	tx, err := mockDB.Begin(context.Background())
	require.NoError(t, err)

	err = repo.ReplaceServiceRules(context.Background(), tx, "svc-1", "1.0.0", []rules.CompiledRuleWithTuples{
		{
			Method:       "GET",
			Match:        "/api/v1/items/{id}",
			SegmentCount: 4,
			StaticPrefix: "/api/v1/items/",
			PathRegex:    `^/api/v1/items/(?P<id>[^/]+)$`,
			Priority:     100,
			Tuples: []rules.CompiledRuleTuple{
				{UserResourceType: "user", Permission: "viewer", ObjectResourceType: "item", ObjectResourceId: "{id}"},
			},
		},
	})
	require.NoError(t, err)
	require.NoError(t, tx.Commit(context.Background()))
	assert.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_GetCurrentRules(t *testing.T) {
	mockDB, pool := setupMocks(t)
	mockDB.EXPECT().Begin(gomock.Any()).DoAndReturn(func(ctx context.Context) (pgx.Tx, error) {
		return pool.Begin(ctx)
	})
	repo := NewPostgresRuleRepository(mockDB, nil)

	cols := []string{"slug", "description", "id", "revision", "method", "match", "priority", "user_resource_type", "permission", "object_resource_type", "object_resource_id"}
	rows := pgxmock.NewRows(cols).
		AddRow("support", "Support rules", "r1", "2.0.0", "GET", "/support/api", 100, "user", "can_access", "support/feature", "kb")

	pool.ExpectBegin()
	pool.ExpectQuery(`FROM federated_service fs`).WithArgs("svc-1").WillReturnRows(rows)
	pool.ExpectRollback()

	tx, err := mockDB.Begin(context.Background())
	require.NoError(t, err)

	got, err := repo.GetCurrentRules(context.Background(), tx, "svc-1")
	require.NoError(t, err)
	assert.Equal(t, "support", got.Service)
	assert.Equal(t, "2.0.0", got.Revision)
	require.Len(t, got.Rules, 1)
	assert.Equal(t, "/support/api", got.Rules[0].Match)

	require.NoError(t, tx.Rollback(context.Background()))
	assert.NoError(t, pool.ExpectationsWereMet())
}

func TestPostgresRuleRepository_GetActiveRuleMetadata(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresRuleRepository(mockDB, nil)
	mockDB.EXPECT().Query(gomock.Any(), gomock.Any(), "support").DoAndReturn(func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
		return pool.Query(ctx, sql, args...)
	})

	cols := []string{"slug", "method", "match", "static_prefix", "segment_count"}
	rows := pgxmock.NewRows(cols).
		AddRow("hook-service", "GET", "/api/v0/authz/policies", "/api/v0/authz/policies", 4).
		AddRow("hook-service", "GET", "/api/v0/authz/roles", "/api/v0/authz/roles", 4)

	pool.ExpectQuery(`FROM authorization_rule ar`).WithArgs("support").WillReturnRows(rows)

	got, err := repo.GetActiveRuleMetadata(context.Background(), "support")
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, 0, got[0].RuleIndex)
	assert.Equal(t, 1, got[1].RuleIndex)
	assert.Equal(t, "hook-service", got[0].ServiceSlug)
}

func TestPostgresRuleRepository_GetServiceRulesBySlug(t *testing.T) {
	t.Run("returns stored rules", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)
		mockDB.EXPECT().Query(gomock.Any(), gomock.Any(), "support").DoAndReturn(func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
			return pool.Query(ctx, sql, args...)
		})

		cols := []string{"slug", "description", "id", "revision", "method", "match", "priority", "user_resource_type", "permission", "object_resource_type", "object_resource_id"}
		rows := pgxmock.NewRows(cols).
			AddRow("support", "Support rules", "r1", "2.0.0", "GET", "/support/api", 100, "user", "can_access", "support/feature", "kb")

		pool.ExpectQuery(`FROM federated_service fs`).WithArgs("support").WillReturnRows(rows)

		got, err := repo.GetServiceRulesBySlug(context.Background(), "support")
		require.NoError(t, err)
		assert.Equal(t, "support", got.Service)
		assert.Equal(t, "2.0.0", got.Revision)
		assert.Equal(t, "Support rules", got.Description)
		require.Len(t, got.Rules, 1)
		assert.Equal(t, "/support/api", got.Rules[0].Match)
		require.Len(t, got.Rules[0].Tuples, 1)
		assert.Equal(t, "can_access", got.Rules[0].Tuples[0].Permission)
	})

	t.Run("returns ErrServiceRulesNotFound when empty", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresRuleRepository(mockDB, nil)
		mockDB.EXPECT().Query(gomock.Any(), gomock.Any(), "missing").DoAndReturn(func(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
			return pool.Query(ctx, sql, args...)
		})

		cols := []string{"slug", "description", "id", "revision", "method", "match", "priority", "user_resource_type", "permission", "object_resource_type", "object_resource_id"}
		pool.ExpectQuery(`FROM federated_service fs`).WithArgs("missing").WillReturnRows(pgxmock.NewRows(cols))

		_, err := repo.GetServiceRulesBySlug(context.Background(), "missing")
		assert.ErrorIs(t, err, ErrServiceRulesNotFound)
	})
}
