// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// BatchCheckRecorder implements authz.BatchCheckMetrics. Cardinality is
// bounded: outcome and reason are small fixed enums, never raw request data.
// RPC-level request counts and latencies are recorded by GRPCMetrics.
type BatchCheckRecorder struct {
	openFGACheckTime   prometheus.Histogram
	items              prometheus.Histogram
	itemsTotal         *prometheus.CounterVec
	backendErrorsTotal *prometheus.CounterVec
}

// NewBatchCheckRecorder registers the AuthorizationCheckService BatchCheck
// collectors on reg.
func NewBatchCheckRecorder(reg *prometheus.Registry) *BatchCheckRecorder {
	m := &BatchCheckRecorder{
		openFGACheckTime: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "authz_batch_check_openfga_duration_seconds",
			Help:    "Duration of the OpenFGA BatchCheck call in seconds.",
			Buckets: prometheus.DefBuckets,
		}),
		items: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "authz_batch_check_items",
			Help:    "Number of check items per AuthorizationCheckService BatchCheck call.",
			Buckets: []float64{1, 2, 5, 10, 20, 30, 40, 50},
		}),
		itemsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "authz_batch_check_items_total",
			Help: "Total number of evaluated BatchCheck items, by outcome.",
		}, []string{"outcome"}),
		backendErrorsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "authz_batch_check_backend_errors_total",
			Help: "Total number of failed OpenFGA BatchCheck backend calls, by reason.",
		}, []string{"reason"}),
	}
	reg.MustRegister(m.openFGACheckTime, m.items, m.itemsTotal, m.backendErrorsTotal)
	return m
}

// ObserveOpenFGACheck implements authz.BatchCheckMetrics.
func (m *BatchCheckRecorder) ObserveOpenFGACheck(duration time.Duration) {
	m.openFGACheckTime.Observe(duration.Seconds())
}

// RecordBatchItems implements authz.BatchCheckMetrics.
func (m *BatchCheckRecorder) RecordBatchItems(allowed, denied, errCount int) {
	total := allowed + denied + errCount
	if total > 0 {
		m.items.Observe(float64(total))
	}
	if allowed > 0 {
		m.itemsTotal.WithLabelValues("allowed").Add(float64(allowed))
	}
	if denied > 0 {
		m.itemsTotal.WithLabelValues("denied").Add(float64(denied))
	}
	if errCount > 0 {
		m.itemsTotal.WithLabelValues("error").Add(float64(errCount))
	}
}

// IncBackendError implements authz.BatchCheckMetrics.
func (m *BatchCheckRecorder) IncBackendError(reason string) {
	m.backendErrorsTotal.WithLabelValues(reason).Inc()
}
