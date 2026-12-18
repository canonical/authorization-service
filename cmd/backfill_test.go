// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

type fakeBackfillRepo struct {
	records  []permissions.ResourceRecord
	listErr  error
	inserted []permissions.WorkRow
	seenKeys map[string]bool
	insertFn func(row permissions.WorkRow) error

	listCalls []struct {
		service    string
		tenant     string
		afterSeqID int64
		limit      int
	}
}

func (f *fakeBackfillRepo) ListResourcesForBackfill(_ context.Context, serviceSlug, tenant string, afterSeqID int64, limit int) ([]permissions.ResourceRecord, int64, error) {
	f.listCalls = append(f.listCalls, struct {
		service    string
		tenant     string
		afterSeqID int64
		limit      int
	}{service: serviceSlug, tenant: tenant, afterSeqID: afterSeqID, limit: limit})

	if f.listErr != nil {
		return nil, 0, f.listErr
	}

	var filtered []permissions.ResourceRecord
	for _, r := range f.records {
		if r.Service != serviceSlug {
			continue
		}
		if tenant != "" && r.Tenant != tenant {
			continue
		}
		if r.SeqID <= afterSeqID {
			continue
		}
		filtered = append(filtered, r)
	}

	if len(filtered) > limit {
		nextSeqID := filtered[limit-1].SeqID
		return filtered[:limit], nextSeqID, nil
	}
	return filtered, 0, nil
}

func (f *fakeBackfillRepo) Insert(_ context.Context, row permissions.WorkRow) error {
	if f.insertFn != nil {
		if err := f.insertFn(row); err != nil {
			return err
		}
	}
	if f.seenKeys == nil {
		f.seenKeys = make(map[string]bool)
	}
	k := row.Service + ":" + row.IdempotencyKey
	if f.seenKeys[k] {
		return repository.ErrDuplicate
	}
	f.seenKeys[k] = true
	f.inserted = append(f.inserted, row)
	return nil
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestEnqueueBackfill_StreamsBatchesAndGroupsByTenant(t *testing.T) {
	repo := &fakeBackfillRepo{
		records: []permissions.ResourceRecord{
			{SeqID: 1, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "1"},
			{SeqID: 2, Tenant: "t2", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "2"},
			{SeqID: 3, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "3"},
			{SeqID: 4, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "4"},
			{SeqID: 5, Tenant: "t1", Service: "other", ObjectType: "other/doc", ObjectID: "5"},
		},
	}

	fixedNow := func() time.Time { return time.Unix(1700000000, 0).UTC() }
	stats, err := enqueueBackfill(context.Background(), repo, backfillOptions{
		Service:   "svc-x",
		BatchSize: 2,
		Revision:  "7",
	}, discardLogger(), fixedNow)
	require.NoError(t, err)

	// Page 1 (limit 2): seq 1 (t1), seq 2 (t2) -> 2 envelopes
	// Page 2 (limit 2): seq 3 (t1), seq 4 (t1) -> 1 envelope
	assert.Equal(t, backfillStats{EnqueuedBatches: 3, SkippedBatches: 0, EnqueuedResources: 4}, stats)
	require.Len(t, repo.inserted, 3)

	var env0, env1, env2 messagesv1.PermissionUpdateEnvelope
	require.NoError(t, proto.Unmarshal(repo.inserted[0].Payload, &env0))
	require.NoError(t, proto.Unmarshal(repo.inserted[1].Payload, &env1))
	require.NoError(t, proto.Unmarshal(repo.inserted[2].Payload, &env2))

	assert.Equal(t, "svc-x", env0.GetService())
	assert.Equal(t, "t1", env0.GetTenant())
	assert.Equal(t, "backfill:svc-x:t1:svc-x/doc:7:1-1", env0.GetIdempotencyKey())
	require.Len(t, env0.GetResourceEvents(), 1)
	assert.Equal(t, messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, env0.GetResourceEvents()[0].GetOp())
	assert.Equal(t, "svc-x/doc:1", env0.GetResourceEvents()[0].GetObject())

	assert.Equal(t, "t2", env1.GetTenant())
	assert.Equal(t, "backfill:svc-x:t2:svc-x/doc:7:2-2", env1.GetIdempotencyKey())

	assert.Equal(t, "t1", env2.GetTenant())
	assert.Equal(t, "backfill:svc-x:t1:svc-x/doc:7:3-4", env2.GetIdempotencyKey())
	require.Len(t, env2.GetResourceEvents(), 2)
}

func TestEnqueueBackfill_GroupsByTenantAndObjectType(t *testing.T) {
	repo := &fakeBackfillRepo{
		records: []permissions.ResourceRecord{
			{SeqID: 1, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "1"},
			{SeqID: 2, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/invoice", ObjectID: "2"},
			{SeqID: 3, Tenant: "t1", Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "3"},
		},
	}

	stats, err := enqueueBackfill(context.Background(), repo, backfillOptions{
		Service:   "svc-x",
		BatchSize: 25,
		Revision:  "2",
	}, discardLogger(), time.Now)
	require.NoError(t, err)
	assert.Equal(t, backfillStats{EnqueuedBatches: 2, SkippedBatches: 0, EnqueuedResources: 3}, stats)
	require.Len(t, repo.inserted, 2)
	assert.Equal(t, "backfill:svc-x:t1:svc-x/doc:2:1-3", repo.inserted[0].IdempotencyKey)
	assert.Equal(t, "backfill:svc-x:t1:svc-x/invoice:2:2-2", repo.inserted[1].IdempotencyKey)
}

func TestEnqueueBackfill_IdempotentDuplicateSkipAndRevisionBump(t *testing.T) {
	repo := &fakeBackfillRepo{
		records: []permissions.ResourceRecord{
			{SeqID: 10, Tenant: "300", Service: "svc-x", ObjectType: "svc-x/ticket", ObjectID: "a"},
			{SeqID: 11, Tenant: "300", Service: "svc-x", ObjectType: "svc-x/ticket", ObjectID: "b"},
		},
	}

	opts := backfillOptions{Service: "svc-x", Tenant: "300", BatchSize: 25, Revision: "1"}
	stats1, err := enqueueBackfill(context.Background(), repo, opts, discardLogger(), time.Now)
	require.NoError(t, err)
	assert.Equal(t, backfillStats{EnqueuedBatches: 1, SkippedBatches: 0, EnqueuedResources: 2}, stats1)

	// Re-running with same revision skips duplicate cleanly.
	stats2, err := enqueueBackfill(context.Background(), repo, opts, discardLogger(), time.Now)
	require.NoError(t, err)
	assert.Equal(t, backfillStats{EnqueuedBatches: 0, SkippedBatches: 1, EnqueuedResources: 0}, stats2)
	assert.Len(t, repo.inserted, 1)

	// Running with --run-id appends the run ID and re-enqueues even at the same revision.
	optsWithRun := opts
	optsWithRun.RunID = "retry-1"
	statsRun, err := enqueueBackfill(context.Background(), repo, optsWithRun, discardLogger(), time.Now)
	require.NoError(t, err)
	assert.Equal(t, backfillStats{EnqueuedBatches: 1, SkippedBatches: 0, EnqueuedResources: 2}, statsRun)
	require.Len(t, repo.inserted, 2)
	assert.Equal(t, "backfill:svc-x:300:svc-x/ticket:1:10-11:retry-1", repo.inserted[1].IdempotencyKey)

	// Running after revision bump produces new idempotency key and enqueues again.
	opts.Revision = "2"
	stats3, err := enqueueBackfill(context.Background(), repo, opts, discardLogger(), time.Now)
	require.NoError(t, err)
	assert.Equal(t, backfillStats{EnqueuedBatches: 1, SkippedBatches: 0, EnqueuedResources: 2}, stats3)
	assert.Len(t, repo.inserted, 3)
}

func TestEnqueueBackfill_PropagatesErrors(t *testing.T) {
	t.Run("list error", func(t *testing.T) {
		repo := &fakeBackfillRepo{listErr: errors.New("db down")}
		_, err := enqueueBackfill(context.Background(), repo, backfillOptions{Service: "svc-x", BatchSize: 25}, discardLogger(), time.Now)
		require.Error(t, err)
	})

	t.Run("insert error", func(t *testing.T) {
		repo := &fakeBackfillRepo{
			records:  []permissions.ResourceRecord{{SeqID: 1, Service: "svc-x", ObjectType: "svc-x/doc", ObjectID: "1"}},
			insertFn: func(permissions.WorkRow) error { return errors.New("insert failed") },
		}
		_, err := enqueueBackfill(context.Background(), repo, backfillOptions{Service: "svc-x", BatchSize: 25}, discardLogger(), time.Now)
		require.Error(t, err)
	})
}

func TestBackfillCmd_FlagValidationAndRegistration(t *testing.T) {
	var found bool
	for _, c := range rootCmd.Commands() {
		if c.Name() == "backfill" {
			found = true
			break
		}
	}
	assert.True(t, found, "backfillCmd should be registered on rootCmd")

	cmd := &cobra.Command{Use: "backfill", RunE: runBackfill}
	cmd.Flags().String("service", "", "")
	cmd.Flags().String("tenant", "", "")
	cmd.Flags().Int("batch-size", defaultBackfillBatchSize, "")

	require.NoError(t, cmd.Flags().Set("service", ""))
	err := runBackfill(cmd, nil)
	require.ErrorContains(t, err, "--service")

	require.NoError(t, cmd.Flags().Set("service", "svc-x"))
	require.NoError(t, cmd.Flags().Set("batch-size", "0"))
	err = runBackfill(cmd, nil)
	require.ErrorContains(t, err, "--batch-size")
}

type stubQueryRowDB struct {
	postgres.DBClientInterface
	pool pgxmock.PgxPoolIface
}

func (s *stubQueryRowDB) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return s.pool.QueryRow(ctx, sql, args...)
}

func TestReadBackfillMappingRevision_ErrorsWhenNoMappings(t *testing.T) {
	pool, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer pool.Close()

	pool.ExpectQuery("SELECT rtm.revision").
		WithArgs("unmapped-svc").
		WillReturnError(pgx.ErrNoRows)

	_, err = readBackfillMappingRevision(context.Background(), &stubQueryRowDB{pool: pool}, "unmapped-svc")
	require.Error(t, err)
	require.ErrorContains(t, err, "no backfill role_type_mappings found")
	require.NoError(t, pool.ExpectationsWereMet())
}
