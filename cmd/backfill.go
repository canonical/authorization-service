// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/version"
)

const defaultBackfillBatchSize = 25

var backfillCmd = &cobra.Command{
	Use:   "backfill",
	Short: "Replay resource creation events for backfill into permission_update_work",
	Long: `Read live resources for a federated service from authorization_resources
and enqueue chunked CREATED ResourceLifecycleEvent envelopes into
permission_update_work so the worker materializes updated role_type_mappings.`,
	RunE: runBackfill,
}

func init() {
	backfillCmd.Flags().String("service", "", "Federated service slug to backfill (required)")
	backfillCmd.Flags().String("tenant", "", "Optional tenant scope to filter resources")
	backfillCmd.Flags().Int("batch-size", defaultBackfillBatchSize, "Number of resources to stream per batch")
	backfillCmd.Flags().String("run-id", "", "Optional run identifier appended to idempotency keys to re-enqueue failed batches")
	_ = backfillCmd.MarkFlagRequired("service")
}

type backfillRepo interface {
	ListResourcesForBackfill(ctx context.Context, serviceSlug, tenant string, afterSeqID int64, limit int) ([]permissions.ResourceRecord, int64, error)
	Insert(ctx context.Context, row permissions.WorkRow) error
}

type backfillOptions struct {
	Service   string
	Tenant    string
	BatchSize int
	Revision  string
	RunID     string
}

type backfillStats struct {
	EnqueuedBatches   int
	SkippedBatches    int
	EnqueuedResources int
}

func runBackfill(cmd *cobra.Command, _ []string) error {
	service, _ := cmd.Flags().GetString("service")
	tenant, _ := cmd.Flags().GetString("tenant")
	batchSize, _ := cmd.Flags().GetInt("batch-size")
	runID, _ := cmd.Flags().GetString("run-id")

	if service == "" {
		return fmt.Errorf("--service must not be empty")
	}
	if batchSize <= 0 {
		return fmt.Errorf("--batch-size must be greater than 0")
	}

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentPostgres,
		config.ComponentLogging,
	)
	if err != nil {
		return err
	}

	ctx := cmd.Context()
	logger := cfg.Logging.SetupLogger("authorization-service", version.Version)
	logger.InfoContext(ctx, "Starting backfill replay", "service", service, "tenant", tenant, "batch_size", batchSize, "run_id", runID)

	tracer := noop.NewTracerProvider().Tracer("authorization-service")
	pgClient, err := postgres.NewClient(cfg.Postgres.ToClientConfig(), logger, tracer)
	if err != nil {
		logger.ErrorContext(ctx, "Failed to initialize database client", "error", err)
		return fmt.Errorf("postgres client initialization failed: %w", err)
	}
	defer pgClient.Close()

	queryTimeout := cfg.Postgres.ConnectTimeout
	if queryTimeout <= 0 {
		queryTimeout = 10 * time.Second
	}
	revCtx, revCancel := context.WithTimeout(ctx, queryTimeout)
	revision, err := readBackfillMappingRevision(revCtx, pgClient, service)
	revCancel()
	if err != nil {
		logger.ErrorContext(ctx, "Failed to read backfill mapping revision", "service", service, "error", err)
		return err
	}

	repo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)
	stats, err := enqueueBackfill(ctx, repo, backfillOptions{
		Service:   service,
		Tenant:    tenant,
		BatchSize: batchSize,
		Revision:  revision,
		RunID:     runID,
	}, logger, time.Now)
	if err != nil {
		logger.ErrorContext(ctx, "Backfill replay failed", "service", service, "error", err)
		return err
	}

	logger.InfoContext(ctx, "Backfill replay completed",
		"service", service,
		"tenant", tenant,
		"revision", revision,
		"run_id", runID,
		"enqueued_batches", stats.EnqueuedBatches,
		"skipped_batches", stats.SkippedBatches,
		"enqueued_resources", stats.EnqueuedResources,
	)
	return nil
}

func readBackfillMappingRevision(ctx context.Context, db postgres.DBClientInterface, service string) (string, error) {
	var revision string
	err := db.QueryRow(ctx, `
		SELECT rtm.revision
		FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = $1
		LIMIT 1
	`, service).Scan(&revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", fmt.Errorf("no backfill role_type_mappings found for service %q; seed rules before running backfill", service)
	}
	if err != nil {
		return "", fmt.Errorf("failed to query backfill mapping revision: %w", err)
	}
	return revision, nil
}

func enqueueBackfill(ctx context.Context, repo backfillRepo, opts backfillOptions, logger *slog.Logger, nowFn func() time.Time) (backfillStats, error) {
	var stats backfillStats
	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = defaultBackfillBatchSize
	}

	var afterSeqID int64
	for {
		records, nextSeqID, err := repo.ListResourcesForBackfill(ctx, opts.Service, opts.Tenant, afterSeqID, batchSize)
		if err != nil {
			return stats, fmt.Errorf("failed to list resources for backfill: %w", err)
		}
		if len(records) == 0 {
			break
		}

		type groupKey struct {
			tenant     string
			objectType string
		}
		byGroup := make(map[groupKey][]permissions.ResourceRecord)
		keys := make([]groupKey, 0, 1)
		for _, rec := range records {
			k := groupKey{tenant: rec.Tenant, objectType: rec.ObjectType}
			if _, ok := byGroup[k]; !ok {
				keys = append(keys, k)
			}
			byGroup[k] = append(byGroup[k], rec)
		}
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].tenant != keys[j].tenant {
				return keys[i].tenant < keys[j].tenant
			}
			return keys[i].objectType < keys[j].objectType
		})

		for _, k := range keys {
			t := k.tenant
			recs := byGroup[k]
			events := make([]*messagesv1.ResourceLifecycleEvent, len(recs))
			for i, rec := range recs {
				events[i] = &messagesv1.ResourceLifecycleEvent{
					Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
					Object: fmt.Sprintf("%s:%s", rec.ObjectType, rec.ObjectID),
				}
			}

			firstSeq := recs[0].SeqID
			lastSeq := recs[len(recs)-1].SeqID
			idempotencyKey := fmt.Sprintf("backfill:%s:%s:%s:%s:%d-%d", opts.Service, t, k.objectType, opts.Revision, firstSeq, lastSeq)
			if opts.RunID != "" {
				idempotencyKey = fmt.Sprintf("%s:%s", idempotencyKey, opts.RunID)
			}
			now := nowFn().UTC()

			env := &messagesv1.PermissionUpdateEnvelope{
				Version:        "1",
				Service:        opts.Service,
				MessageId:      idempotencyKey,
				IdempotencyKey: idempotencyKey,
				EventTime:      timestamppb.New(now),
				IngestionTime:  timestamppb.New(now),
				ResourceEvents: events,
			}
			if t != "" {
				env.Tenant = proto.String(t)
			}

			payload, err := proto.Marshal(env)
			if err != nil {
				return stats, fmt.Errorf("failed to marshal backfill envelope: %w", err)
			}

			row := permissions.WorkRow{
				Service:        opts.Service,
				MessageID:      idempotencyKey,
				IdempotencyKey: idempotencyKey,
				Version:        "1",
				EventTime:      &now,
				IngestionTime:  now,
				Payload:        payload,
			}

			err = repo.Insert(ctx, row)
			switch {
			case err == nil:
				stats.EnqueuedBatches++
				stats.EnqueuedResources += len(recs)
			case errors.Is(err, repository.ErrDuplicate):
				logger.WarnContext(ctx, "Duplicate backfill batch skipped (use --run-id to force a new replay)",
					"service", opts.Service, "tenant", t, "object_type", k.objectType, "idempotency_key", idempotencyKey)
				stats.SkippedBatches++
			default:
				return stats, fmt.Errorf("failed to insert backfill work row: %w", err)
			}
		}

		if nextSeqID == 0 {
			break
		}
		afterSeqID = nextSeqID
	}

	return stats, nil
}
