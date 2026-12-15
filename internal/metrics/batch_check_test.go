// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestBatchCheckRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewBatchCheckRecorder(reg)

	m.ObserveOpenFGACheck(40 * time.Millisecond)
	m.ObserveOpenFGACheck(60 * time.Millisecond)

	fgaSnap := histogramSnapshot(t, m.openFGACheckTime)
	if fgaSnap.GetSampleCount() != 2 {
		t.Errorf("openFGACheckTime sample count = %d, want 2", fgaSnap.GetSampleCount())
	}

	m.RecordBatchItems(3, 2, 1)
	m.RecordBatchItems(1, 0, 0)

	itemsSnap := histogramSnapshot(t, m.items)
	if itemsSnap.GetSampleCount() != 2 {
		t.Errorf("items sample count = %d, want 2", itemsSnap.GetSampleCount())
	}
	if got, want := itemsSnap.GetSampleSum(), float64(7); got != want {
		t.Errorf("items sample sum = %v, want %v", got, want)
	}

	if got := testutil.ToFloat64(m.itemsTotal.WithLabelValues("allowed")); got != 4 {
		t.Errorf("itemsTotal{allowed} = %v, want 4", got)
	}
	if got := testutil.ToFloat64(m.itemsTotal.WithLabelValues("denied")); got != 2 {
		t.Errorf("itemsTotal{denied} = %v, want 2", got)
	}
	if got := testutil.ToFloat64(m.itemsTotal.WithLabelValues("error")); got != 1 {
		t.Errorf("itemsTotal{error} = %v, want 1", got)
	}

	m.IncBackendError("timeout")
	m.IncBackendError("canceled")
	m.IncBackendError("invalid_argument")
	m.IncBackendError("openfga_error")

	for _, reason := range []string{"timeout", "canceled", "invalid_argument", "openfga_error"} {
		if got := testutil.ToFloat64(m.backendErrorsTotal.WithLabelValues(reason)); got != 1 {
			t.Errorf("backendErrorsTotal{%s} = %v, want 1", reason, got)
		}
	}
}
