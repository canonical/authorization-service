// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package logging

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel/trace"
)

// TraceHandler wraps an slog.Handler, injecting trace_id/span_id attributes
// from the active OpenTelemetry span (if any) and request_id from context
// (if non-empty and not already supplied in the current attribute scope) into
// every log record it handles, so logs can be correlated with traces and
// requests in Grafana/Tempo.
//
// Because slog attributes added to a Record inside Handle are placed inside any
// currently open group (opened via WithGroup), injected attributes inside a
// grouped handler are qualified by that group, and duplicate suppression for
// request_id considers only attributes bound or logged in the same scope.
type TraceHandler struct {
	handler      slog.Handler
	hasRequestID bool
}

// NewTraceHandler wraps handler with trace/span and request_id correlation.
func NewTraceHandler(handler slog.Handler) *TraceHandler {
	return &TraceHandler{handler: handler}
}

func (h *TraceHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.handler.Enabled(ctx, level)
}

func (h *TraceHandler) Handle(ctx context.Context, r slog.Record) error {
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		r.AddAttrs(
			slog.String("trace_id", sc.TraceID().String()),
			slog.String("span_id", sc.SpanID().String()),
		)
	}
	if reqID := RequestIDFromContext(ctx); reqID != "" && !h.hasRequestID && !recordHasRequestID(r) {
		r.AddAttrs(slog.String("request_id", reqID))
	}
	return h.handler.Handle(ctx, r)
}

func (h *TraceHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &TraceHandler{
		handler:      h.handler.WithAttrs(attrs),
		hasRequestID: h.hasRequestID || attrsHaveRequestID(attrs),
	}
}

func (h *TraceHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	return &TraceHandler{
		handler:      h.handler.WithGroup(name),
		hasRequestID: false,
	}
}

func recordHasRequestID(r slog.Record) bool {
	found := false
	r.Attrs(func(a slog.Attr) bool {
		if attrHasRequestID(a) {
			found = true
			return false
		}
		return true
	})
	return found
}

func attrsHaveRequestID(attrs []slog.Attr) bool {
	for _, a := range attrs {
		if attrHasRequestID(a) {
			return true
		}
	}
	return false
}

func attrHasRequestID(a slog.Attr) bool {
	a.Value = a.Value.Resolve()
	if a.Equal(slog.Attr{}) {
		return false
	}
	if a.Value.Kind() == slog.KindGroup {
		if a.Key == "" {
			return attrsHaveRequestID(a.Value.Group())
		}
		return false
	}
	return a.Key == "request_id"
}
