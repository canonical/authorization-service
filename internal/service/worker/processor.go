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

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
)

// maxExpandedWritesPerWorkRow caps the total writes produced by a
// resource-event work row so an unbounded CREATED fan-out cannot exhaust worker
// memory or issue arbitrarily many OpenFGA write chunks. DELETED object cleanup
// is drained in bounded pages and is not subject to this cap.
const maxExpandedWritesPerWorkRow = 10000

// maxObjectDeleteBatches bounds how many 100-tuple pages a single claim drains
// for a DELETED resource before yielding via MarkRetry(..., false) so huge
// object deletes remain resumable without starving other work rows.
const maxObjectDeleteBatches = 1000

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
// tuples that reference a role or an object. The application must be idempotent
// (duplicate writes and missing deletes are not errors). It is an interface so
// the Processor's mapping, classification and bookkeeping logic can be
// unit-tested without the OpenFGA SDK; openFGAApplier is the production
// implementation.
type TupleApplier interface {
	ApplyTuples(ctx context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error
	ReadRoleTuples(ctx context.Context, roleID string) ([]client.ClientTupleKey, error)
	ReadObjectTuples(ctx context.Context, object string) ([]client.ClientTupleKey, error)
	ReadGroupSubjectTuples(ctx context.Context, groupID string) ([]client.ClientTupleKey, error)
}

// SystemRoleEnsurer idempotently materializes built-in tenant system roles.
type SystemRoleEnsurer interface {
	EnsureSystemRoles(ctx context.Context, tenant string) error
}

// ProcessorOption configures optional Processor capabilities.
type ProcessorOption func(*Processor)

// WithResourceBackfill enables ResourceLifecycleEvent expansion and cleanup.
func WithResourceBackfill(resRepo repository.ResourceWorkRepository, roleEnsurer SystemRoleEnsurer) ProcessorOption {
	return func(p *Processor) {
		p.resRepo = resRepo
		p.roleEnsurer = roleEnsurer
	}
}

// Processor applies a single claimed work row to OpenFGA and records the outcome.
type Processor struct {
	repo        repository.PermissionWorkRepository
	resRepo     repository.ResourceWorkRepository
	roleEnsurer SystemRoleEnsurer
	applier     TupleApplier
	decoder     *listen.Decoder
	metrics     Metrics
	maxAttempts int
	logger      *slog.Logger
	// now is injectable for tests; defaults to time.Now.
	now func() time.Time
	// maxDeleteBatches bounds paged DELETED object cleanup per claim; defaults
	// to maxObjectDeleteBatches.
	maxDeleteBatches int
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
		repo:             repo,
		applier:          applier,
		decoder:          decoder,
		metrics:          metrics,
		maxAttempts:      maxAttempts,
		logger:           logger,
		now:              time.Now,
		maxDeleteBatches: maxObjectDeleteBatches,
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
	writes            []client.ClientTupleKey
	deletes           []client.ClientTupleKeyWithoutCondition
	createdResources  []permissions.ResourceRecord
	deletedResources  []permissions.ResourceRecord
	purgeBeforeWrites []permissions.ResourceRecord
	resourceEventOps  []string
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
		if err == nil && len(plan.writes) > maxExpandedWritesPerWorkRow {
			err = permanent("batch_too_large", fmt.Errorf("expanded write batch has %d tuples; maximum allowed is %d",
				len(plan.writes), maxExpandedWritesPerWorkRow))
		}
	}
	if err != nil {
		return p.fail(ctx, row, err)
	}

	// Step 1: Drain pre-existing tuples for both [DELETED, CREATED] objects
	// (purgeBeforeWrites) and final DELETED objects (deletedResources) BEFORE
	// applying envelope writes, sharing a single per-row page budget. Writes
	// targeting any final DELETED object were already dropped during folding,
	// so draining first prevents yielding rows from re-applying envelope writes
	// on resume and bounds total drain work per claim across all objects.
	remainingDeleteBatches := p.maxDeleteBatches
	if remainingDeleteBatches <= 0 {
		remainingDeleteBatches = maxObjectDeleteBatches
	}
	for _, rec := range plan.purgeBeforeWrites {
		done, err := p.drainObjectTuples(ctx, row, rec.ObjectType, rec.ObjectID, &remainingDeleteBatches)
		if err != nil || !done {
			return err
		}
	}
	for _, rec := range plan.deletedResources {
		done, err := p.drainObjectTuples(ctx, row, rec.ObjectType, rec.ObjectID, &remainingDeleteBatches)
		if err != nil || !done {
			return err
		}
	}

	// Step 2: Apply envelope writes and explicit deletes in <= maxTuplesPerWrite
	// chunks, mirroring each committed chunk to PostgreSQL before moving on.
	// The final chunk commits RecordResourceProcessed with createdResources and
	// deletedResources (1 OpenFGA call + 1 PG tx for <=100 tuples).
	if p.resRepo == nil {
		if err := p.applier.ApplyTuples(ctx, plan.writes, plan.deletes); err != nil {
			return p.classifyAndRecord(ctx, row, err)
		}
		if recordErr := p.repo.RecordProcessed(
			ctx,
			row.ID,
			row.Service,
			toModelTuples(plan.writes),
			toModelDeletes(plan.deletes),
		); recordErr != nil {
			p.logger.ErrorContext(ctx, "Bookkeeping failed after successful OpenFGA write; row remains retryable",
				"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
				"correlation_id", strOrEmpty(row.CorrelationID), "error", recordErr)
			p.metrics.IncRetry(row.Service)
			return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", recordErr.Error(), false)
		}
	} else if len(plan.writes)+len(plan.deletes) <= maxTuplesPerWrite {
		if len(plan.writes)+len(plan.deletes) > 0 {
			if err := p.applier.ApplyTuples(ctx, plan.writes, plan.deletes); err != nil {
				return p.classifyAndRecord(ctx, row, err)
			}
		}
		if recordErr := p.resRepo.RecordResourceProcessed(
			ctx,
			row.ID,
			row.Service,
			toModelTuples(plan.writes),
			toModelDeletes(plan.deletes),
			plan.createdResources,
			plan.deletedResources,
		); recordErr != nil {
			p.logger.ErrorContext(ctx, "Bookkeeping failed after successful OpenFGA write; row remains retryable",
				"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
				"correlation_id", strOrEmpty(row.CorrelationID), "error", recordErr)
			p.metrics.IncRetry(row.Service)
			return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", recordErr.Error(), false)
		}
	} else {
		mirroredCreated := make(map[string]struct{}, len(plan.createdResources))
		chunks := splitTupleChunks(plan.writes, plan.deletes, maxTuplesPerWrite)
		for i, chunk := range chunks {
			if err := p.applier.ApplyTuples(ctx, chunk.writes, chunk.deletes); err != nil {
				return p.classifyAndRecord(ctx, row, err)
			}

			var recordErr error
			if i < len(chunks)-1 {
				chunkCreated := createdResourcesForWrites(plan.createdResources, chunk.writes, mirroredCreated)
				recordErr = p.resRepo.MirrorResourceChunk(
					ctx,
					row.ID,
					row.Service,
					toModelTuples(chunk.writes),
					toModelDeletes(chunk.deletes),
					chunkCreated,
				)
				if recordErr == nil {
					for _, rec := range chunkCreated {
						mirroredCreated[rec.ObjectType+":"+rec.ObjectID] = struct{}{}
					}
				}
			} else {
				remainingCreated := remainingCreatedResources(plan.createdResources, mirroredCreated)
				recordErr = p.resRepo.RecordResourceProcessed(
					ctx,
					row.ID,
					row.Service,
					toModelTuples(chunk.writes),
					toModelDeletes(chunk.deletes),
					remainingCreated,
					plan.deletedResources,
				)
			}
			if recordErr != nil {
				p.logger.ErrorContext(ctx, "Bookkeeping failed after successful OpenFGA chunk write; row remains retryable",
					"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
					"correlation_id", strOrEmpty(row.CorrelationID), "chunk", i+1, "total_chunks", len(chunks), "error", recordErr)
				p.metrics.IncRetry(row.Service)
				return p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", recordErr.Error(), false)
			}
		}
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

// drainObjectTuples deletes every OpenFGA tuple referencing (objType, objID)
// in bounded maxTuplesPerWrite pages using the row's shared remainingBatches
// budget, mirroring each deleted page to PostgreSQL before reading the next
// page. Reading OpenFGA directly matches processRoleCleanup so tuples applied
// before a prior bookkeeping failure are still removed. For deleted groups, it
// also drains subject-side tuples where the group acts as group:<id>#member.
// After OpenFGA returns empty, it sweeps stale mirror rows via
// DeleteObjectTuples. It returns (true, nil) when no tuples remain; on error
// or batch-limit yield it records the row outcome and returns (false, recordErr).
func (p *Processor) drainObjectTuples(ctx context.Context, row permissions.ClaimedRow, objType, objID string, remainingBatches *int) (bool, error) {
	obj := objType + ":" + objID
	pagesDrained := 0

	done, err := p.drainTuplePages(
		ctx,
		row,
		func(ctx context.Context) ([]client.ClientTupleKey, error) {
			return p.applier.ReadObjectTuples(ctx, obj)
		},
		"object",
		obj,
		remainingBatches,
		&pagesDrained,
	)
	if err != nil || !done {
		return done, err
	}

	// For deleted groups, also drain subject-side tuples where the group acts
	// as group:<id>#member. These share the same remainingBatches budget.
	if objType == "group" {
		done, err := p.drainTuplePages(
			ctx,
			row,
			func(ctx context.Context) ([]client.ClientTupleKey, error) {
				return p.applier.ReadGroupSubjectTuples(ctx, objID)
			},
			"subject",
			obj,
			remainingBatches,
			&pagesDrained,
		)
		if err != nil || !done {
			return done, err
		}
		if sweepErr := p.resRepo.DeleteGroupSubjectTuples(ctx, objID); sweepErr != nil {
			p.logger.ErrorContext(ctx, "Mirror sweep failed after OpenFGA group subject drain; row remains retryable",
				"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
				"correlation_id", strOrEmpty(row.CorrelationID), "object", obj, "error", sweepErr)
			p.metrics.IncRetry(row.Service)
			return false, p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", sweepErr.Error(), false)
		}
	}

	if sweepErr := p.resRepo.DeleteObjectTuples(ctx, objType, objID); sweepErr != nil {
		p.logger.ErrorContext(ctx, "Mirror sweep failed after OpenFGA object drain; row remains retryable",
			"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
			"correlation_id", strOrEmpty(row.CorrelationID), "object", obj, "error", sweepErr)
		p.metrics.IncRetry(row.Service)
		return false, p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", sweepErr.Error(), false)
	}

	return true, nil
}

func (p *Processor) drainTuplePages(
	ctx context.Context,
	row permissions.ClaimedRow,
	readFn func(context.Context) ([]client.ClientTupleKey, error),
	kind, obj string,
	remainingBatches, pagesDrained *int,
) (bool, error) {
	transientCode := "object_delete_read_failed"
	permanentCode := "object_delete_read_rejected"
	incompleteCode := "object_delete_incomplete"
	incompleteMsg := fmt.Sprintf("object %s still has tuples after reaching per-claim delete batch limit", obj)
	mirrorLogMsg := "Bookkeeping failed after successful OpenFGA object delete page; row remains retryable"
	if kind == "subject" {
		transientCode = "group_subject_delete_read_failed"
		permanentCode = "group_subject_delete_read_rejected"
		incompleteCode = "group_subject_delete_incomplete"
		incompleteMsg = fmt.Sprintf("group subject %s still has tuples after reaching per-claim delete batch limit", obj)
		mirrorLogMsg = "Bookkeeping failed after successful OpenFGA group subject delete page; row remains retryable"
	}
	for {
		tuples, err := readFn(ctx)
		if err != nil {
			if isTransient(err) {
				return false, p.retryOrFail(ctx, row, transientCode, err)
			}
			return false, p.fail(ctx, row, permanent(permanentCode, err))
		}
		if len(tuples) == 0 {
			return true, nil
		}
		if *remainingBatches <= 0 {
			p.metrics.IncRetry(row.Service)
			return false, p.repo.MarkRetry(ctx, row.ID, incompleteCode, incompleteMsg, false)
		}

		pageDeletes := make([]client.ClientTupleKeyWithoutCondition, 0, len(tuples))
		for _, t := range tuples {
			pageDeletes = append(pageDeletes, client.ClientTupleKeyWithoutCondition{
				User:     t.User,
				Relation: t.Relation,
				Object:   t.Object,
			})
		}
		if err := p.applier.ApplyTuples(ctx, nil, pageDeletes); err != nil {
			return false, p.classifyAndRecord(ctx, row, err)
		}
		*pagesDrained++
		if recordErr := p.resRepo.MirrorResourceChunk(
			ctx,
			row.ID,
			row.Service,
			nil,
			toModelDeletes(pageDeletes),
			nil,
		); recordErr != nil {
			p.logger.ErrorContext(ctx, mirrorLogMsg,
				"service", row.Service, "message_id", row.MessageID, "row_id", row.ID,
				"correlation_id", strOrEmpty(row.CorrelationID), "object", obj, "page", *pagesDrained, "error", recordErr)
			p.metrics.IncRetry(row.Service)
			return false, p.repo.MarkRetry(ctx, row.ID, "bookkeeping_failed", recordErr.Error(), false)
		}
		*remainingBatches--
	}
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
	removeDelete := func(k tupleKey) {
		if _, ok := seenDeletes[k]; !ok {
			return
		}
		delete(seenDeletes, k)
		filtered := plan.deletes[:0]
		for _, d := range plan.deletes {
			if (tupleKey{user: d.User, relation: d.Relation, object: d.Object}) != k {
				filtered = append(filtered, d)
			}
		}
		plan.deletes = filtered
	}
	// dropWritesForDeletedResource removes queued writes targeting the deleted
	// object and, for groups, queued writes where the deleted group is the #member subject.
	dropWritesForDeletedResource := func(object string) {
		subjectPrefix := ""
		if typ, _, ok := strings.Cut(object, ":"); ok && typ == "group" {
			subjectPrefix = object + "#member"
		}
		filtered := plan.writes[:0]
		for _, w := range plan.writes {
			if w.Object == object {
				delete(seenWrites, tupleKey{user: w.User, relation: w.Relation, object: w.Object})
				continue
			}
			if subjectPrefix != "" && w.User == subjectPrefix {
				delete(seenWrites, tupleKey{user: w.User, relation: w.Relation, object: w.Object})
				continue
			}
			filtered = append(filtered, w)
		}
		plan.writes = filtered
	}
	foldWrite := func(user, relation, object string) {
		removeDelete(tupleKey{user: user, relation: relation, object: object})
		addWrite(user, relation, object)
	}

	for _, op := range env.GetOperations() {
		if err := permissions.ValidatePersistedTuple(op.GetRelation(), op.GetObject()); err != nil {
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

	if p.resRepo == nil || p.roleEnsurer == nil {
		return nil, permanent("resource_backfill_unconfigured",
			errors.New("resource backfill dependencies are not configured on processor"))
	}

	tenant := env.GetTenant()
	systemRolesEnsured := false

	type resourceOutcome struct {
		record  permissions.ResourceRecord
		created bool
	}
	resourceOrder := make([]string, 0, len(events))
	resourceOutcomes := make(map[string]resourceOutcome, len(events))
	sawDelete := make(map[string]bool, len(events))
	setResourceOutcome := func(obj, objType, objID string, created bool) {
		if _, seen := resourceOutcomes[obj]; !seen {
			resourceOrder = append(resourceOrder, obj)
		}
		resourceOutcomes[obj] = resourceOutcome{
			record: permissions.ResourceRecord{
				Tenant:     tenant,
				Service:    service,
				ObjectType: objType,
				ObjectID:   objID,
			},
			created: created,
		}
	}

	for _, ev := range events {
		obj := ev.GetObject()
		objType, objID, ok := strings.Cut(obj, ":")
		if !ok || objType == "" || objID == "" {
			return nil, permanent("invalid_resource_event",
				fmt.Errorf("resource event object %q is not in \"type:id\" form", obj))
		}
		if err := permissions.ValidatePersistedTuple("", obj); err != nil {
			return nil, permanent("invalid_resource_event", err)
		}

		switch ev.GetOp() {
		case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED:
			owns, err := p.resRepo.ServiceOwnsBackfillType(ctx, service, objType)
			if err != nil {
				return nil, fmt.Errorf("check backfill type ownership for %q: %w", objType, err)
			}
			if !owns {
				p.logger.WarnContext(ctx, "Skipping CREATED resource event with no backfill mapping",
					"service", service, "tenant", tenant, "object_type", objType, "object", obj,
					"message_id", env.GetMessageId())
				plan.resourceEventOps = append(plan.resourceEventOps, "created_unmapped_skipped")
				continue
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
				foldWrite("role:"+g.RoleID+"#assignee", g.Relation, obj)
				if len(plan.writes) > maxExpandedWritesPerWorkRow {
					return nil, permanent("batch_too_large", fmt.Errorf("expanded write batch exceeds maximum of %d tuples",
						maxExpandedWritesPerWorkRow))
				}
			}

			setResourceOutcome(obj, objType, objID, true)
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

			// Drop any pending writes from earlier operations or CREATED events on
			// this object in the same envelope so a trailing DELETED leaves no
			// live tuples in OpenFGA. Pre-existing mirrored tuples are drained in
			// bounded pages during ProcessRow rather than loaded all at once here.
			dropWritesForDeletedResource(obj)
			sawDelete[obj] = true

			setResourceOutcome(obj, objType, objID, false)
			plan.resourceEventOps = append(plan.resourceEventOps, "deleted")

		default:
			return nil, permanent("invalid_resource_event",
				fmt.Errorf("unsupported resource event op %v for message %s", ev.GetOp(), env.GetMessageId()))
		}
	}

	for _, obj := range resourceOrder {
		outcome := resourceOutcomes[obj]
		if outcome.created {
			if sawDelete[obj] {
				plan.purgeBeforeWrites = append(plan.purgeBeforeWrites, outcome.record)
			}
			plan.createdResources = append(plan.createdResources, outcome.record)
		} else {
			plan.deletedResources = append(plan.deletedResources, outcome.record)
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

type tupleChunk struct {
	writes  []client.ClientTupleKey
	deletes []client.ClientTupleKeyWithoutCondition
}

// splitTupleChunks partitions writes and deletes into sequential chunks of at
// most limit combined tuples.
func splitTupleChunks(writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition, limit int) []tupleChunk {
	var chunks []tupleChunk
	for len(writes) > 0 || len(deletes) > 0 {
		wCount := min(len(writes), limit)
		dCount := min(len(deletes), limit-wCount)
		chunks = append(chunks, tupleChunk{
			writes:  writes[:wCount],
			deletes: deletes[:dCount],
		})
		writes = writes[wCount:]
		deletes = deletes[dCount:]
	}
	return chunks
}

// createdResourcesForWrites returns resources in created that are referenced by
// writes and have not yet been mirrored in an earlier chunk.
func createdResourcesForWrites(created []permissions.ResourceRecord, writes []client.ClientTupleKey, mirrored map[string]struct{}) []permissions.ResourceRecord {
	if len(created) == 0 || len(writes) == 0 {
		return nil
	}
	touched := make(map[string]struct{}, len(created))
	for _, w := range writes {
		touched[w.Object] = struct{}{}
	}
	var out []permissions.ResourceRecord
	for _, rec := range created {
		key := rec.ObjectType + ":" + rec.ObjectID
		if _, done := mirrored[key]; done {
			continue
		}
		if _, ok := touched[key]; ok {
			out = append(out, rec)
		}
	}
	return out
}

// remainingCreatedResources returns resources in created not yet mirrored in
// earlier chunks.
func remainingCreatedResources(created []permissions.ResourceRecord, mirrored map[string]struct{}) []permissions.ResourceRecord {
	if len(created) == 0 {
		return nil
	}
	var out []permissions.ResourceRecord
	for _, rec := range created {
		key := rec.ObjectType + ":" + rec.ObjectID
		if _, done := mirrored[key]; done {
			continue
		}
		out = append(out, rec)
	}
	return out
}
