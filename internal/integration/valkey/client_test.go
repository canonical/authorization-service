// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package valkey

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

type valkeyCtxCaptureHandler struct {
	mu   sync.Mutex
	ctxs []context.Context
	recs []slog.Record
}

func (h *valkeyCtxCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *valkeyCtxCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctxs = append(h.ctxs, ctx)
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *valkeyCtxCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *valkeyCtxCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestClient_ContextLogging(t *testing.T) {
	type ctxKey struct{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	h := &valkeyCtxCaptureHandler{}
	logger := slog.New(h)
	rdb := redis.NewClient(&redis.Options{
		Addr:         addr,
		DialTimeout:  50 * time.Millisecond,
		ReadTimeout:  50 * time.Millisecond,
		WriteTimeout: 50 * time.Millisecond,
		MaxRetries:   -1,
	})
	t.Cleanup(func() { _ = rdb.Close() })

	c := &Client{client: rdb, logger: logger}
	ctx := context.WithValue(context.Background(), ctxKey{}, "valkey-req-77")

	_, _ = c.Get(ctx, "k1")
	_ = c.Set(ctx, "k1", "v1", time.Minute)
	_ = c.Delete(ctx, "k1")
	_, _ = c.Exists(ctx, "k1")
	_, _ = c.SetNX(ctx, "k1", "v1", time.Minute)
	_ = c.Expire(ctx, "k1", time.Minute)
	_ = c.HSet(ctx, "h1", "f1", "v1")
	_, _ = c.HGet(ctx, "h1", "f1")
	_, _ = c.HGetAll(ctx, "h1")

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ctxs) != 9 {
		t.Fatalf("expected 9 error log records, got %d", len(h.ctxs))
	}
	for i, loggedCtx := range h.ctxs {
		if got, _ := loggedCtx.Value(ctxKey{}).(string); got != "valkey-req-77" {
			t.Errorf("record %d (%q) logged without request context: got %q, want %q", i, h.recs[i].Message, got, "valkey-req-77")
		}
	}
}

func TestNoopClient_ContextLoggingAndBehavior(t *testing.T) {
	type ctxKey struct{}
	h := &valkeyCtxCaptureHandler{}
	logger := slog.New(h)
	noop := NewNoopClient(logger)

	ctx := context.WithValue(context.Background(), ctxKey{}, "noop-valkey-88")

	if err := noop.Set(ctx, "k1", "v1", time.Minute); err != nil {
		t.Fatalf("Set failed: %v", err)
	}
	val, err := noop.Get(ctx, "k1")
	if err != nil || val != "v1" {
		t.Fatalf("Get = (%q, %v), want (\"v1\", nil)", val, err)
	}
	exists, err := noop.Exists(ctx, "k1")
	if err != nil || !exists {
		t.Fatalf("Exists = (%v, %v), want (true, nil)", exists, err)
	}
	ok, err := noop.SetNX(ctx, "k1", "v2", time.Minute)
	if err != nil || ok {
		t.Fatalf("SetNX existing key = (%v, %v), want (false, nil)", ok, err)
	}
	if err := noop.Expire(ctx, "k1", time.Minute); err != nil {
		t.Fatalf("Expire failed: %v", err)
	}
	if err := noop.HSet(ctx, "h1", "f1", "hv1"); err != nil {
		t.Fatalf("HSet failed: %v", err)
	}
	hval, err := noop.HGet(ctx, "h1", "f1")
	if err != nil || hval != "hv1" {
		t.Fatalf("HGet = (%q, %v), want (\"hv1\", nil)", hval, err)
	}
	hall, err := noop.HGetAll(ctx, "h1")
	if err != nil || hall["f1"] != "hv1" {
		t.Fatalf("HGetAll = (%v, %v)", hall, err)
	}
	if err := noop.Ping(ctx); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}
	if err := noop.Delete(ctx, "k1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	h.mu.Lock()
	ctxs := append([]context.Context(nil), h.ctxs...)
	recs := append([]slog.Record(nil), h.recs...)
	h.mu.Unlock()

	if len(ctxs) == 0 {
		t.Fatal("expected log records from NoopClient operations")
	}
	for i, loggedCtx := range ctxs {
		if got, _ := loggedCtx.Value(ctxKey{}).(string); got != "noop-valkey-88" {
			t.Errorf("record %d (%q) logged without request context: got %q, want %q", i, recs[i].Message, got, "noop-valkey-88")
		}
	}

	if err := noop.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestNewClient_StalledServerHonorsTimeoutAndRedactsPassword(t *testing.T) {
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

	const sentinelPassword = "valkey-sentinel-secret-password"
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	start := time.Now()
	client, err := NewClient(context.Background(), Config{
		Address:  ln.Addr().String(),
		Username: "default",
		Password: sentinelPassword,
		DB:       0,
		PoolSize: 2,
		Timeout:  150 * time.Millisecond,
		UseTLS:   false,
	}, logger)
	elapsed := time.Since(start)

	if err == nil {
		_ = client.Close()
		t.Fatal("expected error against stalled server, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("NewClient took %v, expected timeout near 150ms (< 2s)", elapsed)
	}
	if strings.Contains(err.Error(), sentinelPassword) {
		t.Errorf("error leaked sentinel password: %v", err)
	}
	if strings.Contains(logBuf.String(), sentinelPassword) {
		t.Errorf("log output leaked sentinel password: %s", logBuf.String())
	}
}

func TestNewClient_CancelledParentFailsFast(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	logger := slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))
	start := time.Now()
	client, err := NewClient(ctx, Config{
		Address: ln.Addr().String(),
		Timeout: 5 * time.Second,
	}, logger)
	elapsed := time.Since(start)
	if err == nil {
		_ = client.Close()
		t.Fatal("expected error with cancelled parent context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected error to wrap context.Canceled, got %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("expected fast failure on cancelled context, took %v", elapsed)
	}
}

func TestEffectiveTimeout(t *testing.T) {
	if got := effectiveTimeout(0); got != 5*time.Second {
		t.Errorf("effectiveTimeout(0) = %v, want 5s", got)
	}
	if got := effectiveTimeout(-time.Second); got != 5*time.Second {
		t.Errorf("effectiveTimeout(-1s) = %v, want 5s", got)
	}
	if got := effectiveTimeout(250 * time.Millisecond); got != 250*time.Millisecond {
		t.Errorf("effectiveTimeout(250ms) = %v, want 250ms", got)
	}
}
