// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestBatchCheckRecorder_RecordBatchCheck(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewBatchCheckRecorder(reg)

	m.RecordBatchCheck("ok", 12, 50*time.Millisecond)
	m.RecordBatchCheck("invalid_argument", 51, 2*time.Millisecond)
	m.RecordBatchCheck("openfga_error", 5, 25*time.Millisecond)
	m.RecordBatchCheck("timeout", 3, 100*time.Millisecond)

	for _, res := range []string{"ok", "invalid_argument", "openfga_error", "timeout"} {
		if got := testutil.ToFloat64(m.requestsTotal.WithLabelValues(res)); got != 1 {
			t.Errorf("requestsTotal{%s} = %v, want 1", res, got)
		}
	}

	durSnap := histogramSnapshot(t, m.duration)
	if durSnap.GetSampleCount() != 4 {
		t.Errorf("duration sample count = %d, want 4", durSnap.GetSampleCount())
	}

	// Only executed batches (excluding invalid_argument) are recorded in items histogram.
	itemsSnap := histogramSnapshot(t, m.items)
	if itemsSnap.GetSampleCount() != 3 {
		t.Errorf("items sample count = %d, want 3", itemsSnap.GetSampleCount())
	}
	if got, want := itemsSnap.GetSampleSum(), float64(12+5+3); got != want {
		t.Errorf("items sample sum = %v, want %v", got, want)
	}
}
