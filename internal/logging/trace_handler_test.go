// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

func newTestLogger() (*slog.Logger, *bytes.Buffer) {
	var buf bytes.Buffer
	handler := NewTraceHandler(slog.NewJSONHandler(&buf, nil))
	return slog.New(handler), &buf
}

func decodeLogLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var m map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &m))
	return m
}

func TestTraceHandler_Handle_NoActiveSpan(t *testing.T) {
	logger, buf := newTestLogger()
	logger.InfoContext(context.Background(), "hello")

	entry := decodeLogLine(t, buf)
	assert.NotContains(t, entry, "trace_id")
	assert.NotContains(t, entry, "span_id")
}

func TestTraceHandler_Handle_WithActiveSpan(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	tracer := tp.Tracer("test")

	ctx, span := tracer.Start(context.Background(), "test-span")
	defer span.End()

	logger, buf := newTestLogger()
	logger.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, span.SpanContext().TraceID().String(), entry["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), entry["span_id"])
}

func TestTraceHandler_WithAttrs_PreservesTraceBridge(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	tracer := tp.Tracer("test")

	ctx, span := tracer.Start(context.Background(), "test-span")
	defer span.End()

	logger, buf := newTestLogger()
	scoped := logger.With("service", "authz")
	scoped.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "authz", entry["service"])
	assert.Equal(t, span.SpanContext().TraceID().String(), entry["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), entry["span_id"])
}

func TestTraceHandler_WithGroup_PreservesTraceBridge(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	tracer := tp.Tracer("test")

	ctx, span := tracer.Start(context.Background(), "test-span")
	defer span.End()

	logger, buf := newTestLogger()
	grouped := logger.WithGroup("http").With("method", "GET")
	grouped.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	require.Contains(t, entry, "http")
	group, ok := entry["http"].(map[string]any)
	require.True(t, ok)
	// trace_id/span_id are added via r.AddAttrs, so like any attribute logged
	// after WithGroup they nest under the open group rather than top-level.
	assert.Equal(t, "GET", group["method"])
	assert.Equal(t, span.SpanContext().TraceID().String(), group["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), group["span_id"])
}

func countJSONKeys(t *testing.T, raw []byte, targetKey string) int {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('{'), tok)
	return countJSONObjectKeys(t, dec, targetKey)
}

func countJSONObjectKeys(t *testing.T, dec *json.Decoder, targetKey string) int {
	t.Helper()
	count := 0
	for dec.More() {
		keyTok, err := dec.Token()
		require.NoError(t, err)
		key, ok := keyTok.(string)
		require.True(t, ok)
		if key == targetKey {
			count++
		}
		valTok, err := dec.Token()
		require.NoError(t, err)
		if delim, isDelim := valTok.(json.Delim); isDelim {
			switch delim {
			case '{':
				_ = skipJSONObject(t, dec)
			case '[':
				_ = skipJSONArray(t, dec)
			}
		}
	}
	endTok, err := dec.Token()
	require.NoError(t, err)
	require.Equal(t, json.Delim('}'), endTok)
	return count
}

func skipJSONObject(t *testing.T, dec *json.Decoder) int {
	t.Helper()
	for dec.More() {
		_, err := dec.Token()
		require.NoError(t, err)
		valTok, err := dec.Token()
		require.NoError(t, err)
		if delim, isDelim := valTok.(json.Delim); isDelim {
			switch delim {
			case '{':
				_ = skipJSONObject(t, dec)
			case '[':
				_ = skipJSONArray(t, dec)
			}
		}
	}
	_, err := dec.Token()
	require.NoError(t, err)
	return 0
}

func skipJSONArray(t *testing.T, dec *json.Decoder) int {
	t.Helper()
	for dec.More() {
		valTok, err := dec.Token()
		require.NoError(t, err)
		if delim, isDelim := valTok.(json.Delim); isDelim {
			switch delim {
			case '{':
				_ = skipJSONObject(t, dec)
			case '[':
				_ = skipJSONArray(t, dec)
			}
		}
	}
	_, err := dec.Token()
	require.NoError(t, err)
	return 0
}

func TestTraceHandler_Handle_RequestIDOnly(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := ContextWithRequestID(context.Background(), "req-only-123")
	logger.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "req-only-123", entry["request_id"])
	assert.NotContains(t, entry, "trace_id")
	assert.NotContains(t, entry, "span_id")
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_Handle_BothRequestIDAndTrace(t *testing.T) {
	tp := sdktrace.NewTracerProvider()
	defer func() { _ = tp.Shutdown(context.Background()) }()
	tracer := tp.Tracer("test")

	ctx, span := tracer.Start(ContextWithRequestID(context.Background(), "req-both-456"), "test-span")
	defer span.End()

	logger, buf := newTestLogger()
	logger.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "req-both-456", entry["request_id"])
	assert.Equal(t, span.SpanContext().TraceID().String(), entry["trace_id"])
	assert.Equal(t, span.SpanContext().SpanID().String(), entry["span_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_Handle_UnsetOrEmptyContextRequestID(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := ContextWithRequestID(context.Background(), "")
	logger.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.NotContains(t, entry, "request_id")
	assert.Equal(t, 0, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_Handle_ExplicitRecordRequestIDWinsWithoutDuplicate(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := ContextWithRequestID(context.Background(), "req-ctx")
	logger.InfoContext(ctx, "hello", "request_id", "req-explicit")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "req-explicit", entry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_Handle_ExplicitEmptyRecordRequestIDSuppressesContext(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := ContextWithRequestID(context.Background(), "req-ctx")
	logger.InfoContext(ctx, "hello", "request_id", "")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "", entry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_WithAttrs_BoundRequestIDSuppressesContext(t *testing.T) {
	logger, buf := newTestLogger()
	bound := logger.With("request_id", "req-bound")
	ctx := ContextWithRequestID(context.Background(), "req-ctx")
	bound.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "req-bound", entry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))

	// Immutability: original logger must not have hasRequestID set.
	buf.Reset()
	logger.InfoContext(ctx, "hello-base")
	baseEntry := decodeLogLine(t, buf)
	assert.Equal(t, "req-ctx", baseEntry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_WithGroup_EmptyGroupPreservesBoundState(t *testing.T) {
	logger, buf := newTestLogger()
	bound := logger.With("request_id", "req-bound").WithGroup("")
	ctx := ContextWithRequestID(context.Background(), "req-ctx")
	bound.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "req-bound", entry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
}

func TestTraceHandler_WithGroup_BoundInsideGroupDoesNotCountAsTopLevel(t *testing.T) {
	logger, buf := newTestLogger()
	// An inline group attribute or grouped logger should not suppress top-level logger.
	withGroupAttr := logger.With(slog.Group("http", slog.String("request_id", "grouped-id")))
	ctx := ContextWithRequestID(context.Background(), "top-ctx-id")
	withGroupAttr.InfoContext(ctx, "hello")

	entry := decodeLogLine(t, buf)
	assert.Equal(t, "top-ctx-id", entry["request_id"])
	assert.Equal(t, 1, countJSONKeys(t, buf.Bytes(), "request_id"))
	httpGroup, ok := entry["http"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "grouped-id", httpGroup["request_id"])
}

func TestTraceHandler_WithGroup_SuppressesWithinSameGroupScopeAndNestedGroups(t *testing.T) {
	logger, buf := newTestLogger()
	ctx := ContextWithRequestID(context.Background(), "ctx-req")

	// Logger inside group "http" without bound request_id injects it into "http".
	grouped := logger.WithGroup("http")
	grouped.InfoContext(ctx, "in-group")
	entry := decodeLogLine(t, buf)
	httpGroup, ok := entry["http"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ctx-req", httpGroup["request_id"])

	// Binding request_id inside "http" suppresses injection in "http".
	buf.Reset()
	groupedBound := grouped.With("request_id", "http-bound")
	groupedBound.InfoContext(ctx, "in-group-bound")
	entry = decodeLogLine(t, buf)
	httpGroup, ok = entry["http"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "http-bound", httpGroup["request_id"])

	// Opening a nested group "nested" under groupedBound enters a new scope where
	// "nested.request_id" is not bound, while "http.request_id" remains "http-bound".
	buf.Reset()
	nested := groupedBound.WithGroup("nested").With("step", "auth")
	nested.InfoContext(ctx, "in-nested")
	entry = decodeLogLine(t, buf)
	httpGroup, ok = entry["http"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "http-bound", httpGroup["request_id"])
	nestedGroup, ok := httpGroup["nested"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "ctx-req", nestedGroup["request_id"])
}

func TestTraceHandler_ConcurrentDerivedLoggers(t *testing.T) {
	var mu sync.Mutex
	var buf bytes.Buffer
	syncWriter := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})

	base := slog.New(NewTraceHandler(slog.NewJSONHandler(syncWriter, nil)))
	const workers = 16
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			ctx := ContextWithRequestID(context.Background(), "ctx-req")
			l1 := base.With("worker", id)
			l1.InfoContext(ctx, "msg1")
			l2 := l1.With("request_id", "bound-req")
			l2.InfoContext(ctx, "msg2")
			l3 := l2.WithGroup("grp")
			l3.InfoContext(ctx, "msg3", "request_id", "rec-req")
		}(i)
	}
	wg.Wait()

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	require.Len(t, lines, workers*3)
	for _, line := range lines {
		assert.Equal(t, 1, countJSONKeys(t, line, "request_id"))
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
