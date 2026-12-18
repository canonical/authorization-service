// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/permissions"
)

// pgUniqueViolation is the PostgreSQL SQLSTATE for a unique_violation error.
const pgUniqueViolation = "23505"

// ErrDuplicate is returned by PermissionWorkRepository.Insert when a row with the
// same (service, idempotency_key) already exists. Callers should treat this as a
// successful, idempotent no-op rather than a failure.
var ErrDuplicate = errors.New("permission update already ingested")

// PermissionWorkRepository persists permission-update messages into the durable
// work table during ingestion and drives their processing lifecycle in the worker.
type PermissionWorkRepository interface {
	// Insert appends a new row in status 'received'. It returns ErrDuplicate if a
	// row with the same (service, idempotency_key) already exists.
	Insert(ctx context.Context, row permissions.WorkRow) error

	// InsertReturningID appends a new row in status 'received' and returns its
	// generated operation_id (UUIDv7). It returns ErrDuplicate if a row with the
	// same (service, idempotency_key) already exists.
	InsertReturningID(ctx context.Context, row permissions.WorkRow) (string, error)

	// GetIDByIdempotencyKey returns the operation ID and request hash previously
	// stored for (service, idempotency_key), or "" when no such row exists.
	GetIDByIdempotencyKey(ctx context.Context, service, idempotencyKey string) (string, *string, error)

	// GetByID returns a single operation record by ID for status inspection.
	GetByID(ctx context.Context, id string) (*permissions.OperationRecord, error)

	// IsRoleDeleted reports whether roleID references a soft-deleted role. It is
	// used by the worker to drop queued writes that would resurrect access.
	IsRoleDeleted(ctx context.Context, roleID string) (bool, error)

	// DeleteRoleProjection removes all mirror rows and role links for a role.
	DeleteRoleProjection(ctx context.Context, roleID string) error

	// ClaimBatch atomically claims up to limit rows eligible for processing and
	// transitions them to 'processing'. A row is eligible when it is 'received'
	// and either was never attempted or its last attempt is older than retryAfter.
	// Rows are ordered by created_at and locked with FOR UPDATE SKIP LOCKED so
	// concurrent workers claim disjoint sets without blocking.
	ClaimBatch(ctx context.Context, limit int, retryAfter time.Duration) ([]permissions.ClaimedRow, error)

	// RecordProcessed records a successful application in a single short
	// transaction: it mirrors the applied writes/deletes into authorization_tuples
	// (tagged with the source service and tenant), syncs role assignee writes and
	// deletes into user_roles/group_roles, and sets the work row to 'processed'.
	// It is called only after a successful, idempotent OpenFGA write.
	RecordProcessed(ctx context.Context, id, service string, writes, deletes []permissions.Tuple) error

	// MarkFailed moves a row to 'failed' (retry limit exhausted or permanent
	// error), incrementing attempt_count and recording the error.
	MarkFailed(ctx context.Context, id, errCode, errMsg string) error

	// MarkRetry returns a row to 'received' so it can be claimed again. When
	// incAttempt is true the failure occurred before or during the OpenFGA write
	// and counts towards the retry limit; when false it occurred during local
	// bookkeeping after a successful write and must not count against the limit.
	MarkRetry(ctx context.Context, id, errCode, errMsg string, incAttempt bool) error

	// ReclaimStale returns rows stuck in 'processing' beyond staleAfter (abandoned
	// by a crashed worker) to 'received' for reclaim. It returns the number of rows
	// reclaimed. Used by the stale-row reaper.
	ReclaimStale(ctx context.Context, staleAfter time.Duration) (int64, error)
}

// ResourceWorkRepository extends PermissionWorkRepository with resource-event
// backfill ownership checks, role-grant lookups, resource tracking, and
// backfill replay pagination.
type ResourceWorkRepository interface {
	PermissionWorkRepository

	ServiceOwnsBackfillType(ctx context.Context, serviceSlug, objectType string) (bool, error)
	ServiceOwnsResource(ctx context.Context, tenant, serviceSlug, objectType, objectID string) (bool, error)
	ListBackfillGrants(ctx context.Context, serviceSlug, objectType, tenant string) ([]permissions.BackfillTupleGrant, error)
	MirrorResourceChunk(ctx context.Context, id, service string, writes, deletes []permissions.Tuple, createdResources []permissions.ResourceRecord) error
	DeleteObjectTuples(ctx context.Context, objectType, objectID string) error
	DeleteGroupSubjectTuples(ctx context.Context, groupID string) error
	RecordResourceProcessed(ctx context.Context, id, service string, writes, deletes []permissions.Tuple, createdResources, deletedResources []permissions.ResourceRecord) error
	ListResourcesForBackfill(ctx context.Context, serviceSlug, tenant string, afterSeqID int64, limit int) ([]permissions.ResourceRecord, int64, error)
}

// Compile-time check to ensure PostgresPermissionWorkRepository implements ResourceWorkRepository.
var _ ResourceWorkRepository = (*PostgresPermissionWorkRepository)(nil)

// Compile-time check to ensure PostgresPermissionWorkRepository implements the interface.
var _ PermissionWorkRepository = (*PostgresPermissionWorkRepository)(nil)

// PostgresPermissionWorkRepository implements PermissionWorkRepository using PostgreSQL.
type PostgresPermissionWorkRepository struct {
	db      postgres.DBClientInterface
	metrics Metrics
}

// NewPostgresPermissionWorkRepository creates a new PostgresPermissionWorkRepository.
// If metrics is nil a no-op is used.
func NewPostgresPermissionWorkRepository(db postgres.DBClientInterface, metrics Metrics) *PostgresPermissionWorkRepository {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &PostgresPermissionWorkRepository{db: db, metrics: metrics}
}

// Insert appends a row to permission_update_work in status 'received'.
func (r *PostgresPermissionWorkRepository) Insert(ctx context.Context, row permissions.WorkRow) error {
	_, err := r.InsertReturningID(ctx, row)
	return err
}

// InsertReturningID appends a row to permission_update_work in status
// 'received' and returns its generated operation_id (UUIDv7).
func (r *PostgresPermissionWorkRepository) InsertReturningID(ctx context.Context, row permissions.WorkRow) (result string, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("insert", err, time.Since(start)) }()

	return insertWorkRow(ctx, r.db, row)
}

// workRowExecer is satisfied by both the pool and a pgx.Tx.
type workRowExecer interface {
	Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error)
}

// insertWorkRow inserts one work row and returns its generated UUIDv7. It is
// shared by the ingestion repository and the management role-delete transaction
// so both paths use identical SQL and duplicate handling.
func insertWorkRow(ctx context.Context, db workRowExecer, row permissions.WorkRow) (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", fmt.Errorf("failed to generate UUIDv7: %w", err)
	}

	query, args, err := sq.StatementBuilder.PlaceholderFormat(sq.Dollar).
		Insert("permission_update_work").
		Columns(
			"id",
			"service",
			"message_id",
			"idempotency_key",
			"version",
			"event_time",
			"ingestion_time",
			"correlation_id",
			"payload",
			"request_hash",
			"cleanup_role_id",
			"partition",
			"kafka_offset",
		).
		Values(
			id.String(),
			row.Service,
			row.MessageID,
			row.IdempotencyKey,
			row.Version,
			row.EventTime,
			row.IngestionTime,
			row.CorrelationID,
			row.Payload,
			row.RequestHash,
			row.CleanupRoleID,
			row.Partition,
			row.Offset,
		).
		ToSql()
	if err != nil {
		return "", fmt.Errorf("failed to build permission work insert: %w", err)
	}

	if _, err := db.Exec(ctx, query, args...); err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgUniqueViolation {
			return "", ErrDuplicate
		}
		return "", fmt.Errorf("failed to insert permission update work row: %w", err)
	}

	return id.String(), nil
}

// GetIDByIdempotencyKey returns the operation ID stored for an idempotency key.
func (r *PostgresPermissionWorkRepository) GetIDByIdempotencyKey(ctx context.Context, service, idempotencyKey string) (id string, requestHash *string, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("get_id_by_idempotency_key", err, time.Since(start)) }()

	query, args, err := r.db.Builder().
		Select("id", "request_hash").
		From("permission_update_work").
		Where(sq.Eq{"service": service, "idempotency_key": idempotencyKey}).
		ToSql()
	if err != nil {
		return "", nil, fmt.Errorf("failed to build idempotency lookup: %w", err)
	}
	if err := r.db.QueryRow(ctx, query, args...).Scan(&id, &requestHash); err != nil {
		if err == pgx.ErrNoRows {
			return "", nil, nil
		}
		return "", nil, fmt.Errorf("failed to look up idempotency key: %w", err)
	}
	return id, requestHash, nil
}

// IsRoleDeleted reports whether roleID references a soft-deleted role.
func (r *PostgresPermissionWorkRepository) IsRoleDeleted(ctx context.Context, roleID string) (deleted bool, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("is_role_deleted", err, time.Since(start)) }()

	if err := r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM roles WHERE id = $1 AND deleted_at IS NOT NULL
		)
	`, roleID).Scan(&deleted); err != nil {
		return false, fmt.Errorf("failed to check role deletion: %w", err)
	}
	return deleted, nil
}

// GetByID returns a single operation record by ID for status inspection. The
// tenant scope is decoded from the stored protobuf envelope payload.
func (r *PostgresPermissionWorkRepository) GetByID(ctx context.Context, id string) (rec *permissions.OperationRecord, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("get_by_id", err, time.Since(start)) }()

	query, args, err := r.db.Builder().
		Select(
			"id",
			"service",
			"idempotency_key",
			"status",
			"payload",
			"created_at",
			"GREATEST(processed_at, processing_started_at, last_attempt_at, created_at)",
			"last_error_message",
			"last_error_code",
		).
		From("permission_update_work").
		Where(sq.Eq{"id": id}).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build get-by-id query: %w", err)
	}

	var (
		service        string
		idempotencyKey string
		status         string
		payload        []byte
		createdAt      time.Time
		updatedAt      time.Time
		lastErr        *string
		lastCode       *string
	)
	row := r.db.QueryRow(ctx, query, args...)
	if err := row.Scan(&id, &service, &idempotencyKey, &status, &payload, &createdAt, &updatedAt, &lastErr, &lastCode); err != nil {
		if err == pgx.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to scan operation record: %w", err)
	}

	rec = &permissions.OperationRecord{
		ID:             id,
		Service:        service,
		IdempotencyKey: idempotencyKey,
		Status:         permissions.WorkStatus(status),
		Tenant:         decodeEnvelopeTenant(payload),
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
		LastError:      lastErr,
		LastErrorCode:  lastCode,
	}
	return rec, nil
}

// ClaimBatch selects and locks eligible rows, transitions them to 'processing'
// and returns them. Selection and update happen in one transaction so a claim is
// atomic: another worker running the same query concurrently skips locked rows.
func (r *PostgresPermissionWorkRepository) ClaimBatch(ctx context.Context, limit int, retryAfter time.Duration) (claimed []permissions.ClaimedRow, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("claim_batch", err, time.Since(start)) }()

	selectQuery, selectArgs, err := r.db.Builder().
		Select("id", "service", "message_id", "payload", "event_time", "attempt_count", "correlation_id", "cleanup_role_id").
		From("permission_update_work").
		Where(sq.Eq{"status": string(permissions.StatusReceived)}).
		Where(sq.Expr(
			"(last_attempt_at IS NULL OR last_attempt_at < now() - ?::interval)",
			intervalString(retryAfter),
		)).
		OrderBy("created_at").
		Limit(uint64(limit)).
		Suffix("FOR UPDATE SKIP LOCKED").
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build claim batch query: %w", err)
	}

	// Begin a transaction so the row locks taken by FOR UPDATE are held until the
	// status update is committed. Note: operations on the pgx.Tx bypass the
	// postgres client's tracing spans.
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin claim batch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, selectQuery, selectArgs...)
	if err != nil {
		return nil, fmt.Errorf("failed to query claimable rows: %w", err)
	}

	claimed, err = scanClaimedRows(rows)
	if err != nil {
		return nil, err
	}
	if len(claimed) == 0 {
		return nil, nil
	}

	ids := make([]string, len(claimed))
	for i, row := range claimed {
		ids[i] = row.ID
	}

	updateQuery, updateArgs, err := r.db.Builder().
		Update("permission_update_work").
		Set("status", string(permissions.StatusProcessing)).
		Set("processing_started_at", sq.Expr("now()")).
		Where(sq.Expr("id = ANY(?)", ids)).
		ToSql()
	if err != nil {
		return nil, fmt.Errorf("failed to build claim update query: %w", err)
	}

	if _, err := tx.Exec(ctx, updateQuery, updateArgs...); err != nil {
		return nil, fmt.Errorf("failed to mark claimed rows as processing: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit claim batch: %w", err)
	}

	return claimed, nil
}

// scanClaimedRows scans the claim query result into ClaimedRow values.
func scanClaimedRows(rows pgx.Rows) ([]permissions.ClaimedRow, error) {
	defer rows.Close()

	var claimed []permissions.ClaimedRow
	for rows.Next() {
		var (
			id            string
			service       string
			messageID     string
			payload       []byte
			eventTime     *time.Time
			attemptCount  int
			correlationID *string
			cleanupRoleID *string
		)
		if err := rows.Scan(&id, &service, &messageID, &payload, &eventTime, &attemptCount, &correlationID, &cleanupRoleID); err != nil {
			return nil, fmt.Errorf("failed to scan claimed row: %w", err)
		}
		claimed = append(claimed, permissions.ClaimedRow{
			ID:            id,
			Service:       service,
			MessageID:     messageID,
			Payload:       payload,
			EventTime:     eventTime,
			AttemptCount:  attemptCount,
			CorrelationID: correlationID,
			CleanupRoleID: cleanupRoleID,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating claimed rows: %w", err)
	}
	return claimed, nil
}

// RecordProcessed mirrors the applied tuples into authorization_tuples and marks
// the row 'processed', all in one transaction. Tuple upserts update tenant to
// the latest writer's label and deletes are naturally no-ops when absent, so a
// retry that re-runs bookkeeping after a prior partial success is safe.
func (r *PostgresPermissionWorkRepository) RecordProcessed(ctx context.Context, id, service string, writes, deletes []permissions.Tuple) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("record_processed", err, time.Since(start)) }()
	return r.recordProcessed(ctx, id, service, writes, deletes, nil, nil, true)
}

// MirrorResourceChunk mirrors a committed intermediate OpenFGA chunk into
// authorization_tuples, user_roles/group_roles, and authorization_resources
// without marking the work row 'processed'.
func (r *PostgresPermissionWorkRepository) MirrorResourceChunk(
	ctx context.Context,
	id, service string,
	writes, deletes []permissions.Tuple,
	createdResources []permissions.ResourceRecord,
) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("mirror_resource_chunk", err, time.Since(start)) }()
	return r.recordProcessed(ctx, id, service, writes, deletes, createdResources, nil, false)
}

// DeleteObjectTuples removes every mirrored tuple whose object is
// (objectType, objectID) from authorization_tuples. Used after OpenFGA object
// drain completes so mirror rows from any earlier failed MirrorResourceChunk
// attempt are swept before subsequent CREATED writes or completion.
func (r *PostgresPermissionWorkRepository) DeleteObjectTuples(ctx context.Context, objectType, objectID string) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("delete_object_tuples", err, time.Since(start)) }()
	if _, err = r.db.Exec(ctx, `
		DELETE FROM authorization_tuples
		WHERE object_type = $1 AND object_id = $2
	`, objectType, objectID); err != nil {
		return fmt.Errorf("failed to delete authorization_tuples for object %s:%s: %w", objectType, objectID, err)
	}
	return nil
}

// DeleteGroupSubjectTuples removes group_roles rows and subject-side
// group:<groupID>#member mirror rows from authorization_tuples in a single
// transaction. Called right after OpenFGA subject drain completes so retries on
// both DELETED and DELETED-then-CREATED envelopes leave no stale mirror rows.
func (r *PostgresPermissionWorkRepository) DeleteGroupSubjectTuples(ctx context.Context, groupID string) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("delete_group_subject_tuples", err, time.Since(start)) }()

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin group subject cleanup tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err = tx.Exec(ctx, `
		DELETE FROM authorization_tuples
		WHERE subject_type = 'group' AND subject_id = $1 AND user_set_subject_relation = 'member'
	`, groupID); err != nil {
		return fmt.Errorf("failed to delete subject-side authorization_tuples for group %s: %w", groupID, err)
	}
	if _, err = tx.Exec(ctx, `
		DELETE FROM group_roles WHERE group_id = $1
	`, groupID); err != nil {
		return fmt.Errorf("failed to delete group_roles for group %s: %w", groupID, err)
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit group subject cleanup for group %s: %w", groupID, err)
	}
	return nil
}

// RecordResourceProcessed mirrors applied tuples into authorization_tuples,
// syncs user_roles/group_roles, upserts/deletes authorization_resources, and
// marks the work row 'processed' in a single transaction.
func (r *PostgresPermissionWorkRepository) RecordResourceProcessed(
	ctx context.Context,
	id, service string,
	writes, deletes []permissions.Tuple,
	createdResources []permissions.ResourceRecord,
	deletedResources []permissions.ResourceRecord,
) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("record_resource_processed", err, time.Since(start)) }()
	return r.recordProcessed(ctx, id, service, writes, deletes, createdResources, deletedResources, true)
}

func (r *PostgresPermissionWorkRepository) recordProcessed(
	ctx context.Context,
	id, service string,
	writes, deletes []permissions.Tuple,
	createdResources []permissions.ResourceRecord,
	deletedResources []permissions.ResourceRecord,
	markProcessed bool,
) error {
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin bookkeeping transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Decode the envelope tenant scope from the stored payload so tuple rows and
	// role-link syncs stay scoped per tenant ("" when global). A failed read must
	// abort: silently continuing would stamp every tuple with the global tenant.
	var payload []byte
	if err := tx.QueryRow(ctx, "SELECT payload FROM permission_update_work WHERE id = $1", id).Scan(&payload); err != nil {
		return fmt.Errorf("failed to read work row payload for tenant scoping: %w", err)
	}
	tenant := decodeEnvelopeTenant(payload)
	seenRoles := make(map[string]struct{})

	for _, t := range writes {
		if roleID, ok := managedRoleForTuple(t); ok {
			if _, seen := seenRoles[roleID]; !seen {
				if err := r.ensureRoleActiveOrEnqueueCleanup(ctx, tx, roleID); err != nil {
					return err
				}
				seenRoles[roleID] = struct{}{}
			}
		}
		baseSubject, userSetRelation := permissions.ParseSubject(t.Subject)

		// TODO(#160): replace latest-writer tenant label overwrite with
		// resource-derived tenancy once #160 defines shared/tenant-bound resources.
		var suffix string
		if userSetRelation == nil {
			suffix = "ON CONFLICT (subject, relation, object) WHERE user_set_subject_relation IS NULL DO UPDATE SET tenant = EXCLUDED.tenant"
		} else {
			suffix = "ON CONFLICT (subject, user_set_subject_relation, relation, object) WHERE user_set_subject_relation IS NOT NULL DO UPDATE SET tenant = EXCLUDED.tenant"
		}

		tupleID, err := uuid.NewV7()
		if err != nil {
			return fmt.Errorf("failed to generate UUIDv7 for authorization tuple: %w", err)
		}

		query, args, err := r.db.Builder().
			Insert("authorization_tuples").
			Columns("id", "service", "subject", "user_set_subject_relation", "relation", "object", "tenant").
			Values(tupleID.String(), service, baseSubject, userSetRelation, t.Relation, t.Object, tenant).
			Suffix(suffix).
			ToSql()
		if err != nil {
			return fmt.Errorf("failed to build tuple insert: %w", err)
		}
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("failed to insert authorization tuple: %w", err)
		}

		// Sync role assignee writes into user_roles / group_roles.
		if err := r.syncRoleAssignment(ctx, tx, t, userSetRelation, true); err != nil {
			return err
		}
	}

	for _, t := range deletes {
		baseSubject, userSetRelation := permissions.ParseSubject(t.Subject)

		// The OpenFGA tuple and the mirror unique key are tenant-less, so the
		// delete must not be scoped by the envelope tenant. Otherwise a revoke
		// under a different tenant label leaves a phantom mirror row.
		eq := sq.Eq{
			"subject":  baseSubject,
			"relation": t.Relation,
			"object":   t.Object,
		}
		if userSetRelation == nil {
			eq["user_set_subject_relation"] = nil
		} else {
			eq["user_set_subject_relation"] = *userSetRelation
		}

		query, args, err := r.db.Builder().
			Delete("authorization_tuples").
			Where(eq).
			ToSql()
		if err != nil {
			return fmt.Errorf("failed to build tuple delete: %w", err)
		}
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("failed to delete authorization tuple: %w", err)
		}

		// Sync role assignee deletes out of user_roles / group_roles.
		if err := r.syncRoleAssignment(ctx, tx, t, userSetRelation, false); err != nil {
			return err
		}
	}

	for _, res := range createdResources {
		resService := res.Service
		if resService == "" {
			resService = service
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO authorization_resources (tenant, service, object_type, object_id)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (service, object_type, object_id, tenant) DO NOTHING
		`, res.Tenant, resService, res.ObjectType, res.ObjectID); err != nil {
			return fmt.Errorf("failed to upsert authorization_resources: %w", err)
		}
	}

	for _, res := range deletedResources {
		resService := res.Service
		if resService == "" {
			resService = service
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM authorization_tuples
			WHERE object_type = $1 AND object_id = $2
		`, res.ObjectType, res.ObjectID); err != nil {
			return fmt.Errorf("failed to delete authorization_tuples for deleted resource: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			DELETE FROM authorization_resources
			WHERE service = $1 AND object_type = $2 AND object_id = $3
		`, resService, res.ObjectType, res.ObjectID); err != nil {
			return fmt.Errorf("failed to delete authorization_resources: %w", err)
		}
	}

	if markProcessed {
		query, args, err := r.db.Builder().
			Update("permission_update_work").
			Set("status", string(permissions.StatusProcessed)).
			Set("processed_at", sq.Expr("now()")).
			Set("last_error_code", nil).
			Set("last_error_message", nil).
			Where(sq.Eq{"id": id}).
			ToSql()
		if err != nil {
			return fmt.Errorf("failed to build processed update: %w", err)
		}
		if _, err := tx.Exec(ctx, query, args...); err != nil {
			return fmt.Errorf("failed to mark row processed: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit bookkeeping: %w", err)
	}
	return nil
}

// managedRoleForTuple returns the role UUID when a tuple assigns a user/group
// to a role or grants a permission to a role's assignee set.
func managedRoleForTuple(t permissions.Tuple) (string, bool) {
	if t.Relation == "assignee" {
		if id, ok := permissions.ParseRoleUUID(t.Object); ok {
			return id, true
		}
	}
	base, relation := permissions.ParseSubject(t.Subject)
	if relation != nil && *relation == "assignee" {
		if id, ok := permissions.ParseRoleUUID(base); ok {
			return id, true
		}
	}
	return "", false
}

// ensureRoleActiveOrEnqueueCleanup locks the role row and, when the role is
// soft-deleted, enqueues a cleanup row for late-arriving writes.
func (r *PostgresPermissionWorkRepository) ensureRoleActiveOrEnqueueCleanup(ctx context.Context, tx pgx.Tx, roleID string) error {
	var tenant string
	var deletedAt *time.Time
	err := tx.QueryRow(ctx, `SELECT tenant, deleted_at FROM roles WHERE id = $1 FOR UPDATE`, roleID).Scan(&tenant, &deletedAt)
	if err == pgx.ErrNoRows || (err == nil && deletedAt == nil) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to lock role for bookkeeping: %w", err)
	}
	return enqueueRoleCleanup(ctx, tx, roleID, tenant)
}

// enqueueRoleCleanup inserts a resumable cleanup work row. Each late write gets
// a unique idempotency key so a previously completed cleanup cannot suppress it.
// Cleanup rows are always owned by the reserved management slug so the worker
// cleanup path accepts them regardless of the originating federated service.
func enqueueRoleCleanup(ctx context.Context, tx pgx.Tx, roleID, tenant string) error {
	const service = permissions.ReservedManagementSlug

	id, err := uuid.NewV7()
	if err != nil {
		return fmt.Errorf("failed to generate cleanup ID: %w", err)
	}
	now := time.Now().UTC()
	key := "cleanup:" + roleID + ":" + id.String()
	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        service,
		MessageId:      id.String(),
		IdempotencyKey: key,
		EventTime:      timestamppb.New(now),
		IngestionTime:  timestamppb.New(now),
		Tenant:         &tenant,
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		return fmt.Errorf("failed to marshal cleanup envelope: %w", err)
	}
	_, err = insertWorkRow(ctx, tx, permissions.WorkRow{
		Service:        service,
		MessageID:      id.String(),
		IdempotencyKey: key,
		Version:        "1",
		EventTime:      &now,
		IngestionTime:  now,
		Payload:        payload,
		CleanupRoleID:  &roleID,
		Partition:      -1,
		Offset:         -1,
	})
	return err
}

// DeleteRoleProjection removes all mirror rows and role links for a role.
func (r *PostgresPermissionWorkRepository) DeleteRoleProjection(ctx context.Context, roleID string) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("delete_role_projection", err, time.Since(start)) }()

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("failed to begin role projection cleanup: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, `
		DELETE FROM authorization_tuples
		WHERE (subject_type = 'role' AND subject_id = $1 AND user_set_subject_relation = 'assignee')
		   OR (object_type = 'role' AND object_id = $1)
	`, roleID); err != nil {
		return fmt.Errorf("failed to delete role tuple projection: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_roles WHERE role_id = $1`, roleID); err != nil {
		return fmt.Errorf("failed to delete user role links: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM group_roles WHERE role_id = $1`, roleID); err != nil {
		return fmt.Errorf("failed to delete group role links: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit role projection cleanup: %w", err)
	}
	return nil
}

// ServiceOwnsBackfillType reports whether serviceSlug owns at least one
// role_type_mappings entry for objectType.
func (r *PostgresPermissionWorkRepository) ServiceOwnsBackfillType(ctx context.Context, serviceSlug, objectType string) (owns bool, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("service_owns_backfill_type", err, time.Since(start)) }()

	err = r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM role_type_mappings rtm
			JOIN federated_service fs ON fs.id = rtm.service_id
			WHERE fs.slug = $1 AND rtm.object_resource_type = $2
		)
	`, serviceSlug, objectType).Scan(&owns)
	if err != nil {
		return false, fmt.Errorf("failed to check backfill type ownership: %w", err)
	}
	return owns, nil
}

// ServiceOwnsResource reports whether authorization_resources records
// (tenant, serviceSlug, objectType, objectID).
func (r *PostgresPermissionWorkRepository) ServiceOwnsResource(ctx context.Context, tenant, serviceSlug, objectType, objectID string) (owns bool, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("service_owns_resource", err, time.Since(start)) }()

	err = r.db.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1
			FROM authorization_resources
			WHERE tenant = $1 AND service = $2 AND object_type = $3 AND object_id = $4
		)
	`, tenant, serviceSlug, objectType, objectID).Scan(&owns)
	if err != nil {
		return false, fmt.Errorf("failed to check resource ownership: %w", err)
	}
	return owns, nil
}

// ListBackfillGrants resolves distinct (role_id, relation) grants for active
// roles in tenant linked via role_role_types -> role_types -> role_type_mappings
// for (serviceSlug, objectType).
func (r *PostgresPermissionWorkRepository) ListBackfillGrants(ctx context.Context, serviceSlug, objectType, tenant string) (grants []permissions.BackfillTupleGrant, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("list_backfill_grants", err, time.Since(start)) }()

	rows, err := r.db.Query(ctx, `
		SELECT DISTINCT r.id, rtm.relation
		FROM roles r
		JOIN role_role_types rrt ON rrt.role_id = r.id
		JOIN role_types rt ON rt.id = rrt.role_type_id
		JOIN role_type_mappings rtm ON rtm.role_type_id = rt.id
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = $1
		  AND rtm.object_resource_type = $2
		  AND r.tenant = $3
		  AND r.deleted_at IS NULL
		ORDER BY r.id ASC, rtm.relation ASC
	`, serviceSlug, objectType, tenant)
	if err != nil {
		return nil, fmt.Errorf("failed to list backfill grants: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var g permissions.BackfillTupleGrant
		if err := rows.Scan(&g.RoleID, &g.Relation); err != nil {
			return nil, fmt.Errorf("failed to scan backfill grant: %w", err)
		}
		grants = append(grants, g)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return grants, nil
}

const maxBackfillPageSize = 1000

// ListResourcesForBackfill streams live resources for serviceSlug (optionally
// filtered to a non-empty tenant) ordered by seq_id using keyset pagination.
func (r *PostgresPermissionWorkRepository) ListResourcesForBackfill(ctx context.Context, serviceSlug, tenant string, afterSeqID int64, limit int) (records []permissions.ResourceRecord, nextSeqID int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("list_resources_for_backfill", err, time.Since(start)) }()

	if limit <= 0 {
		limit = 25
	}
	if limit > maxBackfillPageSize {
		return nil, 0, fmt.Errorf("backfill limit %d exceeds maximum %d", limit, maxBackfillPageSize)
	}

	var rows pgx.Rows
	if tenant != "" {
		rows, err = r.db.Query(ctx, `
			SELECT seq_id, tenant, service, object_type, object_id
			FROM authorization_resources
			WHERE service = $1 AND tenant = $2 AND seq_id > $3
			ORDER BY seq_id ASC
			LIMIT $4
		`, serviceSlug, tenant, afterSeqID, limit+1)
	} else {
		rows, err = r.db.Query(ctx, `
			SELECT seq_id, tenant, service, object_type, object_id
			FROM authorization_resources
			WHERE service = $1 AND seq_id > $2
			ORDER BY seq_id ASC
			LIMIT $3
		`, serviceSlug, afterSeqID, limit+1)
	}
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list resources for backfill: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var rec permissions.ResourceRecord
		if err := rows.Scan(&rec.SeqID, &rec.Tenant, &rec.Service, &rec.ObjectType, &rec.ObjectID); err != nil {
			return nil, 0, fmt.Errorf("failed to scan resource record: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(records) > limit {
		nextSeqID = records[limit-1].SeqID
		records = records[:limit]
	}
	return records, nextSeqID, nil
}

// MarkFailed moves a row to 'failed', incrementing attempt_count and recording
// the error code and message.
func (r *PostgresPermissionWorkRepository) MarkFailed(ctx context.Context, id, errCode, errMsg string) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("mark_failed", err, time.Since(start)) }()

	var (
		codeVal *string = &errCode
		msgVal  *string = &errMsg
	)
	if errCode == "" {
		codeVal = nil
	}
	if errMsg == "" {
		msgVal = nil
	}

	query, args, err := r.db.Builder().
		Update("permission_update_work").
		Set("status", string(permissions.StatusFailed)).
		Set("attempt_count", sq.Expr("attempt_count + 1")).
		Set("last_attempt_at", sq.Expr("now()")).
		Set("last_error_code", codeVal).
		Set("last_error_message", msgVal).
		Where(sq.Eq{"id": id}).
		ToSql()
	if err != nil {
		return fmt.Errorf("failed to build mark-failed update: %w", err)
	}
	if _, err := r.db.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("failed to mark row failed: %w", err)
	}
	return nil
}

// MarkRetry returns a row to 'received'. incAttempt controls whether the failure
// counts towards the retry limit (true for pre/during-write failures, false for
// post-write bookkeeping failures, per the spec's retry model).
func (r *PostgresPermissionWorkRepository) MarkRetry(ctx context.Context, id, errCode, errMsg string, incAttempt bool) (err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("mark_retry", err, time.Since(start)) }()

	var (
		codeVal *string = &errCode
		msgVal  *string = &errMsg
	)
	if errCode == "" {
		codeVal = nil
	}
	if errMsg == "" {
		msgVal = nil
	}

	builder := r.db.Builder().
		Update("permission_update_work").
		Set("status", string(permissions.StatusReceived)).
		Set("last_attempt_at", sq.Expr("now()")).
		Set("last_error_code", codeVal).
		Set("last_error_message", msgVal).
		Set("processing_started_at", sq.Expr("NULL"))
	if incAttempt {
		builder = builder.Set("attempt_count", sq.Expr("attempt_count + 1"))
	}

	query, args, err := builder.Where(sq.Eq{"id": id}).ToSql()
	if err != nil {
		return fmt.Errorf("failed to build mark-retry update: %w", err)
	}
	if _, err := r.db.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("failed to mark row for retry: %w", err)
	}
	return nil
}

// ReclaimStale returns rows stuck in 'processing' beyond staleAfter to 'received'.
// It uses a transaction-level advisory lock (pg_try_advisory_xact_lock) on a fixed key
// so that only one worker/reaper can execute reclaiming at any given time.
func (r *PostgresPermissionWorkRepository) ReclaimStale(ctx context.Context, staleAfter time.Duration) (count int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("reclaim_stale", err, time.Since(start)) }()

	// Start a transaction so the advisory lock is automatically released on commit/rollback.
	tx, err := r.db.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("failed to begin reclaim-stale transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Fixed lock key for stale-row reaping (0x1D057 = 118871)
	const lockKey = 118871

	var acquired bool
	err = tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", lockKey).Scan(&acquired)
	if err != nil {
		return 0, fmt.Errorf("failed to acquire advisory lock: %w", err)
	}
	if !acquired {
		// Lock is held by another process; exit gracefully with no-op.
		return 0, nil
	}

	query, args, err := r.db.Builder().
		Update("permission_update_work").
		Set("status", string(permissions.StatusReceived)).
		Set("processing_started_at", sq.Expr("NULL")).
		Where(sq.Eq{"status": string(permissions.StatusProcessing)}).
		Where(sq.Expr("processing_started_at < now() - ?::interval", intervalString(staleAfter))).
		ToSql()
	if err != nil {
		return 0, fmt.Errorf("failed to build reclaim-stale update: %w", err)
	}

	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("failed to execute reclaim-stale update: %w", err)
	}

	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("failed to commit reclaim-stale transaction: %w", err)
	}

	return tag.RowsAffected(), nil
}

// syncRoleAssignment mirrors a role assignee tuple into user_roles or
// group_roles. For writes it inserts the link (idempotent); for deletes it
// removes it. It only acts on tuples whose object is a UUID-backed tenant role
// ("role:<uuid>") and whose relation is "assignee"; platform roles such as
// "role:admin" and non-assignee relations are ignored. Group subjects use the
// userset form "group:<gid>#member".
func (r *PostgresPermissionWorkRepository) syncRoleAssignment(ctx context.Context, tx pgx.Tx, t permissions.Tuple, userSetRelation *string, isWrite bool) error {
	if t.Relation != "assignee" {
		return nil
	}
	roleID, ok := permissions.ParseRoleUUID(t.Object)
	if !ok {
		return nil
	}

	baseSubject, _ := permissions.ParseSubject(t.Subject)
	subjectType := baseSubject
	if idx := strings.Index(baseSubject, ":"); idx != -1 {
		subjectType = baseSubject[:idx]
	}
	subjectID := ""
	if idx := strings.Index(baseSubject, ":"); idx != -1 {
		subjectID = baseSubject[idx+1:]
	}

	switch {
	case subjectType == "user" && userSetRelation == nil:
		return r.syncUserRole(ctx, tx, subjectID, roleID, isWrite)
	case subjectType == "group" && userSetRelation != nil && *userSetRelation == "member":
		return r.syncGroupRole(ctx, tx, subjectID, roleID, isWrite)
	default:
		return nil
	}
}

// syncUserRole inserts or deletes a user_roles link for (userID, roleID).
// Writes only take effect when the role row exists (UUID FK).
func (r *PostgresPermissionWorkRepository) syncUserRole(ctx context.Context, tx pgx.Tx, userID, roleID string, isWrite bool) error {
	if isWrite {
		_, err := tx.Exec(ctx, `
			INSERT INTO user_roles (user_id, role_id)
			SELECT $1, id FROM roles WHERE id = $2 AND deleted_at IS NULL
			ON CONFLICT (user_id, role_id) DO NOTHING
		`, userID, roleID)
		if err != nil {
			return fmt.Errorf("failed to sync user_roles insert: %w", err)
		}
		return nil
	}

	_, err := tx.Exec(ctx, `
		DELETE FROM user_roles WHERE user_id = $1 AND role_id = $2
	`, userID, roleID)
	if err != nil {
		return fmt.Errorf("failed to sync user_roles delete: %w", err)
	}
	return nil
}

// syncGroupRole inserts or deletes a group_roles link for (groupID, roleID).
// Writes only take effect when the role row exists (UUID FK).
func (r *PostgresPermissionWorkRepository) syncGroupRole(ctx context.Context, tx pgx.Tx, groupID, roleID string, isWrite bool) error {
	if isWrite {
		_, err := tx.Exec(ctx, `
			INSERT INTO group_roles (group_id, role_id)
			SELECT $1, id FROM roles WHERE id = $2 AND deleted_at IS NULL
			ON CONFLICT (group_id, role_id) DO NOTHING
		`, groupID, roleID)
		if err != nil {
			return fmt.Errorf("failed to sync group_roles insert: %w", err)
		}
		return nil
	}

	_, err := tx.Exec(ctx, `
		DELETE FROM group_roles WHERE group_id = $1 AND role_id = $2
	`, groupID, roleID)
	if err != nil {
		return fmt.Errorf("failed to sync group_roles delete: %w", err)
	}
	return nil
}

// intervalString renders a duration as a PostgreSQL interval literal (seconds),
// e.g. 5*time.Minute -> "300.000 seconds".
func intervalString(d time.Duration) string {
	return fmt.Sprintf("%f seconds", d.Seconds())
}

// decodeEnvelopeTenant extracts the envelope tenant scope from a stored protobuf
// payload. It returns "" (global) when the payload is absent or undecodable.
func decodeEnvelopeTenant(payload []byte) string {
	if len(payload) == 0 {
		return ""
	}
	var env messagesv1.PermissionUpdateEnvelope
	if err := proto.Unmarshal(payload, &env); err != nil {
		return ""
	}
	return env.GetTenant()
}
