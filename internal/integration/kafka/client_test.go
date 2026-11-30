// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package kafka

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"sync"
	"testing"
	"time"

	kafka "github.com/segmentio/kafka-go"
)

func testClient() *Client {
	return &Client{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// TestHandleWithRetry_RetriesUntilSuccess verifies a transient failure is retried
// in place (same message) until the handler eventually succeeds.
func TestHandleWithRetry_RetriesUntilSuccess(t *testing.T) {
	c := testClient()

	var calls int
	handler := func(_ context.Context, _ kafka.Message) error {
		calls++
		if calls < 3 {
			return errors.New("transient")
		}
		return nil
	}

	err := c.handleWithRetry(context.Background(), handler, kafka.Message{})
	if err != nil {
		t.Fatalf("expected nil after success, got %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 attempts, got %d", calls)
	}
}

// TestHandleWithRetry_StopsOnContextCancel verifies retry stops (without treating
// the message as handled) when the context is cancelled mid-backoff.
func TestHandleWithRetry_StopsOnContextCancel(t *testing.T) {
	c := testClient()

	ctx, cancel := context.WithCancel(context.Background())
	handler := func(_ context.Context, _ kafka.Message) error {
		return errors.New("always transient")
	}

	// Cancel shortly after starting so the first backoff wait is interrupted.
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	err := c.handleWithRetry(ctx, handler, kafka.Message{})
	if err == nil {
		t.Fatal("expected context error, got nil")
	}
}

// TestHandleWithRetry_SuccessFirstTry verifies no retry when the handler succeeds
// immediately.
func TestHandleWithRetry_SuccessFirstTry(t *testing.T) {
	c := testClient()

	var calls int
	handler := func(_ context.Context, _ kafka.Message) error {
		calls++
		return nil
	}

	if err := c.handleWithRetry(context.Background(), handler, kafka.Message{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 attempt, got %d", calls)
	}
}

type kafkaCtxCaptureHandler struct {
	mu   sync.Mutex
	ctxs []context.Context
	recs []slog.Record
}

func (h *kafkaCtxCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *kafkaCtxCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctxs = append(h.ctxs, ctx)
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *kafkaCtxCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *kafkaCtxCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestKafka_ContextLogging(t *testing.T) {
	type ctxKey struct{}
	h := &kafkaCtxCaptureHandler{}
	logger := slog.New(h)

	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), ctxKey{}, "kafka-ctx-99"))
	defer cancel()

	if err := EnsureTopics(ctx, []string{"127.0.0.1:9092"}, nil, logger); err != nil {
		t.Fatalf("EnsureTopics empty specs failed: %v", err)
	}

	c := &Client{logger: logger}
	attempts := 0
	_ = c.handleWithRetry(ctx, func(_ context.Context, _ kafka.Message) error {
		attempts++
		if attempts == 1 {
			return errors.New("transient")
		}
		return nil
	}, kafka.Message{Topic: "t"})

	noop := NewNoopClient(logger)
	cancel()
	if err := noop.Consume(ctx, nil); err != nil {
		t.Fatalf("NoopClient.Consume failed: %v", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ctxs) < 3 {
		t.Fatalf("expected at least 3 log records, got %d", len(h.ctxs))
	}
	for i, c := range h.ctxs {
		if got, _ := c.Value(ctxKey{}).(string); got != "kafka-ctx-99" {
			t.Errorf("record %d (%q) logged without context: got %q, want %q", i, h.recs[i].Message, got, "kafka-ctx-99")
		}
	}
}

func TestEnsureTopics_ValidationAndCancellation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if err := EnsureTopics(context.Background(), nil, []TopicSpec{{Name: "t1"}}, logger); err == nil {
		t.Fatal("expected error for empty brokers, got nil")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err = EnsureTopics(ctx, []string{ln.Addr().String()}, []TopicSpec{{Name: "permissions.svc", NumPartitions: 0, ReplicationFactor: 0}}, logger)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error when parent context is cancelled, got nil")
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("expected fast failure on cancelled context, took %v", elapsed)
	}
}

func TestEnsureTopics_StalledBrokerHonorsDeadline(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	var accepted []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	// Also close accepted sockets after 1s as a safety net so a RED test fails instead of hanging forever.
	safetyTimer := time.AfterFunc(1200*time.Millisecond, func() {
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})
	defer safetyTimer.Stop()

	start := time.Now()
	err = EnsureTopics(ctx, []string{ln.Addr().String()}, []TopicSpec{{Name: "permissions.svc", NumPartitions: 1, ReplicationFactor: 1}}, logger)
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected error against stalled broker, got nil")
	}
	if elapsed >= 800*time.Millisecond {
		t.Errorf("EnsureTopics ignored context deadline during controller lookup; took %v (want < 800ms)", elapsed)
	}
}

func TestEnsureTopics_UnreachableBrokerFailsFast(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	start := time.Now()
	err = EnsureTopics(context.Background(), []string{addr}, []TopicSpec{{Name: "permissions.svc"}}, logger)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error against closed broker port, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("expected fast failure against closed port, took %v", elapsed)
	}
}
