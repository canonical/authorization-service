// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// RuleIngestRecorder records Prometheus metrics for dynamic route rule ingestion.
// Cardinality is bounded: result is one of applied, skipped, validated, invalid,
// or error. Caller-supplied service slugs are not used as labels.
type RuleIngestRecorder struct {
	ingestTotal    *prometheus.CounterVec
	ingestDuration *prometheus.HistogramVec
}

// NewRuleIngestRecorder registers rule ingestion collectors on reg.
func NewRuleIngestRecorder(reg *prometheus.Registry) *RuleIngestRecorder {
	ingestTotal := prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "authz_rule_ingest_total",
			Help: "Total number of dynamic rule ingestion requests partitioned by result.",
		},
		[]string{"result"},
	)
	ingestDuration := prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "authz_rule_ingest_duration_seconds",
			Help:    "Duration of dynamic rule ingestion requests in seconds.",
			Buckets: prometheus.DefBuckets,
		},
		[]string{"result"},
	)

	reg.MustRegister(ingestTotal, ingestDuration)

	return &RuleIngestRecorder{
		ingestTotal:    ingestTotal,
		ingestDuration: ingestDuration,
	}
}

// RecordRuleIngest records the outcome and duration of a rule ingestion request.
func (m *RuleIngestRecorder) RecordRuleIngest(result string, duration time.Duration) {
	m.ingestTotal.WithLabelValues(result).Inc()
	m.ingestDuration.WithLabelValues(result).Observe(duration.Seconds())
}
