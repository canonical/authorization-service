// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestProcessorRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewProcessorRecorder(reg)

	m.IncProcessed("dummy")
	m.IncRetry("dummy")
	m.IncPermanentFailure("dummy", "msg-id-ignored", "decode_failed")
	m.IncCleanupBatch("authorization-service")
	m.IncCompensatingDelete("authorization-service")
	m.IncResourceEvent("dummy", "created")
	m.IncResourceEvent("dummy", "deleted")

	if got := testutil.ToFloat64(m.processedTotal.WithLabelValues("dummy")); got != 1 {
		t.Errorf("processedTotal{dummy} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.retriedTotal.WithLabelValues("dummy")); got != 1 {
		t.Errorf("retriedTotal{dummy} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.failuresTotal.WithLabelValues("dummy", "decode_failed")); got != 1 {
		t.Errorf("failuresTotal{dummy,decode_failed} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.cleanupBatchesTotal.WithLabelValues("authorization-service")); got != 1 {
		t.Errorf("cleanupBatchesTotal{authorization-service} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.compensatingDeletesTot.WithLabelValues("authorization-service")); got != 1 {
		t.Errorf("compensatingDeletesTot{authorization-service} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.resourceEventsTotal.WithLabelValues("dummy", "created")); got != 1 {
		t.Errorf("resourceEventsTotal{dummy,created} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.resourceEventsTotal.WithLabelValues("dummy", "deleted")); got != 1 {
		t.Errorf("resourceEventsTotal{dummy,deleted} = %v, want 1", got)
	}

	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	found := map[string]bool{}
	for _, f := range families {
		found[f.GetName()] = true
	}
	for _, name := range []string{
		"authz_worker_processed_total",
		"authz_worker_retried_total",
		"authz_worker_permanent_failures_total",
		"authz_worker_cleanup_batches_total",
		"authz_worker_compensating_deletes_total",
		"authz_worker_resource_events_total",
	} {
		if !found[name] {
			t.Errorf("expected metric %q to be registered on reg", name)
		}
	}
}

func TestWorkerLoopRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewWorkerLoopRecorder(reg)

	m.ObserveBatchClaimed(25)
	m.ObserveRowDuration(50 * time.Millisecond)

	batchSnap := histogramSnapshot(t, m.batchClaimed)
	if batchSnap.GetSampleCount() != 1 {
		t.Errorf("batchClaimed sample count = %d, want 1", batchSnap.GetSampleCount())
	}
	if got, want := batchSnap.GetSampleSum(), 25.0; got != want {
		t.Errorf("batchClaimed sample sum = %v, want %v", got, want)
	}

	rowSnap := histogramSnapshot(t, m.rowDuration)
	if rowSnap.GetSampleCount() != 1 {
		t.Errorf("rowDuration sample count = %d, want 1", rowSnap.GetSampleCount())
	}
}

func TestReaperRecorder_ObserveReclaim(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewReaperRecorder(reg)

	m.ObserveReclaim(3, 10*time.Millisecond)
	m.ObserveReclaim(2, 20*time.Millisecond)

	if got := testutil.ToFloat64(m.reclaimedTotal); got != 5 {
		t.Errorf("reclaimedTotal = %v, want 5", got)
	}

	snap := histogramSnapshot(t, m.reclaimDuration)
	if snap.GetSampleCount() != 2 {
		t.Errorf("reclaimDuration sample count = %d, want 2", snap.GetSampleCount())
	}
}

func TestReaperRecorder_SetLastRunTimestamp(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewReaperRecorder(reg)

	before := time.Now().Unix()
	m.SetLastRunTimestamp()
	after := time.Now().Unix()

	got := testutil.ToFloat64(m.lastRunSeconds)
	if got < float64(before) || got > float64(after) {
		t.Errorf("lastRunSeconds = %v, want within [%d, %d]", got, before, after)
	}
	if math.IsNaN(got) {
		t.Error("lastRunSeconds is NaN")
	}
}

func TestApplierRecorder_ObserveChunkWrite(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewApplierRecorder(reg)

	m.ObserveChunkWrite(100, nil, 15*time.Millisecond)
	m.ObserveChunkWrite(20, errors.New("boom"), 5*time.Millisecond)

	if got := testutil.ToFloat64(m.chunksTotal.WithLabelValues("ok")); got != 1 {
		t.Errorf("chunksTotal{ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.chunksTotal.WithLabelValues("error")); got != 1 {
		t.Errorf("chunksTotal{error} = %v, want 1", got)
	}

	sizeSnap := histogramSnapshot(t, m.chunkSize)
	if sizeSnap.GetSampleCount() != 2 {
		t.Errorf("chunkSize sample count = %d, want 2", sizeSnap.GetSampleCount())
	}
	if got, want := sizeSnap.GetSampleSum(), 120.0; got != want {
		t.Errorf("chunkSize sample sum = %v, want %v", got, want)
	}

	durSnap := histogramSnapshot(t, m.chunkDuration.WithLabelValues("ok"))
	if durSnap.GetSampleCount() != 1 {
		t.Errorf("chunkDuration{ok} sample count = %d, want 1", durSnap.GetSampleCount())
	}
}
