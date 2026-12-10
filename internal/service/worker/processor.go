// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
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

// SystemRoleEnsurer idempotently materializes built-in tenant system roles.
type SystemRoleEnsurer interface {
	EnsureSystemRoles(ctx context.Context, tenant string) error
}

// ObjectTupleReader reads all mirrored tuples referencing an object in a tenant.
type ObjectTupleReader interface {
	ListTuplesByObject(ctx context.Context, tenant, object string) ([]permissions.Tuple, error)
}

// ProcessorOption configures optional Processor capabilities.
type ProcessorOption func(*Processor)

// WithResourceBackfill enables ResourceLifecycleEvent expansion and cleanup.
func WithResourceBackfill(resRepo repository.ResourceWorkRepository, roleEnsurer SystemRoleEnsurer, tupleReader ObjectTupleReader) ProcessorOption {
	return func(p *Processor) {
		p.resRepo = resRepo
		p.roleEnsurer = roleEnsurer
		p.tupleReader = tupleReader
	}
}

// Processor applies a single claimed work row to OpenFGA and records the outcome.
type Processor struct {
	repo        repository.PermissionWorkRepository
	resRepo     repository.ResourceWorkRepository
	roleEnsurer SystemRoleEnsurer
	tupleReader ObjectTupleReader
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
	opts ...ProcessorOption,
) *Processor {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	p := &Processor{
		repo:        repo,
		applier:     applier,
		decoder:     decoder,
		metrics:     metrics,
		maxAttempts: maxAttempts,
		logger:      logger,
		now:         time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

type tupleKey struct {
	user     string
	relation string
	object   string
}

type tuplePlan struct {
	writes           []client.ClientTupleKey
	deletes          []client.ClientTupleKeyWithoutCondition
	createdResources []permissions.ResourceRecord
	deletedResources []permissions.ResourceRecord
	resourceEventOps []string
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

	if roleID := env.GetCleanupRoleId(); roleID != "" {
		return p.processRoleCleanup(ctx, row, roleID)
	}

	plan, err := p.buildTuplePlan(ctx, env, row.Service)
	if err != nil {
		if permissions.IsPermanent(err) {
			return p.fail(ctx, row, err)
		}
		return p.retryOrFail(ctx, row, "resource_expansion_failed", err)
	}

	// A role may have been soft-deleted after this work was queued. Convert
	// writes that would recreate its assignments or grants into compensating
	// deletes so the retry cannot resurrect access.
	plan.writes, plan.deletes, err = p.compensateDeletedRoleWrites(ctx, row.Service, plan.writes, plan.deletes)
	if err != nil {
		return p.retryOrFail(ctx, row, "role_lookup_failed", err)
	}

	if len(env.GetResourceEvents()) == 0 {
		plan.writes, plan.deletes, err = normalizeTupleBatch(plan.writes, plan.deletes)
	} else {
		plan.writes, plan.deletes, err = deduplicateTupleBatch(plan.writes, plan.deletes)
	}
	if err != nil {
		return p.fail(ctx, row, err)
	}

	if err := p.applier.ApplyTuples(ctx, plan.writes, plan.deletes); err != nil {
		return p.classifyAndRecord(ctx, row, err)
	}

	// OpenFGA write succeeded. Mirror the change locally and mark processed. A
	// failure here happened after the authorisation change was already applied, so
	// the row stays retryable WITHOUT counting against the retry limit (spec §201):
	// a subsequent idempotent re-apply will re-run bookkeeping safely.
	var recordErr error
	if p.resRepo != nil {
		recordErr = p.resRepo.RecordResourceProcessed(
			ctx,
			row.ID,
			row.Service,
			toModelTuples(plan.writes),
			toModelDeletes(plan.deletes),
			plan.createdResources,
			plan.deletedResources,
		)
	} else {
		recordErr = p.repo.RecordProcessed(
			ctx,
			row.ID,
			row.Service,
			toModelTuples(plan.writes),
			toModelDeletes(plan.deletes),
		)
	}
	if recordErr != nil {
		p.logger.Error("Bookkeeping failed after successful OpenFGA write; row remains retryable",
			"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
			"correlation_id", strOrEmpty(row.CorrelationID), "error", recordErr)
		p.metrics.IncRetry(row.Service)
		return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", recordErr.Error(), false)
	}

	p.logger.Debug("Permission update processed",
		"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
		"correlation_id", strOrEmpty(row.CorrelationID),
		"writes", len(plan.writes), "deletes", len(plan.deletes),
		"resource_events", len(plan.resourceEventOps))
	p.metrics.IncProcessed(row.Service)
	for _, op := range plan.resourceEventOps {
		p.metrics.IncResourceEvent(row.Service, op)
	}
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
				return p.retryOrFail(ctx, row, "cleanup_projection_failed", err)
			}
			if err := p.repo.RecordProcessed(ctx, row.ID, row.Service, nil, nil); err != nil {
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
	return p.retryOrFail(ctx, row, "cleanup_incomplete", fmt.Errorf("role %s still has tuples after %d batches", roleID, maxCleanupBatches))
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

// normalizeTupleBatch deduplicates writes/deletes and rejects batches that
// exceed one OpenFGA transaction or contain the same tuple in both sets.
func normalizeTupleBatch(writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
	if len(writes)+len(deletes) > maxTuplesPerWrite {
		return nil, nil, permanent("batch_too_large", fmt.Errorf("tuple batch has %d entries, limit is %d", len(writes)+len(deletes), maxTuplesPerWrite))
	}
	return deduplicateTupleBatch(writes, deletes)
}

// deduplicateTupleBatch deduplicates writes/deletes and rejects batches that
// contain the same tuple in both sets. Used directly when resource backfill
// expansion may exceed maxTuplesPerWrite and be chunked by the applier.
func deduplicateTupleBatch(writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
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

// buildTuplePlan expands an envelope's operations and resource lifecycle events
// into deduplicated OpenFGA writes/deletes and resource catalog updates.
func (p *Processor) buildTuplePlan(ctx context.Context, env *messagesv1.PermissionUpdateEnvelope, service string) (*tuplePlan, error) {

	plan := &tuplePlan{}
	seenWrites := make(map[tupleKey]struct{})
	seenDeletes := make(map[tupleKey]struct{})

	addWrite := func(user, relation, object string) {
		k := tupleKey{user: user, relation: relation, object: object}
		if _, ok := seenWrites[k]; ok {
			return
		}
		seenWrites[k] = struct{}{}
		plan.writes = append(plan.writes, client.ClientTupleKey{
			User:     user,
			Relation: relation,
			Object:   object,
		})
	}
	addDelete := func(user, relation, object string) {
		k := tupleKey{user: user, relation: relation, object: object}
		if _, ok := seenDeletes[k]; ok {
			return
		}
		seenDeletes[k] = struct{}{}
		plan.deletes = append(plan.deletes, client.ClientTupleKeyWithoutCondition{
			User:     user,
			Relation: relation,
			Object:   object,
		})
	}

	for _, op := range env.GetOperations() {
		if err := permissions.ValidatePersistedObject(op.GetObject()); err != nil {
			return nil, permanent("invalid_operation",
				fmt.Errorf("message %s: %w", env.GetMessageId(), err))
		}
		switch op.GetOp() {
		case messagesv1.PermissionOp_PERMISSION_OP_WRITE:
			addWrite(op.GetSubject(), op.GetRelation(), op.GetObject())
		case messagesv1.PermissionOp_PERMISSION_OP_DELETE:
			addDelete(op.GetSubject(), op.GetRelation(), op.GetObject())
		default:
			return nil, permanent("invalid_operation",
				fmt.Errorf("unsupported permission op %v for message %s", op.GetOp(), env.GetMessageId()))
		}
	}

	events := env.GetResourceEvents()
	if len(events) == 0 {
		return plan, nil
	}

	if p.resRepo == nil || p.roleEnsurer == nil || p.tupleReader == nil {
		return nil, permanent("resource_backfill_unconfigured",
			errors.New("resource backfill dependencies are not configured on processor"))
	}

	tenant := env.GetTenant()
	systemRolesEnsured := false
	seenCreated := make(map[string]struct{})
	seenDeleted := make(map[string]struct{})

	for _, ev := range events {
		obj := ev.GetObject()
		objType, objID, ok := strings.Cut(obj, ":")
		if !ok || objType == "" || objID == "" {
			return nil, permanent("invalid_resource_event",
				fmt.Errorf("resource event object %q is not in \"type:id\" form", obj))
		}

		switch ev.GetOp() {
		case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED:
			owns, err := p.resRepo.ServiceOwnsBackfillType(ctx, service, objType)
			if err != nil {
				return nil, fmt.Errorf("check backfill type ownership for %q: %w", objType, err)
			}
			if !owns {
				return nil, permanent("unmapped_resource_type",
					fmt.Errorf("service %q has no backfill mapping for resource type %q", service, objType))
			}

			if !systemRolesEnsured {
				if err := p.roleEnsurer.EnsureSystemRoles(ctx, tenant); err != nil {
					return nil, fmt.Errorf("ensure system roles for tenant %q: %w", tenant, err)
				}
				systemRolesEnsured = true
			}

			grants, err := p.resRepo.ListBackfillGrants(ctx, service, objType, tenant)
			if err != nil {
				return nil, fmt.Errorf("list backfill grants for (%q, %q, %q): %w", service, objType, tenant, err)
			}
			for _, g := range grants {
				addWrite("role:"+g.RoleID+"#assignee", g.Relation, obj)
			}

			if _, exists := seenCreated[obj]; !exists {
				seenCreated[obj] = struct{}{}
				plan.createdResources = append(plan.createdResources, permissions.ResourceRecord{
					Tenant:     tenant,
					Service:    service,
					ObjectType: objType,
					ObjectID:   objID,
				})
			}
			plan.resourceEventOps = append(plan.resourceEventOps, "created")

		case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED:
			ownsType, err := p.resRepo.ServiceOwnsBackfillType(ctx, service, objType)
			if err != nil {
				return nil, fmt.Errorf("check backfill type ownership for %q: %w", objType, err)
			}
			if !ownsType {
				ownsRes, err := p.resRepo.ServiceOwnsResource(ctx, tenant, service, objType, objID)
				if err != nil {
					return nil, fmt.Errorf("check resource ownership for %q: %w", obj, err)
				}
				if !ownsRes {
					return nil, permanent("unauthorized_resource_type",
						fmt.Errorf("service %q is not authorized to delete resource %q", service, obj))
				}
			}

			tuples, err := p.tupleReader.ListTuplesByObject(ctx, tenant, obj)
			if err != nil {
				return nil, fmt.Errorf("list tuples for object %q: %w", obj, err)
			}
			for _, t := range tuples {
				addDelete(t.Subject, t.Relation, t.Object)
			}

			if _, exists := seenDeleted[obj]; !exists {
				seenDeleted[obj] = struct{}{}
				plan.deletedResources = append(plan.deletedResources, permissions.ResourceRecord{
					Tenant:     tenant,
					Service:    service,
					ObjectType: objType,
					ObjectID:   objID,
				})
			}
			plan.resourceEventOps = append(plan.resourceEventOps, "deleted")

		default:
			return nil, permanent("invalid_resource_event",
				fmt.Errorf("unsupported resource event op %v for message %s", ev.GetOp(), env.GetMessageId()))
		}
	}

	return plan, nil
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
