// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// ManagementRecorder records ReBAC management API metrics. Cardinality is
// bounded: operation and result are fixed label sets; tenant, role IDs, and
// group IDs are deliberately never used as labels.
type ManagementRecorder struct {
	operationsTotal *prometheus.CounterVec
	operationResult *prometheus.HistogramVec
	payloadInspect  *prometheus.HistogramVec
}

// NewManagementRecorder registers the management-API collectors on reg.
func NewManagementRecorder(reg *prometheus.Registry) *ManagementRecorder {
	m := &ManagementRecorder{
		operationsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "authz_management_operations_total",
			Help: "Total number of ReBAC management operations, by operation and result.",
		}, []string{"operation", "result"}),
		operationResult: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "authz_management_operation_duration_seconds",
			Help:    "Duration of a ReBAC management operation, by operation.",
			Buckets: prometheus.DefBuckets,
		}, []string{"operation"}),
		payloadInspect: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "authz_management_payload_inspection_duration_seconds",
			Help:    "Duration of synchronous OpenFGA payload inspection, by operation.",
			Buckets: prometheus.DefBuckets,
		}, []string{"operation"}),
	}
	reg.MustRegister(m.operationsTotal, m.operationResult, m.payloadInspect)
	return m
}

// IncOperation records a management operation outcome (ok or error).
func (m *ManagementRecorder) IncOperation(operation string, err error) {
	result := "ok"
	if err != nil {
		result = "error"
	}
	m.operationsTotal.WithLabelValues(operation, result).Inc()
}

// ObserveOperation records the duration of a management operation.
func (m *ManagementRecorder) ObserveOperation(operation string, duration time.Duration) {
	m.operationResult.WithLabelValues(operation).Observe(duration.Seconds())
}

// ObservePayloadInspection records the duration of a synchronous payload
// inspection (OpenFGA BatchCheck) for a management operation.
func (m *ManagementRecorder) ObservePayloadInspection(operation string, duration time.Duration) {
	m.payloadInspect.WithLabelValues(operation).Observe(duration.Seconds())
}
