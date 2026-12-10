// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"time"

	"github.com/openfga/go-sdk/client"

	"github.com/canonical/authorization-service/internal/integration/openfga"
)

// maxTuplesPerWrite is OpenFGA's maximum combined write+delete batch size per
// Write request.
const maxTuplesPerWrite = 100

// maxOpenFGAWriteBatch is kept as an alias for the same limit.
const maxOpenFGAWriteBatch = maxTuplesPerWrite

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
