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

	messagesv1 "github.com/canonical/authorization-service/api/v1"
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

	logger := cfg.Logging.SetupLogger("authorization-service", version.Version)
	logger.Info("Starting backfill replay", "service", service, "tenant", tenant, "batch_size", batchSize)

	tracer := noop.NewTracerProvider().Tracer("authorization-service")
	pgClient, err := postgres.NewClient(
		postgres.Config{
			Host:            cfg.Postgres.Host,
			Port:            cfg.Postgres.Port,
			User:            cfg.Postgres.User,
			Password:        cfg.Postgres.Password,
			DBName:          cfg.Postgres.DBName,
			SSLMode:         cfg.Postgres.SSLMode,
			MaxOpenConns:    cfg.Postgres.MaxOpenConns,
			MaxIdleConns:    cfg.Postgres.MaxIdleConns,
			ConnMaxLifetime: cfg.Postgres.ConnMaxLifetime,
			ConnMaxIdleTime: cfg.Postgres.ConnMaxIdleTime,
			ConnectTimeout:  cfg.Postgres.ConnectTimeout,
		},
		logger,
		tracer,
	)
	if err != nil {
		logger.Error("Failed to initialize database client", "error", err)
		return fmt.Errorf("postgres client initialization failed: %w", err)
	}
	defer pgClient.Close()

	revision, err := readBackfillMappingRevision(cmd.Context(), pgClient, service)
	if err != nil {
		logger.Error("Failed to read backfill mapping revision", "service", service, "error", err)
		return err
	}

	repo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)
	stats, err := enqueueBackfill(cmd.Context(), repo, backfillOptions{
		Service:   service,
		Tenant:    tenant,
		BatchSize: batchSize,
		Revision:  revision,
	}, logger, time.Now)
	if err != nil {
		logger.Error("Backfill replay failed", "service", service, "error", err)
		return err
	}

	logger.Info("Backfill replay completed",
		"service", service,
		"tenant", tenant,
		"revision", revision,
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
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to query backfill mapping revision: %w", err)
	}
	return revision, nil
}

func enqueueBackfill(ctx context.Context, repo backfillRepo, opts backfillOptions, logger *slog.Logger, nowFn func() time.Time) (backfillStats, error) {
	var stats backfillStats
	if opts.BatchSize <= 0 {
		opts.BatchSize = defaultBackfillBatchSize
	}

	var afterSeqID int64
	for {
		records, nextSeqID, err := repo.ListResourcesForBackfill(ctx, opts.Service, opts.Tenant, afterSeqID, opts.BatchSize)
		if err != nil {
			return stats, fmt.Errorf("failed to list resources for backfill: %w", err)
		}
		if len(records) == 0 {
			break
		}

		byTenant := make(map[string][]permissions.ResourceRecord)
		tenants := make([]string, 0, 1)
		for _, rec := range records {
			if _, ok := byTenant[rec.Tenant]; !ok {
				tenants = append(tenants, rec.Tenant)
			}
			byTenant[rec.Tenant] = append(byTenant[rec.Tenant], rec)
		}
		sort.Strings(tenants)

		for _, t := range tenants {
			recs := byTenant[t]
			events := make([]*messagesv1.ResourceLifecycleEvent, len(recs))
			for i, rec := range recs {
				events[i] = &messagesv1.ResourceLifecycleEvent{
					Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
					Object: fmt.Sprintf("%s:%s", rec.ObjectType, rec.ObjectID),
				}
			}

			firstSeq := recs[0].SeqID
			lastSeq := recs[len(recs)-1].SeqID
			idempotencyKey := fmt.Sprintf("backfill:%s:%s:%s:%d-%d", opts.Service, t, opts.Revision, firstSeq, lastSeq)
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
				tenantCopy := t
				env.Tenant = &tenantCopy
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
				logger.Debug("Duplicate backfill batch skipped",
					"service", opts.Service, "tenant", t, "idempotency_key", idempotencyKey)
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
