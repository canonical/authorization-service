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

	totalByResult := make(map[string]float64)
	durationCountByResult := make(map[string]uint64)
	for _, mf := range families {
		switch mf.GetName() {
		case "authz_rule_ingest_total":
			require.Len(t, mf.GetMetric(), 2)
			for _, metric := range mf.GetMetric() {
				require.Len(t, metric.GetLabel(), 1)
				assert.Equal(t, "result", metric.GetLabel()[0].GetName())
				totalByResult[metric.GetLabel()[0].GetValue()] = metric.GetCounter().GetValue()
			}
		case "authz_rule_ingest_duration_seconds":
			require.Len(t, mf.GetMetric(), 2)
			for _, metric := range mf.GetMetric() {
				require.Len(t, metric.GetLabel(), 1)
				assert.Equal(t, "result", metric.GetLabel()[0].GetName())
				durationCountByResult[metric.GetLabel()[0].GetValue()] = metric.GetHistogram().GetSampleCount()
			}
		}
	}
	assert.Equal(t, map[string]float64{"applied": 1, "skipped": 1}, totalByResult)
	assert.Equal(t, map[string]uint64{"applied": 1, "skipped": 1}, durationCountByResult)
}
