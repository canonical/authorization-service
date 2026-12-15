// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
)

func permanent(code string, err error) *permissions.PermanentError {
	return permissions.NewPermanentError(code, err)
}

// strOrEmpty dereferences s, returning "" if s is nil.
func strOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// TupleApplier applies a batch of tuple writes and deletes to OpenFGA and reads
// tuples that reference a role. The application must be idempotent (duplicate
// writes and missing deletes are not errors). It is an interface so the
// Processor's mapping, classification and bookkeeping logic can be unit-tested
// without the OpenFGA SDK; openFGAApplier is the production implementation.
type TupleApplier interface {
	ApplyTuples(ctx context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error
	ReadRoleTuples(ctx context.Context, roleID string) ([]client.ClientTupleKey, error)
}

// Processor applies a single claimed work row to OpenFGA and records the outcome.
type Processor struct {
	repo        repository.PermissionWorkRepository
	applier     TupleApplier
	decoder     *listen.Decoder
	metrics     Metrics
	maxAttempts int
	logger      *slog.Logger
	// now is injectable for tests; defaults to time.Now.
	now func() time.Time
}

// NewProcessor constructs a Processor. If metrics is nil a no-op is used.
func NewProcessor(
	repo repository.PermissionWorkRepository,
	applier TupleApplier,
	decoder *listen.Decoder,
	maxAttempts int,
	metrics Metrics,
	logger *slog.Logger,
) *Processor {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &Processor{
		repo:        repo,
		applier:     applier,
		decoder:     decoder,
		metrics:     metrics,
		maxAttempts: maxAttempts,
		logger:      logger,
		now:         time.Now,
	}
}

// ProcessRow decodes a claimed row, applies its operations to OpenFGA
// idempotently, and records the outcome. It never returns an error for a row it
// has resolved (processed, retried or failed); it returns an error only if it
// could not even record the outcome, so the caller can surface it.
func (p *Processor) ProcessRow(ctx context.Context, row permissions.ClaimedRow) error {
	env, err := p.decoder.Decode(row.Payload)
	if err != nil {
		return p.fail(ctx, row, permanent("decode_failed", err))
	}

	if row.CleanupRoleID != nil {
		roleID := *row.CleanupRoleID
		if row.Service != listen.ReservedManagementSlug {
			return p.fail(ctx, row, permanent("invalid_cleanup", fmt.Errorf("unexpected service %q for role cleanup", row.Service)))
		}
		if _, ok := permissions.ParseRoleUUID("role:" + roleID); !ok {
			return p.fail(ctx, row, permanent("invalid_cleanup", fmt.Errorf("invalid cleanup_role_id %q", roleID)))
		}
		isDeleted, err := p.repo.IsRoleDeleted(ctx, roleID)
		if err != nil {
			return p.retryOrFail(ctx, row, "role_lookup_failed", err)
		}
		if !isDeleted {
			return p.fail(ctx, row, permanent("invalid_cleanup", fmt.Errorf("cleanup_role_id %q is not soft-deleted", roleID)))
		}
		return p.processRoleCleanup(ctx, row, roleID)
	}

	writes, deletes, err := tuplesFromEnvelope(env)
	if err != nil {
		return p.fail(ctx, row, err)
	}

	// A role may have been soft-deleted after this work was queued. Convert
	// writes that would recreate its assignments or grants into compensating
	// deletes so the retry cannot resurrect access.
	writes, deletes, err = p.compensateDeletedRoleWrites(ctx, row.Service, writes, deletes)
	if err != nil {
		return p.retryOrFail(ctx, row, "role_lookup_failed", err)
	}

	writes, deletes, err = normalizeTupleBatch(writes, deletes)
	if err != nil {
		return p.fail(ctx, row, err)
	}

	if err := p.applier.ApplyTuples(ctx, writes, deletes); err != nil {
		return p.classifyAndRecord(ctx, row, err)
	}

	// OpenFGA write succeeded. Mirror the change locally and mark processed. A
	// failure here happened after the authorisation change was already applied, so
	// the row stays retryable WITHOUT counting against the retry limit (spec §201):
	// a subsequent idempotent re-apply will re-run bookkeeping safely.
	if err := p.repo.RecordProcessed(ctx, row.ID, row.Service, toModelTuples(writes), toModelDeletes(deletes)); err != nil {
		p.logger.Error("Bookkeeping failed after successful OpenFGA write; row remains retryable",
			"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
			"correlation_id", strOrEmpty(row.CorrelationID), "error", err)
		p.metrics.IncRetry(row.Service)
		return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", err.Error(), false)
	}

	p.logger.Debug("Permission update processed",
		"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
		"correlation_id", strOrEmpty(row.CorrelationID), "writes", len(writes), "deletes", len(deletes))
	p.metrics.IncProcessed(row.Service)
	return nil
}

// processRoleCleanup deletes every tuple that references a soft-deleted role.
// It reads OpenFGA directly so writes applied but not mirrored before a
// bookkeeping failure are still removed.
func (p *Processor) processRoleCleanup(ctx context.Context, row permissions.ClaimedRow, roleID string) error {
	const maxCleanupBatches = 1000
	for range maxCleanupBatches {
		tuples, err := p.applier.ReadRoleTuples(ctx, roleID)
		if err != nil {
			return p.retryOrFail(ctx, row, "cleanup_read_failed", err)
		}
		if len(tuples) == 0 {
			if err := p.repo.DeleteRoleProjection(ctx, roleID); err != nil {
				p.logger.WarnContext(ctx, "Role projection cleanup failed after OpenFGA delete; row remains retryable",
					"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
					"correlation_id", strOrEmpty(row.CorrelationID), "role_id", roleID, "error", err)
				p.metrics.IncRetry(row.Service)
				return p.repo.MarkRetry(ctx, row.ID, "cleanup_projection_failed", err.Error(), false)
			}
			if err := p.repo.RecordProcessed(ctx, row.ID, row.Service, nil, nil); err != nil {
				p.logger.ErrorContext(ctx, "Bookkeeping failed after role cleanup; row remains retryable",
					"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
					"correlation_id", strOrEmpty(row.CorrelationID), "error", err)
				p.metrics.IncRetry(row.Service)
				return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", err.Error(), false)
			}
			p.metrics.IncProcessed(row.Service)
			return nil
		}

		deletes := make([]client.ClientTupleKeyWithoutCondition, 0, len(tuples))
		for _, tuple := range tuples {
			deletes = append(deletes, client.ClientTupleKeyWithoutCondition{
				User:     tuple.User,
				Relation: tuple.Relation,
				Object:   tuple.Object,
			})
		}
		if err := p.applier.ApplyTuples(ctx, nil, deletes); err != nil {
			return p.classifyAndRecord(ctx, row, err)
		}
		p.metrics.IncCleanupBatch(row.Service)
	}
	p.metrics.IncRetry(row.Service)
	return p.repo.MarkRetry(ctx, row.ID, "cleanup_incomplete", fmt.Sprintf("role %s still has tuples after %d batches", roleID, maxCleanupBatches), false)
}

// compensateDeletedRoleWrites converts writes for soft-deleted roles into
// idempotent deletes. Role IDs are checked once per batch.
func (p *Processor) compensateDeletedRoleWrites(ctx context.Context, service string, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
	deleted := make(map[string]bool)
	outWrites := make([]client.ClientTupleKey, 0, len(writes))
	outDeletes := append([]client.ClientTupleKeyWithoutCondition(nil), deletes...)
	for _, w := range writes {
		roleID, ok := managedRoleID(w)
		if !ok {
			outWrites = append(outWrites, w)
			continue
		}
		isDeleted, checked := deleted[roleID]
		if !checked {
			var err error
			isDeleted, err = p.repo.IsRoleDeleted(ctx, roleID)
			if err != nil {
				return nil, nil, err
			}
			deleted[roleID] = isDeleted
		}
		if isDeleted {
			outDeletes = append(outDeletes, client.ClientTupleKeyWithoutCondition{
				User:     w.User,
				Relation: w.Relation,
				Object:   w.Object,
			})
			p.metrics.IncCompensatingDelete(service)
			continue
		}
		outWrites = append(outWrites, w)
	}
	return outWrites, outDeletes, nil
}

type tupleKey struct {
	user     string
	relation string
	object   string
}

// normalizeTupleBatch deduplicates writes/deletes and rejects batches that
// exceed one OpenFGA transaction or contain the same tuple in both sets.
func normalizeTupleBatch(writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
	if len(writes)+len(deletes) > maxTuplesPerWrite {
		return nil, nil, permanent("batch_too_large", fmt.Errorf("tuple batch has %d entries, limit is %d", len(writes)+len(deletes), maxTuplesPerWrite))
	}

	writeSeen := make(map[tupleKey]struct{}, len(writes))
	outWrites := make([]client.ClientTupleKey, 0, len(writes))
	for _, w := range writes {
		key := tupleKey{user: w.User, relation: w.Relation, object: w.Object}
		if _, ok := writeSeen[key]; ok {
			continue
		}
		writeSeen[key] = struct{}{}
		outWrites = append(outWrites, w)
	}

	deleteSeen := make(map[tupleKey]struct{}, len(deletes))
	outDeletes := make([]client.ClientTupleKeyWithoutCondition, 0, len(deletes))
	for _, d := range deletes {
		key := tupleKey{user: d.User, relation: d.Relation, object: d.Object}
		if _, ok := deleteSeen[key]; ok {
			continue
		}
		if _, ok := writeSeen[key]; ok {
			return nil, nil, permanent("invalid_operation", fmt.Errorf("tuple %s %s %s appears in both writes and deletes", key.user, key.relation, key.object))
		}
		deleteSeen[key] = struct{}{}
		outDeletes = append(outDeletes, d)
	}
	return outWrites, outDeletes, nil
}

// managedRoleID returns the canonical role UUID when a write targets a tenant
// role assignment or a role's resource grant.
func managedRoleID(t client.ClientTupleKey) (string, bool) {
	if t.Relation == "assignee" {
		if id, ok := permissions.ParseRoleUUID(t.Object); ok {
			return id, true
		}
	}
	base, rel := permissions.ParseSubject(t.User)
	if rel != nil && *rel == "assignee" {
		return permissions.ParseRoleUUID(base)
	}
	return "", false
}

// tuplesFromEnvelope splits an envelope's operations into OpenFGA write and
// delete tuples. The subject/relation/object are already in "type:id" form and
// were validated at ingestion, so the mapping is 1:1.
func tuplesFromEnvelope(env *messagesv1.PermissionUpdateEnvelope) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
	var (
		writes  []client.ClientTupleKey
		deletes []client.ClientTupleKeyWithoutCondition
	)

	for _, op := range env.GetOperations() {
		if err := permissions.ValidatePersistedObject(op.GetObject()); err != nil {
			return nil, nil, permanent("invalid_operation",
				fmt.Errorf("message %s: %w", env.GetMessageId(), err))
		}
		switch op.GetOp() {
		case messagesv1.PermissionOp_PERMISSION_OP_WRITE:
			writes = append(writes, client.ClientTupleKey{
				User:     op.GetSubject(),
				Relation: op.GetRelation(),
				Object:   op.GetObject(),
			})
		case messagesv1.PermissionOp_PERMISSION_OP_DELETE:
			deletes = append(deletes, client.ClientTupleKeyWithoutCondition{
				User:     op.GetSubject(),
				Relation: op.GetRelation(),
				Object:   op.GetObject(),
			})
		default:
			return nil, nil, permanent("invalid_operation",
				fmt.Errorf("unsupported permission op %v for message %s", op.GetOp(), env.GetMessageId()))
		}
	}
	return writes, deletes, nil
}

// classifyAndRecord decides whether an OpenFGA write error is permanent or
// transient and records the appropriate outcome.
func (p *Processor) classifyAndRecord(ctx context.Context, row permissions.ClaimedRow, err error) error {
	if isTransient(err) {
		return p.retryOrFail(ctx, row, "openfga_write_failed", err)
	}
	// Not classified as transient: treat as permanent (invalid input, business
	// rule violation, impossible mapping) and fail the row.
	return p.fail(ctx, row, permanent("openfga_write_rejected", err))
}

// retryOrFail returns the row for retry if it still has attempts left, otherwise
// moves it to 'failed'. This is the standard transient-failure path.
func (p *Processor) retryOrFail(ctx context.Context, row permissions.ClaimedRow, code string, err error) error {
	if row.AttemptCount+1 >= p.maxAttempts {
		p.logger.Warn("Retry limit exhausted; marking row failed",
			"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
			"correlation_id", strOrEmpty(row.CorrelationID), "attempts", row.AttemptCount+1, "error", err)
		p.metrics.IncPermanentFailure(row.Service, row.MessageID, code)
		return p.repo.MarkFailed(ctx, row.ID, code, err.Error())
	}
	p.logger.Info("Transient processing failure; scheduling retry",
		"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
		"correlation_id", strOrEmpty(row.CorrelationID), "attempt", row.AttemptCount+1, "error", err)
	p.metrics.IncRetry(row.Service)
	return p.repo.MarkRetry(ctx, row.ID, code, err.Error(), true)
}

// fail records a permanent failure: logs, meters, and moves the row to 'failed'.
func (p *Processor) fail(ctx context.Context, row permissions.ClaimedRow, err error) error {
	code := "permanent_failure"
	if perm, ok := permissions.AsPermanent(err); ok {
		code = perm.Code
	}
	p.logger.Error("Permanent processing failure",
		"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
		"correlation_id", strOrEmpty(row.CorrelationID), "code", code, "error", err)
	p.metrics.IncPermanentFailure(row.Service, row.MessageID, code)
	return p.repo.MarkFailed(ctx, row.ID, code, err.Error())
}

// isTransient reports whether an OpenFGA error is worth retrying: server-side 5xx
// that the SDK flags retryable, rate limiting, and any error not recognised as a
// definitive client-side rejection (network/timeouts fall here). Validation and
// authentication errors are treated as permanent.
func isTransient(err error) bool {
	var internal fgaSdk.FgaApiInternalError
	if errors.As(err, &internal) {
		return internal.ShouldRetry()
	}
	var rate fgaSdk.FgaApiRateLimitExceededError
	if errors.As(err, &rate) {
		return true
	}
	var validation fgaSdk.FgaApiValidationError
	if errors.As(err, &validation) {
		return false
	}
	var auth fgaSdk.FgaApiAuthenticationError
	if errors.As(err, &auth) {
		return false
	}
	// Unknown error (connection refused, context deadline, DNS, etc.): transient.
	return true
}

// toModelTuples converts SDK write tuples to the repository's tuple model.
func toModelTuples(writes []client.ClientTupleKey) []permissions.Tuple {
	if len(writes) == 0 {
		return nil
	}
	out := make([]permissions.Tuple, len(writes))
	for i, w := range writes {
		out[i] = permissions.Tuple{Subject: w.User, Relation: w.Relation, Object: w.Object}
	}
	return out
}

// toModelDeletes converts SDK delete tuples to the repository's tuple model.
func toModelDeletes(deletes []client.ClientTupleKeyWithoutCondition) []permissions.Tuple {
	if len(deletes) == 0 {
		return nil
	}
	out := make([]permissions.Tuple, len(deletes))
	for i, d := range deletes {
		out[i] = permissions.Tuple{Subject: d.User, Relation: d.Relation, Object: d.Object}
	}
	return out
}
