//go:build integration

package migrations_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/testutil"
	"github.com/canonical/authorization-service/migrations"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestMigrations_AddRuleMatchColumns(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pgCtr, dsn, _, err := suite.StartPostgres(ctx)
	require.NoError(t, err)
	defer testutil.StopContainer(ctx, pgCtr)

	db, err := sql.Open("pgx/v5", dsn)
	require.NoError(t, err)
	defer db.Close()
	require.NoError(t, db.PingContext(ctx))

	goose.SetBaseFS(migrations.EmbedMigrations)
	require.NoError(t, goose.SetDialect("postgres"))
	require.NoError(t, goose.UpToContext(ctx, db, ".", 5, goose.WithNoColor(true)))

	_, err = db.ExecContext(ctx, `
		INSERT INTO federated_service (id, slug, description, tenant)
		VALUES ('00000000-0000-0000-0000-000000000001', 'legacy', 'Legacy service', NULL)
	`)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		INSERT INTO authorization_rule (id, revision, service_id, method, segment_count, static_prefix, path_regex, priority)
		VALUES ('00000000-0000-0000-0000-000000000002', '1.0.0', '00000000-0000-0000-0000-000000000001', 'GET', 2, '/legacy', '^/legacy$', 100)
	`)
	require.NoError(t, err)

	require.NoError(t, goose.UpContext(ctx, db, ".", goose.WithNoColor(true)))

	var description string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT description FROM federated_service WHERE slug = 'legacy'`).Scan(&description))
	assert.Equal(t, "Legacy service", description)

	var match string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT match FROM authorization_rule WHERE id = '00000000-0000-0000-0000-000000000002'`).Scan(&match))
	assert.Equal(t, "", match)
}

// TestMigrations_Lifecycle verifies the full Up -> Down -> Up migration lifecycle
// on a clean PostgreSQL database, ensuring schema reversibility and idempotency.
func TestMigrations_Lifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	pgCtr, dsn, _, err := suite.StartPostgres(ctx)
	require.NoError(t, err, "failed to start Postgres container")
	defer testutil.StopContainer(ctx, pgCtr)

	db, err := sql.Open("pgx/v5", dsn)
	require.NoError(t, err)
	defer db.Close()

	require.NoError(t, db.PingContext(ctx))

	goose.SetBaseFS(migrations.EmbedMigrations)
	require.NoError(t, goose.SetDialect("postgres"))

	expectedTables := []string{
		"federated_service",
		"authorization_rule",
		"authorization_rule_tuple",
		"permission_update_work",
		"authorization_tuples",
		"roles",
		"user_roles",
		"group_roles",
		"role_types",
		"role_role_types",
		"role_type_mappings",
		"authorization_resources",
	}
	expectedEnums := []string{"http_method", "permission_update_status"}

	assertTableExists := func(table string, want bool) {
		t.Helper()
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT FROM information_schema.tables
				WHERE table_schema = 'public' AND table_name = $1
			)
		`, table).Scan(&exists))
		assert.Equal(t, want, exists, "table %s existence", table)
	}
	assertColumnExists := func(table, column string, want bool) {
		t.Helper()
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM information_schema.columns
				WHERE table_name = $1 AND column_name = $2
			)
		`, table, column).Scan(&exists))
		assert.Equal(t, want, exists, "%s.%s existence", table, column)
	}
	assertIndexExists := func(index string, want bool) {
		t.Helper()
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_indexes WHERE indexname = $1)
		`, index).Scan(&exists))
		assert.Equal(t, want, exists, "index %s existence", index)
	}

	// Phase 1: migrate up to latest.
	t.Log("Phase 1: Running goose UpContext to latest version...")
	require.NoError(t, goose.UpContext(ctx, db, ".", goose.WithNoColor(true)))

	for _, tbl := range expectedTables {
		assertTableExists(tbl, true)
	}
	for _, enumName := range expectedEnums {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_type WHERE typname = $1)`, enumName).Scan(&exists))
		assert.True(t, exists, "enum type %s should exist after goose Up", enumName)
	}

	assertColumnExists("permission_update_work", "request_hash", true)
	assertColumnExists("permission_update_work", "cleanup_role_id", true)
	assertIndexExists("idx_authorization_tuples_subject_userset", false)
	for _, idx := range []string{
		"idx_roles_tenant_seq",
		"uq_roles_tenant_name_active",
		"idx_authz_tuples_subject_seq",
		"idx_authz_tuples_subject_type_seq",
		"idx_authz_tuples_object_seq",
		"idx_authz_tuples_subject_natural",
		"idx_authz_tuples_object_natural",
		"idx_authorization_resources_service_seq",
		"idx_authorization_resources_service_only_seq",
	} {
		assertIndexExists(idx, true)
	}
	for _, col := range []string{"subject_type", "subject_id", "object_type", "object_id", "tenant", "seq_id"} {
		assertColumnExists("authorization_tuples", col, true)
	}
	var chkExists bool
	require.NoError(t, db.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM pg_constraint WHERE conname = 'chk_authorization_tuples_colon_delimited'
		)
	`).Scan(&chkExists))
	assert.True(t, chkExists)

	var builtinSlugs []string
	rows, err := db.QueryContext(ctx, `SELECT slug FROM role_types WHERE is_builtin = true ORDER BY slug`)
	require.NoError(t, err)
	for rows.Next() {
		var slug string
		require.NoError(t, rows.Scan(&slug))
		builtinSlugs = append(builtinSlugs, slug)
	}
	require.NoError(t, rows.Err())
	require.NoError(t, rows.Close())
	assert.Equal(t, permissions.BuiltinRoleTypes, builtinSlugs)

	assertColumnExists("roles", "is_system", true)
	assertColumnExists("authorization_rule", "match", true)

	// Phase 2a: revert 00004..00006.
	t.Log("Phase 2a: Running goose DownToContext to version 3...")
	require.NoError(t, goose.DownToContext(ctx, db, ".", 3, goose.WithNoColor(true)))
	for _, tbl := range []string{"roles", "user_roles", "group_roles"} {
		assertTableExists(tbl, false)
	}
	assertColumnExists("permission_update_work", "request_hash", false)
	assertColumnExists("permission_update_work", "cleanup_role_id", false)
	assertIndexExists("idx_authorization_tuples_subject_userset", true)
	for _, idx := range []string{
		"idx_authz_tuples_subject_seq",
		"idx_authz_tuples_subject_type_seq",
		"idx_authz_tuples_object_seq",
		"idx_authz_tuples_subject_natural",
		"idx_authz_tuples_object_natural",
	} {
		assertIndexExists(idx, false)
	}
	for _, col := range []string{"subject_type", "subject_id", "object_type", "object_id", "tenant", "seq_id"} {
		assertColumnExists("authorization_tuples", col, false)
	}
	// Phase 2b: revert all migrations.
	t.Log("Phase 2b: Running goose DownToContext to version 0...")
	require.NoError(t, goose.DownToContext(ctx, db, ".", 0, goose.WithNoColor(true)))
	for _, tbl := range expectedTables {
		assertTableExists(tbl, false)
	}
	for _, enumName := range expectedEnums {
		var exists bool
		require.NoError(t, db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_type WHERE typname = $1)`, enumName).Scan(&exists))
		assert.False(t, exists, "enum type %s should NOT exist after goose Down to 0", enumName)
	}

	// Phase 3: re-migrate up to latest.
	t.Log("Phase 3: Re-running goose UpContext to latest version...")
	require.NoError(t, goose.UpContext(ctx, db, ".", goose.WithNoColor(true)))

	_, err = db.ExecContext(ctx, `
		INSERT INTO federated_service (id, slug, description, tenant)
		VALUES ('00000000-0000-0000-0000-000000000001', 'test-service', 'Test Description', 'Canonical')
	`)
	require.NoError(t, err, "insert into federated_service failed after Re-Up")

	var reUpRoleTypeCount int
	err = db.QueryRowContext(ctx, `SELECT count(*) FROM role_types WHERE is_builtin = true`).Scan(&reUpRoleTypeCount)
	require.NoError(t, err)
	assert.Equal(t, 3, reUpRoleTypeCount, "built-in role_types should be seeded after Re-Up")
}
