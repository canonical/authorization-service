// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/canonical/authorization-service/internal/model/permissions"
)

func TestManagementRepository_UpsertAndGetRole(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	role := &permissions.Role{ID: "role-1", Tenant: "t-1", Name: "editor", Description: "d"}

	mockDB.EXPECT().
		Exec(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			assert.Contains(t, query, "NOT roles.is_system OR roles.name = EXCLUDED.name")
			pool.ExpectExec("INSERT INTO roles").
				WithArgs(role.ID, role.Tenant, role.Name, role.Description).
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			return pool.Exec(ctx, query, args...)
		})

	written, err := repo.UpsertRole(context.Background(), role)
	require.NoError(t, err)
	assert.True(t, written)
	require.NoError(t, pool.ExpectationsWereMet())
}

func TestManagementRepository_GetRole(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	now := time.Now()
	rows := pgxmock.NewRows([]string{"id", "seq_id", "tenant", "name", "description", "is_system", "role_types", "created_at", "updated_at", "deleted_at"}).
		AddRow("role-1", int64(7), "t-1", "editor", "d", true, []string{"editor"}, now, now, nil)

	mockDB.EXPECT().
		QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
			pool.ExpectQuery("SELECT r.id, r.seq_id, r.tenant, r.name, r.description, r.is_system").
				WithArgs("role-1", "t-1").
				WillReturnRows(rows)
			return pool.QueryRow(ctx, query, args...)
		})
	role, err := repo.GetRole(context.Background(), "t-1", "role-1")
	require.NoError(t, err)
	require.NotNil(t, role)
	assert.Equal(t, "role-1", role.ID)
	assert.Equal(t, int64(7), role.SeqID)
	assert.Equal(t, "editor", role.Name)
	assert.True(t, role.IsSystem)
	assert.Equal(t, []string{"editor"}, role.RoleTypes)
}

func TestManagementRepository_ListRoles_Keyset(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	now := time.Now()
	// Return pageSize+1 rows to trigger next cursor.
	rows := pgxmock.NewRows([]string{"id", "seq_id", "tenant", "name", "description", "is_system", "role_types", "created_at", "updated_at", "deleted_at"}).
		AddRow("r1", int64(11), "t-1", "a", "", false, []string{}, now, now, nil).
		AddRow("r2", int64(12), "t-1", "b", "", true, []string{"admin"}, now, now, nil).
		AddRow("r3", int64(13), "t-1", "c", "", false, []string{}, now, now, nil)

	mockDB.EXPECT().
		Query(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectQuery("SELECT r.id, r.seq_id, r.tenant, r.name, r.description, r.is_system").
				WithArgs("t-1", int64(0), 3).
				WillReturnRows(rows)
			return pool.Query(ctx, query, args...)
		})
	roles, next, err := repo.ListRoles(context.Background(), "t-1", 0, 2)
	require.NoError(t, err)
	require.Len(t, roles, 2)
	assert.Equal(t, int64(12), next)
	assert.False(t, roles[0].IsSystem)
	assert.True(t, roles[1].IsSystem)
	assert.Equal(t, []string{"admin"}, roles[1].RoleTypes)
}
func TestManagementRepository_ListRoleUsers(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	rows := pgxmock.NewRows([]string{"user_id", "seq_id"}).
		AddRow("u1", int64(11)).
		AddRow("u2", int64(12)).
		AddRow("u3", int64(13))

	mockDB.EXPECT().
		Query(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectQuery("SELECT ur.user_id, ur.seq_id").
				WithArgs("role-1", "t-1", int64(0), 3).
				WillReturnRows(rows)
			return pool.Query(ctx, query, args...)
		})

	userIDs, next, err := repo.ListRoleUsers(context.Background(), "t-1", "role-1", 0, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{"u1", "u2"}, userIDs)
	assert.Equal(t, int64(12), next)
}

func TestManagementRepository_SoftDeleteRole(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("UPDATE roles SET deleted_at.*is_system = false").
				WithArgs("role-1", "t-1").
				WillReturnRows(pgxmock.NewRows([]string{"seq_id"}).AddRow(int64(9)))
			pool.ExpectExec("INSERT INTO permission_update_work").
				WithArgs(
					pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
					pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
					pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(), pgxmock.AnyArg(),
					pgxmock.AnyArg(),
				).
				WillReturnResult(pgxmock.NewResult("INSERT", 1))
			pool.ExpectCommit()
			return pool.Begin(ctx)
		})

	opID, found, err := repo.SoftDeleteRole(context.Background(), "t-1", "role-1", func() (permissions.WorkRow, error) {
		return permissions.WorkRow{
			Service:        "authorization-service",
			MessageID:      "msg-1",
			IdempotencyKey: "t-1:key",
			Version:        "1",
			Payload:        []byte{1},
			Partition:      -1,
			Offset:         -1,
		}, nil
	})
	require.NoError(t, err)
	assert.True(t, found)
	assert.NotEmpty(t, opID)
}

func TestManagementRepository_SoftDeleteRole_RollsBackOnBuildWorkError(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	mockDB.EXPECT().
		Begin(gomock.Any()).
		DoAndReturn(func(ctx context.Context) (interface{}, error) {
			pool.ExpectBegin()
			pool.ExpectQuery("UPDATE roles SET deleted_at.*is_system = false").
				WithArgs("role-1", "t-1").
				WillReturnRows(pgxmock.NewRows([]string{"seq_id"}).AddRow(int64(9)))
			pool.ExpectRollback()
			return pool.Begin(ctx)
		})

	_, found, err := repo.SoftDeleteRole(context.Background(), "t-1", "role-1", func() (permissions.WorkRow, error) {
		return permissions.WorkRow{}, assert.AnError
	})
	require.ErrorIs(t, err, assert.AnError)
	assert.True(t, found)
	require.NoError(t, pool.ExpectationsWereMet())
}

func TestManagementRepository_ListUserPermissions_DirectOnly(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	rows := pgxmock.NewRows([]string{"seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id"}).
		AddRow(int64(21), "t-1", "user", "u1", nil, "can_edit", "svc-x/contract", "1")

	mockDB.EXPECT().
		Query(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			assert.NotContains(t, query, "created_at")
			// user direct query: tenant, subject filters, userset IS NULL, exclude role objects
			pool.ExpectQuery("FROM authorization_tuples").
				WithArgs("u1", "user", "t-1", int64(0), "role").
				WillReturnRows(rows)
			return pool.Query(ctx, query, args...)
		})

	grants, next, err := repo.ListUserPermissions(context.Background(), "t-1", "u1", PermissionFilter{PageSize: 2})
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, int64(0), next)
	assert.Equal(t, "can_edit", grants[0].Relation)
	assert.Equal(t, "svc-x/contract", grants[0].ObjectType)
	assert.Equal(t, "1", grants[0].ObjectID)
}

func TestManagementRepository_ListGroupPermissions_DirectOnly(t *testing.T) {
	mockDB, pool := setupMocks(t)
	repo := NewPostgresManagementRepository(mockDB, nil)

	rows := pgxmock.NewRows([]string{"seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id"}).
		AddRow(int64(31), "t-1", "group", "g1", "member", "can_delete", "tenant", "300")

	mockDB.EXPECT().
		Query(gomock.Any(), gomock.Any(), gomock.Any()).
		DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
			pool.ExpectQuery("FROM authorization_tuples").
				WithArgs("g1", "group", "t-1", int64(0), "member", "role").
				WillReturnRows(rows)
			return pool.Query(ctx, query, args...)
		})

	grants, _, err := repo.ListGroupPermissions(context.Background(), "t-1", "g1", PermissionFilter{PageSize: 2})
	require.NoError(t, err)
	require.Len(t, grants, 1)
	assert.Equal(t, "can_delete", grants[0].Relation)
}

func TestManagementRepository_UpsertAndGetRole_EdgeCases(t *testing.T) {
	t.Run("UpsertRole maps unique violation to ErrAlreadyExists", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		role := &permissions.Role{ID: "role-1", Tenant: "t-1", Name: "dup"}
		mockDB.EXPECT().
			Exec(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectExec("INSERT INTO roles").
					WithArgs(role.ID, role.Tenant, role.Name, role.Description).
					WillReturnError(&pgconn.PgError{Code: pgUniqueViolation})
				return pool.Exec(ctx, query, args...)
			})
		written, err := repo.UpsertRole(context.Background(), role)
		require.ErrorIs(t, err, ErrAlreadyExists)
		assert.False(t, written)
	})

	t.Run("UpsertRole returns written false on zero rows affected", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		role := &permissions.Role{ID: "role-1", Tenant: "t-2", Name: "editors"}
		mockDB.EXPECT().
			Exec(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectExec("INSERT INTO roles").
					WithArgs(role.ID, role.Tenant, role.Name, role.Description).
					WillReturnResult(pgxmock.NewResult("INSERT", 0))
				return pool.Exec(ctx, query, args...)
			})
		written, err := repo.UpsertRole(context.Background(), role)
		require.NoError(t, err)
		assert.False(t, written)
	})

	t.Run("GetRole and SoftDeleteRole handle pgx.ErrNoRows", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		mockDB.EXPECT().
			QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
				pool.ExpectQuery("FROM roles").
					WithArgs("missing", "t-1").
					WillReturnError(pgx.ErrNoRows)
				return pool.QueryRow(ctx, query, args...)
			})
		role, err := repo.GetRole(context.Background(), "t-1", "missing")
		require.NoError(t, err)
		assert.Nil(t, role)

		mockDB.EXPECT().
			Begin(gomock.Any()).
			DoAndReturn(func(ctx context.Context) (interface{}, error) {
				pool.ExpectBegin()
				pool.ExpectQuery("UPDATE roles SET deleted_at").
					WithArgs("missing", "t-1").
					WillReturnError(pgx.ErrNoRows)
				pool.ExpectRollback()
				return pool.Begin(ctx)
			})
		opID, found, err := repo.SoftDeleteRole(context.Background(), "t-1", "missing", func() (permissions.WorkRow, error) {
			return permissions.WorkRow{}, errors.New("should not be called")
		})
		require.NoError(t, err)
		assert.False(t, found)
		assert.Empty(t, opID)
	})
}

func TestManagementRepository_ListRolesAndFilters(t *testing.T) {
	t.Run("ListRolePermissions with resource_type, resource_id, and expanded relations", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		rows := pgxmock.NewRows([]string{"seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id"}).
			AddRow(int64(41), "t-1", "role", "r1", "assignee", "can_delete", "generic-asset", "doc-1")
		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				assert.Contains(t, query, "object_type =")
				assert.Contains(t, query, "object_id =")
				assert.Contains(t, query, "relation IN")
				pool.ExpectQuery("FROM authorization_tuples").
					WithArgs("r1", "role", "t-1", int64(5), "assignee", "generic-asset", "doc-1", "can_delete", "can_edit").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})
		grants, next, err := repo.ListRolePermissions(context.Background(), "t-1", "r1", PermissionFilter{
			ResourceType: "generic-asset",
			ResourceID:   "doc-1",
			Relations:    []string{"can_delete", "can_edit"},
			After:        5,
			PageSize:     10,
		})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		assert.Equal(t, int64(0), next)
		assert.Equal(t, "can_delete", grants[0].Relation)
	})

	t.Run("ListUserPermissions with exact=true and permission_type", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		rows := pgxmock.NewRows([]string{"seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id"}).
			AddRow(int64(51), "t-1", "user", "u1", nil, "can_view", "generic-asset", "doc-1")
		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM authorization_tuples").
					WithArgs("u1", "user", "t-1", int64(0), "role", "can_view").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})
		grants, _, err := repo.ListUserPermissions(context.Background(), "t-1", "u1", PermissionFilter{
			PermissionType: "can_view",
			Exact:          true,
			PageSize:       10,
		})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		assert.Equal(t, "can_view", grants[0].Relation)
	})

	t.Run("ListUserPermissions pairs object_type and relation via TypeRelations", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)
		rows := pgxmock.NewRows([]string{"seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id"}).
			AddRow(int64(61), "t-1", "user", "u1", nil, "approve", "doc-a", "1")
		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				assert.Contains(t, query, "(object_type =")
				assert.Contains(t, query, "OR")
				pool.ExpectQuery("FROM authorization_tuples").
					WithArgs("u1", "user", "t-1", int64(0), "role", "doc-a", "approve", "can_edit", "doc-b", "can_edit").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})
		grants, _, err := repo.ListUserPermissions(context.Background(), "t-1", "u1", PermissionFilter{
			TypeRelations: []permissions.TypeRelations{
				{ResourceType: "doc-a", Relations: []string{"approve", "can_edit"}},
				{ResourceType: "doc-b", Relations: []string{"can_edit"}},
			},
			PageSize: 10,
		})
		require.NoError(t, err)
		require.Len(t, grants, 1)
		assert.Equal(t, "doc-a", grants[0].ObjectType)
		assert.Equal(t, "approve", grants[0].Relation)
	})
}

func TestManagementRepository_ListUserRoles_And_ListGroupRoles(t *testing.T) {
	t.Run("ListUserRoles", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		now := time.Now()
		rows := pgxmock.NewRows([]string{"id", "seq_id", "tenant", "name", "description", "is_system", "role_types", "created_at", "updated_at", "deleted_at", "ur_seq_id"}).
			AddRow("r1", int64(1), "t-1", "admin", "", true, []string{"admin"}, now, now, nil, int64(10))

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM user_roles ur").
					WithArgs("u1", "t-1", int64(0), 51).
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		roles, next, err := repo.ListUserRoles(context.Background(), "t-1", "u1", 0, 50)
		require.NoError(t, err)
		assert.Equal(t, int64(0), next)
		require.Len(t, roles, 1)
		assert.True(t, roles[0].IsSystem)
		assert.Equal(t, []string{"admin"}, roles[0].RoleTypes)
	})

	t.Run("ListRoleGroups", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		g1 := "11111111-1111-4111-8111-111111111111"
		g2 := "22222222-2222-4222-8222-222222222222"
		rows := pgxmock.NewRows([]string{"group_id", "seq_id"}).
			AddRow(g1, int64(15)).
			AddRow(g2, int64(18))

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM group_roles gr").
					WithArgs("r1", "t-1", int64(5), 2).
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		groupIDs, next, err := repo.ListRoleGroups(context.Background(), "t-1", "r1", 5, 1)
		require.NoError(t, err)
		assert.Equal(t, int64(15), next)
		assert.Equal(t, []string{g1}, groupIDs)
	})

	t.Run("ListGroupRoles", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		now := time.Now()
		rows := pgxmock.NewRows([]string{"id", "seq_id", "tenant", "name", "description", "is_system", "role_types", "created_at", "updated_at", "deleted_at", "gr_seq_id"}).
			AddRow("r2", int64(2), "t-1", "viewer", "", true, []string{"viewer"}, now, now, nil, int64(20))

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM group_roles gr").
					WithArgs("g1", "t-1", int64(0), 51).
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		roles, next, err := repo.ListGroupRoles(context.Background(), "t-1", "g1", 0, 50)
		require.NoError(t, err)
		assert.Equal(t, int64(0), next)
		require.Len(t, roles, 1)
		assert.True(t, roles[0].IsSystem)
		assert.Equal(t, []string{"viewer"}, roles[0].RoleTypes)
	})
}

func TestManagementRepository_EnsureSystemRoles(t *testing.T) {
	t.Run("fast-path skips write transaction when all 3 exist", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		mockDB.EXPECT().
			QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
				pool.ExpectQuery("SELECT count\\(DISTINCT rt.slug\\)").
					WithArgs("t-1", permissions.BuiltinRoleTypes).
					WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(3))
				return pool.QueryRow(ctx, query, args...)
			})

		require.NoError(t, repo.EnsureSystemRoles(context.Background(), "t-1"))
		require.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("creates missing system roles and role_role_types links", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		mockDB.EXPECT().
			QueryRow(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) interface{} {
				assert.Contains(t, query, "r.is_system = true")
				pool.ExpectQuery("SELECT count\\(DISTINCT rt.slug\\)").
					WithArgs("t-1", permissions.BuiltinRoleTypes).
					WillReturnRows(pgxmock.NewRows([]string{"count"}).AddRow(1))
				return pool.QueryRow(ctx, query, args...)
			})

		mockDB.EXPECT().
			Begin(gomock.Any()).
			DoAndReturn(func(ctx context.Context) (interface{}, error) {
				pool.ExpectBegin()
				pool.ExpectExec("INSERT INTO roles").
					WithArgs("t-1", pgxmock.AnyArg(), permissions.BuiltinRoleTypes).
					WillReturnResult(pgxmock.NewResult("INSERT", 2))
				pool.ExpectExec("INSERT INTO role_role_types.*r\\.is_system = true").
					WithArgs("t-1", permissions.BuiltinRoleTypes).
					WillReturnResult(pgxmock.NewResult("INSERT", 2))
				pool.ExpectCommit()
				return pool.Begin(ctx)
			})

		require.NoError(t, repo.EnsureSystemRoles(context.Background(), "t-1"))
		require.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestManagementRepository_ListAndGetRoleType(t *testing.T) {
	t.Run("ListRoleTypes groups rules by role type and object type", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		rows := pgxmock.NewRows([]string{"id", "slug", "service", "description", "is_builtin", "object_resource_type", "relation"}).
			AddRow("rt-1", "admin", "", "Full admin", true, "svc-x/contract", "can_delete").
			AddRow("rt-1", "admin", "", "Full admin", true, "svc-x/contract", "can_edit").
			AddRow("rt-2", "viewer", "", "Read only", true, "", "")

		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM role_types rt").
					WithArgs("svc-x", "").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		list, err := repo.ListRoleTypes(context.Background(), "svc-x", "")
		require.NoError(t, err)
		require.Len(t, list, 2)
		assert.Equal(t, "admin", list[0].Slug)
		assert.True(t, list[0].IsBuiltin)
		require.Len(t, list[0].Rules, 1)
		assert.Equal(t, "svc-x/contract", list[0].Rules[0].ObjectResourceType)
		assert.Equal(t, []string{"can_delete", "can_edit"}, list[0].Rules[0].Relations)
		assert.Empty(t, list[1].Rules)
	})

	t.Run("GetRoleType returns nil when missing", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		rows := pgxmock.NewRows([]string{"id", "slug", "service", "description", "is_builtin", "object_resource_type", "relation"})
		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM role_types rt").
					WithArgs("missing").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		rt, err := repo.GetRoleType(context.Background(), "missing")
		require.NoError(t, err)
		assert.Nil(t, rt)
	})

	t.Run("GetRoleType returns populated role type", func(t *testing.T) {
		mockDB, pool := setupMocks(t)
		repo := NewPostgresManagementRepository(mockDB, nil)

		rows := pgxmock.NewRows([]string{"id", "slug", "service", "description", "is_builtin", "object_resource_type", "relation"}).
			AddRow("rt-1", "editor", "", "Editor", true, "svc-x/contract", "can_edit")
		mockDB.EXPECT().
			Query(gomock.Any(), gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, query string, args ...interface{}) (interface{}, error) {
				pool.ExpectQuery("FROM role_types rt").
					WithArgs("editor").
					WillReturnRows(rows)
				return pool.Query(ctx, query, args...)
			})

		rt, err := repo.GetRoleType(context.Background(), "editor")
		require.NoError(t, err)
		require.NotNil(t, rt)
		assert.Equal(t, "editor", rt.Slug)
		require.Len(t, rt.Rules, 1)
		assert.Equal(t, []string{"can_edit"}, rt.Rules[0].Relations)
	})
}
