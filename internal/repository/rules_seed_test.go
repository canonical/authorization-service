// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

type uuidV7Matcher struct {
	t        *testing.T
	captured *string
}

func (m uuidV7Matcher) Match(v any) bool {
	s, ok := v.(string)
	if !ok {
		return false
	}
	parsed, err := uuid.Parse(s)
	if err != nil {
		return false
	}
	if parsed.Version() != 7 {
		return false
	}
	if m.captured != nil {
		*m.captured = s
	}
	return true
}

func beginMockTx(t *testing.T) (pgxmock.PgxPoolIface, pgx.Tx) {
	t.Helper()
	pool, err := pgxmock.NewPool()
	require.NoError(t, err)
	t.Cleanup(func() { pool.Close() })

	pool.ExpectBegin()
	tx, err := pool.Begin(context.Background())
	require.NoError(t, err)
	return pool, tx
}

func TestGetCurrentRevision(t *testing.T) {
	ctx := context.Background()

	t.Run("revision found observes success", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		pool.ExpectQuery("SELECT revision FROM authorization_rule WHERE service_id = \\$1 LIMIT 1").
			WithArgs("svc-1").
			WillReturnRows(pgxmock.NewRows([]string{"revision"}).AddRow("2026.07.24.1"))

		rev, found, err := repo.GetCurrentRevision(ctx, tx, "svc-1")
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, "2026.07.24.1", rev)
		assertObserveQuery(t, metrics, "get_current_revision", false)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("no rows miss observes success with nil error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		pool.ExpectQuery("SELECT revision FROM authorization_rule WHERE service_id = \\$1 LIMIT 1").
			WithArgs("svc-1").
			WillReturnError(pgx.ErrNoRows)

		rev, found, err := repo.GetCurrentRevision(ctx, tx, "svc-1")
		require.NoError(t, err)
		assert.False(t, found)
		assert.Empty(t, rev)
		assertObserveQuery(t, metrics, "get_current_revision", false)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("query error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("db failure")
		pool.ExpectQuery("SELECT revision FROM authorization_rule WHERE service_id = \\$1 LIMIT 1").
			WithArgs("svc-1").
			WillReturnError(dbErr)

		rev, found, err := repo.GetCurrentRevision(ctx, tx, "svc-1")
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assert.False(t, found)
		assert.Empty(t, rev)
		assertObserveQuery(t, metrics, "get_current_revision", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestUpsertFederatedService(t *testing.T) {
	ctx := context.Background()

	t.Run("upserts with UUIDv7 and observes success", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		var generatedID string
		pool.ExpectQuery("INSERT INTO federated_service").
			WithArgs(uuidV7Matcher{t: t, captured: &generatedID}, "dummy", "Dummy service").
			WillReturnRows(pgxmock.NewRows([]string{"id"}).AddRow("returned-svc-id"))

		id, err := repo.UpsertFederatedService(ctx, tx, "dummy", "Dummy service")
		require.NoError(t, err)
		assert.Equal(t, "returned-svc-id", id)
		parsed, err := uuid.Parse(generatedID)
		require.NoError(t, err)
		assert.Equal(t, uuid.Version(7), parsed.Version())
		assertObserveQuery(t, metrics, "upsert_federated_service", false)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("query error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("upsert failure")
		pool.ExpectQuery("INSERT INTO federated_service").
			WithArgs(uuidV7Matcher{t: t}, "dummy", "Dummy service").
			WillReturnError(dbErr)

		id, err := repo.UpsertFederatedService(ctx, tx, "dummy", "Dummy service")
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assert.Empty(t, id)
		assertObserveQuery(t, metrics, "upsert_federated_service", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestReplaceServiceRules(t *testing.T) {
	ctx := context.Background()
	compiled := []rules.CompiledRuleWithTuples{
		{
			Method:       "GET",
			SegmentCount: 4,
			StaticPrefix: "/api/v1/groups/",
			PathRegex:    `^/api/v1/groups/(?P<groupId>[^/]+)$`,
			Priority:     10,
			Tuples: []rules.CompiledRuleTuple{
				{
					UserResourceType:   "user",
					Permission:         "view",
					ObjectResourceType: "group",
					ObjectResourceId:   "{groupId}",
				},
			},
		},
	}

	t.Run("replaces rules with UUIDv7 identifiers and observes success", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		var capturedRuleID, capturedTupleID string

		pool.ExpectExec("DELETE FROM authorization_rule_tuple").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))

		pool.ExpectExec("DELETE FROM authorization_rule WHERE service_id = \\$1").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))

		pool.ExpectExec("INSERT INTO authorization_rule").
			WithArgs(
				uuidV7Matcher{t: t, captured: &capturedRuleID},
				"rev-2",
				"svc-1",
				"GET",
				4,
				"/api/v1/groups/",
				`^/api/v1/groups/(?P<groupId>[^/]+)$`,
				10,
			).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		pool.ExpectExec("INSERT INTO authorization_rule_tuple").
			WithArgs(
				uuidV7Matcher{t: t, captured: &capturedTupleID},
				uuidV7Matcher{t: t},
				"user",
				"view",
				"group",
				"{groupId}",
			).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		err := repo.ReplaceServiceRules(ctx, tx, "svc-1", "rev-2", compiled)
		require.NoError(t, err)

		parsedRule, err := uuid.Parse(capturedRuleID)
		require.NoError(t, err)
		assert.Equal(t, uuid.Version(7), parsedRule.Version())

		parsedTuple, err := uuid.Parse(capturedTupleID)
		require.NoError(t, err)
		assert.Equal(t, uuid.Version(7), parsedTuple.Version())

		assertObserveQuery(t, metrics, "replace_service_rules", false)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("delete tuples error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("delete tuples failed")
		pool.ExpectExec("DELETE FROM authorization_rule_tuple").
			WithArgs("svc-1").
			WillReturnError(dbErr)

		err := repo.ReplaceServiceRules(ctx, tx, "svc-1", "rev-2", compiled)
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assertObserveQuery(t, metrics, "replace_service_rules", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("delete rules error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("delete rules failed")
		pool.ExpectExec("DELETE FROM authorization_rule_tuple").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))
		pool.ExpectExec("DELETE FROM authorization_rule WHERE service_id = \\$1").
			WithArgs("svc-1").
			WillReturnError(dbErr)

		err := repo.ReplaceServiceRules(ctx, tx, "svc-1", "rev-2", compiled)
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assertObserveQuery(t, metrics, "replace_service_rules", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("insert rule error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("insert rule failed")
		pool.ExpectExec("DELETE FROM authorization_rule_tuple").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))
		pool.ExpectExec("DELETE FROM authorization_rule WHERE service_id = \\$1").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))
		pool.ExpectExec("INSERT INTO authorization_rule").
			WithArgs(
				uuidV7Matcher{t: t},
				"rev-2",
				"svc-1",
				"GET",
				4,
				"/api/v1/groups/",
				`^/api/v1/groups/(?P<groupId>[^/]+)$`,
				10,
			).
			WillReturnError(dbErr)

		err := repo.ReplaceServiceRules(ctx, tx, "svc-1", "rev-2", compiled)
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assertObserveQuery(t, metrics, "replace_service_rules", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("insert tuple error observes error", func(t *testing.T) {
		pool, tx := beginMockTx(t)
		metrics := &fakeQueryMetrics{}
		repo := NewPostgresRuleRepository(nil, metrics)

		dbErr := errors.New("insert tuple failed")
		pool.ExpectExec("DELETE FROM authorization_rule_tuple").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))
		pool.ExpectExec("DELETE FROM authorization_rule WHERE service_id = \\$1").
			WithArgs("svc-1").
			WillReturnResult(pgxmock.NewResult("DELETE", 1))
		pool.ExpectExec("INSERT INTO authorization_rule").
			WithArgs(
				uuidV7Matcher{t: t},
				"rev-2",
				"svc-1",
				"GET",
				4,
				"/api/v1/groups/",
				`^/api/v1/groups/(?P<groupId>[^/]+)$`,
				10,
			).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))
		pool.ExpectExec("INSERT INTO authorization_rule_tuple").
			WithArgs(
				uuidV7Matcher{t: t},
				uuidV7Matcher{t: t},
				"user",
				"view",
				"group",
				"{groupId}",
			).
			WillReturnError(dbErr)

		err := repo.ReplaceServiceRules(ctx, tx, "svc-1", "rev-2", compiled)
		require.Error(t, err)
		require.ErrorIs(t, err, dbErr)
		assertObserveQuery(t, metrics, "replace_service_rules", true)
		assert.NoError(t, pool.ExpectationsWereMet())
	})
}
