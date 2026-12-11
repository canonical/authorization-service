// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuleIngestRecorder(t *testing.T) {
	reg := prometheus.NewRegistry()
	rec := NewRuleIngestRecorder(reg)

	rec.RecordRuleIngest("applied", 25*time.Millisecond)
	rec.RecordRuleIngest("skipped", 5*time.Millisecond)

	families, err := reg.Gather()
	require.NoError(t, err)

	var foundTotal, foundDuration bool
	for _, mf := range families {
		switch mf.GetName() {
		case "authz_rule_ingest_total":
			foundTotal = true
			require.Len(t, mf.GetMetric(), 2)
			for _, metric := range mf.GetMetric() {
				require.Len(t, metric.GetLabel(), 1)
				assert.Equal(t, "result", metric.GetLabel()[0].GetName())
			}
		case "authz_rule_ingest_duration_seconds":
			foundDuration = true
			require.Len(t, mf.GetMetric(), 2)
			for _, metric := range mf.GetMetric() {
				require.Len(t, metric.GetLabel(), 1)
				assert.Equal(t, "result", metric.GetLabel()[0].GetName())
			}
		}
	}
	assert.True(t, foundTotal, "authz_rule_ingest_total should be registered")
	assert.True(t, foundDuration, "authz_rule_ingest_duration_seconds should be registered")
}
