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

// TupleApplier applies a batch of tuple writes and deletes to OpenFGA. The
// application must be idempotent (duplicate writes and missing deletes are not
// errors). It is an interface so the Processor's mapping, classification and
// bookkeeping logic can be unit-tested without the OpenFGA SDK; openFGAApplier is
// the production implementation.
type TupleApplier interface {
	ApplyTuples(ctx context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error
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
	plan, err := p.buildTuplePlan(ctx, row)
	if err != nil {
		if permissions.IsPermanent(err) {
			return p.fail(ctx, row, err)
		}
		return p.retryOrFail(ctx, row, "resource_expansion_failed", err)
	}

	// A role may have been soft-deleted after this work was queued. Drop writes
	// that would recreate its assignments or grants; deletes still run so the
	// cleanup converges.
	plan.writes, err = p.dropWritesForDeletedRoles(ctx, plan.writes)
	if err != nil {
		return p.retryOrFail(ctx, row, "role_lookup_failed", err)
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

// dropWritesForDeletedRoles removes assignee/grant writes whose role has been
// soft-deleted. Role IDs are checked once per batch.
func (p *Processor) dropWritesForDeletedRoles(ctx context.Context, writes []client.ClientTupleKey) ([]client.ClientTupleKey, error) {
	deleted := make(map[string]bool)
	out := make([]client.ClientTupleKey, 0, len(writes))
	for _, w := range writes {
		roleID, ok := managedRoleID(w)
		if !ok {
			out = append(out, w)
			continue
		}
		isDeleted, checked := deleted[roleID]
		if !checked {
			var err error
			isDeleted, err = p.repo.IsRoleDeleted(ctx, roleID)
			if err != nil {
				return nil, err
			}
			deleted[roleID] = isDeleted
		}
		if isDeleted {
			continue
		}
		out = append(out, w)
	}
	return out, nil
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

// buildTuples decodes the stored envelope and splits its operations into OpenFGA
// write and delete tuples. The subject/relation/object are already in "type:id"
// form and were validated at ingestion, so the mapping is 1:1.
func (p *Processor) buildTuples(row permissions.ClaimedRow) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition, error) {
	env, err := p.decoder.Decode(row.Payload)
	if err != nil {
		return nil, nil, permanent("decode_failed", err)
	}

	var writes []client.ClientTupleKey
	var deletes []client.ClientTupleKeyWithoutCondition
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
		}
	}
	return writes, deletes, nil
}

// buildTuplePlan decodes the stored envelope and expands its operations and
// resource lifecycle events into deduplicated OpenFGA writes/deletes and
// resource catalog updates.
func (p *Processor) buildTuplePlan(ctx context.Context, row permissions.ClaimedRow) (*tuplePlan, error) {
	env, err := p.decoder.Decode(row.Payload)
	if err != nil {
		return nil, permanent("decode_failed", err)
	}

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
			owns, err := p.resRepo.ServiceOwnsBackfillType(ctx, row.Service, objType)
			if err != nil {
				return nil, fmt.Errorf("check backfill type ownership for %q: %w", objType, err)
			}
			if !owns {
				return nil, permanent("unmapped_resource_type",
					fmt.Errorf("service %q has no backfill mapping for resource type %q", row.Service, objType))
			}

			if !systemRolesEnsured {
				if err := p.roleEnsurer.EnsureSystemRoles(ctx, tenant); err != nil {
					return nil, fmt.Errorf("ensure system roles for tenant %q: %w", tenant, err)
				}
				systemRolesEnsured = true
			}

			grants, err := p.resRepo.ListBackfillGrants(ctx, row.Service, objType, tenant)
			if err != nil {
				return nil, fmt.Errorf("list backfill grants for (%q, %q, %q): %w", row.Service, objType, tenant, err)
			}
			for _, g := range grants {
				addWrite("role:"+g.RoleID+"#assignee", g.Relation, obj)
			}

			if _, exists := seenCreated[obj]; !exists {
				seenCreated[obj] = struct{}{}
				plan.createdResources = append(plan.createdResources, permissions.ResourceRecord{
					Tenant:     tenant,
					Service:    row.Service,
					ObjectType: objType,
					ObjectID:   objID,
				})
			}
			plan.resourceEventOps = append(plan.resourceEventOps, "created")

		case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED:
			ownsType, err := p.resRepo.ServiceOwnsBackfillType(ctx, row.Service, objType)
			if err != nil {
				return nil, fmt.Errorf("check backfill type ownership for %q: %w", objType, err)
			}
			if !ownsType {
				ownsRes, err := p.resRepo.ServiceOwnsResource(ctx, tenant, row.Service, objType, objID)
				if err != nil {
					return nil, fmt.Errorf("check resource ownership for %q: %w", obj, err)
				}
				if !ownsRes {
					return nil, permanent("unauthorized_resource_type",
						fmt.Errorf("service %q is not authorized to delete resource %q", row.Service, obj))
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
					Service:    row.Service,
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
