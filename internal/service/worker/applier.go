// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"fmt"
	"sync"
	"time"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"

	"github.com/canonical/authorization-service/internal/integration/openfga"
)

// maxTuplesPerWrite is OpenFGA's maximum combined write+delete batch size per
// Write request.
const maxTuplesPerWrite = 100

// openFGAApplier is the production TupleApplier: it issues transactional Writes
// to OpenFGA carrying the batch of writes and deletes for one work row. Batches
// are split to stay within OpenFGA's per-write tuple limit.
//
// Idempotency is delegated to the server via the conflict options: duplicate
// writes and missing deletes are ignored rather than erroring, so re-processing
// the same logical event (on retry or stale-row reclaim) never produces an
// inconsistent tuple state. The authorization model ID is specified explicitly,
// as recommended for consistency and performance.
type openFGAApplier struct {
	fga     openfga.OpenFGAClientInterface
	modelID string
	metrics ApplierMetrics

	typesMu     sync.Mutex
	modelTypes  []fgaSdk.TypeDefinition
	modelLoaded bool
}

// NewOpenFGAApplier constructs the production TupleApplier with no-op metrics.
func NewOpenFGAApplier(fga openfga.OpenFGAClientInterface, modelID string) TupleApplier {
	return NewOpenFGAApplierWithMetrics(fga, modelID, nil)
}

// NewOpenFGAApplierWithMetrics constructs the production TupleApplier with
// chunk write instrumentation. If metrics is nil a no-op is used.
func NewOpenFGAApplierWithMetrics(fga openfga.OpenFGAClientInterface, modelID string, metrics ApplierMetrics) TupleApplier {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &openFGAApplier{fga: fga, modelID: modelID, metrics: metrics}
}

// ApplyTuples applies the batch to OpenFGA in bounded chunks. An empty batch is
// a no-op.
func (a *openFGAApplier) ApplyTuples(ctx context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error {
	for len(writes) > 0 || len(deletes) > 0 {
		writeCount := min(len(writes), maxTuplesPerWrite)
		deleteCount := min(len(deletes), maxTuplesPerWrite-writeCount)
		if err := a.writeBatch(ctx, writes[:writeCount], deletes[:deleteCount]); err != nil {
			return err
		}
		writes = writes[writeCount:]
		deletes = deletes[deleteCount:]
	}
	return nil
}

// ReadRoleTuples returns up to maxTuplesPerWrite tuples that reference the role
// as an assignment object or as a grant subject. The caller repeats the read
// after each delete batch until it returns empty.
func (a *openFGAApplier) ReadRoleTuples(ctx context.Context, roleID string) ([]client.ClientTupleKey, error) {
	roleObject := "role:" + roleID
	roleSubject := roleObject + "#assignee"

	tuples, err := a.readTuples(ctx, client.ClientReadRequest{Object: &roleObject}, maxTuplesPerWrite)
	if err != nil {
		return nil, err
	}
	if len(tuples) == maxTuplesPerWrite {
		return tuples, nil
	}

	objectTypes, err := a.subjectGrantObjectTypes(ctx, "role", "role", "assignee")
	if err != nil {
		return nil, err
	}
	return a.readSubjectTuples(ctx, tuples, roleSubject, objectTypes)
}

// ReadObjectTuples returns up to maxTuplesPerWrite tuples in OpenFGA
// referencing object ("type:id") across all subjects and relations.
func (a *openFGAApplier) ReadObjectTuples(ctx context.Context, object string) ([]client.ClientTupleKey, error) {
	return a.readTuples(ctx, client.ClientReadRequest{
		Object: &object,
	}, maxTuplesPerWrite)
}

// ReadGroupSubjectTuples returns up to maxTuplesPerWrite tuples in OpenFGA
// where the group acts as a subject (group:<id>#member) across all object types
// that accept group#member. The caller repeats the read after each delete batch
// until it returns empty.
func (a *openFGAApplier) ReadGroupSubjectTuples(ctx context.Context, groupID string) ([]client.ClientTupleKey, error) {
	groupSubject := "group:" + groupID + "#member"

	objectTypes, err := a.subjectGrantObjectTypes(ctx, "", "group", "member")
	if err != nil {
		return nil, err
	}
	return a.readSubjectTuples(ctx, make([]client.ClientTupleKey, 0, maxTuplesPerWrite), groupSubject, objectTypes)
}

func (a *openFGAApplier) readSubjectTuples(ctx context.Context, tuples []client.ClientTupleKey, subject string, objectTypes []string) ([]client.ClientTupleKey, error) {
	for _, objectType := range objectTypes {
		remaining := maxTuplesPerWrite - len(tuples)
		if remaining <= 0 {
			break
		}
		prefix := objectType + ":"
		grants, err := a.readTuples(ctx, client.ClientReadRequest{
			User:   &subject,
			Object: &prefix,
		}, remaining)
		if err != nil {
			return nil, err
		}
		tuples = append(tuples, grants...)
	}
	return tuples, nil
}

// subjectGrantObjectTypes returns the OpenFGA object types in the configured
// model (excluding skipType) that accept subjType#subjRel as a subject. The
// underlying authorization model is fetched once and cached under typesMu.
func (a *openFGAApplier) subjectGrantObjectTypes(ctx context.Context, skipType, subjType, subjRel string) ([]string, error) {
	typeDefs, err := a.loadModelTypeDefinitions(ctx)
	if err != nil {
		return nil, err
	}
	var types []string
	for _, td := range typeDefs {
		t := td.GetType()
		if t == skipType || !typeAcceptsSubject(td, subjType, subjRel) {
			continue
		}
		types = append(types, t)
	}
	return types, nil
}

func (a *openFGAApplier) loadModelTypeDefinitions(ctx context.Context) ([]fgaSdk.TypeDefinition, error) {
	a.typesMu.Lock()
	if a.modelLoaded {
		defs := a.modelTypes
		a.typesMu.Unlock()
		return defs, nil
	}
	a.typesMu.Unlock()

	modelID := a.modelID
	req := a.fga.ReadAuthorizationModel(ctx)
	if modelID != "" {
		req = req.Options(client.ClientReadAuthorizationModelOptions{
			AuthorizationModelId: &modelID,
		})
	}
	resp, err := a.fga.ReadAuthorizationModelExecute(req)
	if err != nil {
		return nil, fmt.Errorf("read authorization model for cleanup: %w", err)
	}

	model := resp.GetAuthorizationModel()
	defs := model.GetTypeDefinitions()
	a.typesMu.Lock()
	a.modelTypes = defs
	a.modelLoaded = true
	a.typesMu.Unlock()
	return defs, nil
}

// typeAcceptsSubject reports whether any relation on td accepts subjType#subjRel.
// When metadata is absent (synthetic unit-test fixtures), any relation-bearing type matches.
func typeAcceptsSubject(td fgaSdk.TypeDefinition, subjType, subjRel string) bool {
	if len(td.GetRelations()) == 0 {
		return false
	}
	meta, ok := td.GetMetadataOk()
	if !ok || meta == nil {
		return true
	}
	for _, rm := range meta.GetRelations() {
		for _, drut := range rm.GetDirectlyRelatedUserTypes() {
			if drut.GetType() == subjType && drut.GetRelation() == subjRel {
				return true
			}
		}
	}
	return false
}
func (a *openFGAApplier) readTuples(ctx context.Context, request client.ClientReadRequest, limit int) ([]client.ClientTupleKey, error) {
	if limit <= 0 {
		return nil, nil
	}
	pageSize := int32(limit)
	readReq := a.fga.Read(ctx).
		Options(client.ClientReadOptions{PageSize: &pageSize}).
		Body(request)
	resp, err := a.fga.ReadExecute(readReq)
	if err != nil {
		return nil, err
	}

	tuples := make([]client.ClientTupleKey, 0, len(resp.GetTuples()))
	for _, tuple := range resp.GetTuples() {
		key := tuple.GetKey()
		tuples = append(tuples, client.ClientTupleKey{
			User:     key.GetUser(),
			Relation: key.GetRelation(),
			Object:   key.GetObject(),
		})
	}
	return tuples, nil
}

func (a *openFGAApplier) writeBatch(ctx context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error {
	modelID := a.modelID
	req := a.fga.Write(ctx).
		Body(client.ClientWriteRequest{Writes: writes, Deletes: deletes}).
		Options(client.ClientWriteOptions{
			AuthorizationModelId: &modelID,
			Conflict: client.ClientWriteConflictOptions{
				OnDuplicateWrites: client.CLIENT_WRITE_REQUEST_ON_DUPLICATE_WRITES_IGNORE,
				OnMissingDeletes:  client.CLIENT_WRITE_REQUEST_ON_MISSING_DELETES_IGNORE,
			},
		})

	start := time.Now()
	_, err := a.fga.WriteExecute(req)
	a.metrics.ObserveChunkWrite(len(writes)+len(deletes), err, time.Since(start))
	return err
}
