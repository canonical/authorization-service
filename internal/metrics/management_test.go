// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestManagementRecorder_Registration(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewManagementRecorder(reg)

	m.IncOperation("list_roles", nil)
	m.IncOperation("grant_user_permissions", errors.New("denied"))
	m.ObserveOperation("list_roles", 3*time.Millisecond)
	m.ObservePayloadInspection("grant_user_permissions", 7*time.Millisecond)

	if got := testutil.ToFloat64(m.operationsTotal.WithLabelValues("list_roles", "ok")); got != 1 {
		t.Errorf("operationsTotal{list_roles,ok} = %v, want 1", got)
	}
	if got := testutil.ToFloat64(m.operationsTotal.WithLabelValues("grant_user_permissions", "error")); got != 1 {
		t.Errorf("operationsTotal{grant_user_permissions,error} = %v, want 1", got)
	}

	if snap := histogramSnapshot(t, m.operationResult.WithLabelValues("list_roles")); snap.GetSampleCount() != 1 {
		t.Errorf("operationResult{list_roles} sample count = %d, want 1", snap.GetSampleCount())
	}
	if snap := histogramSnapshot(t, m.payloadInspect.WithLabelValues("grant_user_permissions")); snap.GetSampleCount() != 1 {
		t.Errorf("payloadInspect{grant_user_permissions} sample count = %d, want 1", snap.GetSampleCount())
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
		"authz_management_operations_total",
		"authz_management_operation_duration_seconds",
		"authz_management_payload_inspection_duration_seconds",
	} {
		if !found[name] {
			t.Errorf("expected metric %q to be registered on reg", name)
		}
	}
}
