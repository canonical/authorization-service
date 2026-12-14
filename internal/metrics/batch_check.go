// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// BatchCheckRecorder implements authz.BatchCheckMetrics. Cardinality is
// bounded: result is a small fixed enum ("ok", "invalid_argument",
// "openfga_error", "timeout"), never raw request data.
type BatchCheckRecorder struct {
	requestsTotal *prometheus.CounterVec
	duration      prometheus.Histogram
	items         prometheus.Histogram
}

// NewBatchCheckRecorder registers the AuthorizationCheckService BatchCheck
// collectors on reg.
func NewBatchCheckRecorder(reg *prometheus.Registry) *BatchCheckRecorder {
	m := &BatchCheckRecorder{
		requestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "authz_batch_check_requests_total",
			Help: "Total number of AuthorizationCheckService BatchCheck calls, by result.",
		}, []string{"result"}),
		duration: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "authz_batch_check_duration_seconds",
			Help:    "Duration of AuthorizationCheckService BatchCheck calls in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
		items: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "authz_batch_check_items",
			Help:    "Number of check items per AuthorizationCheckService BatchCheck call.",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 40, 50},
		}),
	}
	reg.MustRegister(m.requestsTotal, m.duration, m.items)
	return m
}

// RecordBatchCheck implements authz.BatchCheckMetrics.
func (m *BatchCheckRecorder) RecordBatchCheck(result string, itemCount int, duration time.Duration) {
	m.requestsTotal.WithLabelValues(result).Inc()
	m.duration.Observe(duration.Seconds())
	if itemCount > 0 && result != "invalid_argument" {
		m.items.Observe(float64(itemCount))
	}
}
