// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package sts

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

	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
)

// mockSTSClient is a hand-written mock for stsv1.SecurityTokenServiceClient.
type mockSTSClient struct {
	exchangeResp *stsv1.ExchangeResponse
	exchangeErr  error
	revokeResp   *stsv1.RevokeUserResponse
	revokeErr    error
}

func (m *mockSTSClient) ExchangeSession(_ context.Context, _ *stsv1.ExchangeRequest, _ ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
	return m.exchangeResp, m.exchangeErr
}

func (m *mockSTSClient) ExchangeToken(_ context.Context, _ *stsv1.ExchangeTokenRequest, _ ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
	return m.exchangeResp, m.exchangeErr
}

func (m *mockSTSClient) RevokeUserSessions(_ context.Context, _ *stsv1.RevokeUserRequest, _ ...grpc.CallOption) (*stsv1.RevokeUserResponse, error) {
	return m.revokeResp, m.revokeErr
}

func newTestWrapper(mock *mockSTSClient) *STSClientWrapper {
	logger := slog.Default()
	tracer := noop.NewTracerProvider().Tracer("test")
	return NewSTSClientWrapper(mock, logger, tracer)
}

func TestNewSTSClientWrapper(t *testing.T) {
	mock := &mockSTSClient{}
	w := newTestWrapper(mock)
	if w == nil {
		t.Fatal("expected non-nil wrapper")
	}
}

func TestExchangeSession_Success(t *testing.T) {
	mock := &mockSTSClient{
		exchangeResp: &stsv1.ExchangeResponse{
			AccessToken: "tok",
			ExpiresIn:   3600,
		},
	}
	w := newTestWrapper(mock)

	resp, err := w.ExchangeSession(context.Background(), &stsv1.ExchangeRequest{SessionCookie: "cookie"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetAccessToken() != "tok" {
		t.Errorf("expected token 'tok', got %q", resp.GetAccessToken())
	}
	if resp.GetExpiresIn() != 3600 {
		t.Errorf("expected expires_in 3600, got %d", resp.GetExpiresIn())
	}
}

func TestExchangeSession_EmptyToken(t *testing.T) {
	mock := &mockSTSClient{
		exchangeResp: &stsv1.ExchangeResponse{
			AccessToken: "",
			ExpiresIn:   0,
		},
	}
	w := newTestWrapper(mock)

	resp, err := w.ExchangeSession(context.Background(), &stsv1.ExchangeRequest{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetAccessToken() != "" {
		t.Errorf("expected empty token")
	}
}

func TestExchangeSession_Error(t *testing.T) {
	mock := &mockSTSClient{
		exchangeErr: errors.New("exchange failed"),
	}
	w := newTestWrapper(mock)

	_, err := w.ExchangeSession(context.Background(), &stsv1.ExchangeRequest{SessionCookie: "cookie"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "exchange failed" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestExchangeToken_Success(t *testing.T) {
	mock := &mockSTSClient{
		exchangeResp: &stsv1.ExchangeResponse{
			AccessToken: "m2m-token",
			ExpiresIn:   3600,
		},
	}
	w := newTestWrapper(mock)

	resp, err := w.ExchangeToken(context.Background(), &stsv1.ExchangeTokenRequest{Token: "hydra-access-token"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetAccessToken() != "m2m-token" {
		t.Errorf("expected token 'm2m-token', got %q", resp.GetAccessToken())
	}
	if resp.GetExpiresIn() != 3600 {
		t.Errorf("expected expires_in 3600, got %d", resp.GetExpiresIn())
	}
}

func TestExchangeToken_Error(t *testing.T) {
	mock := &mockSTSClient{
		exchangeErr: errors.New("exchange token failed"),
	}
	w := newTestWrapper(mock)

	_, err := w.ExchangeToken(context.Background(), &stsv1.ExchangeTokenRequest{Token: "bad-token"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "exchange token failed" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestRevokeUserSessions_Success(t *testing.T) {
	mock := &mockSTSClient{
		revokeResp: &stsv1.RevokeUserResponse{Success: true},
	}
	w := newTestWrapper(mock)

	resp, err := w.RevokeUserSessions(context.Background(), &stsv1.RevokeUserRequest{UserId: "user-1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !resp.GetSuccess() {
		t.Error("expected success=true")
	}
}

func TestRevokeUserSessions_NotSuccessful(t *testing.T) {
	mock := &mockSTSClient{
		revokeResp: &stsv1.RevokeUserResponse{Success: false},
	}
	w := newTestWrapper(mock)

	resp, err := w.RevokeUserSessions(context.Background(), &stsv1.RevokeUserRequest{UserId: "user-1"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resp.GetSuccess() {
		t.Error("expected success=false")
	}
}

func TestRevokeUserSessions_Error(t *testing.T) {
	mock := &mockSTSClient{
		revokeErr: errors.New("revoke failed"),
	}
	w := newTestWrapper(mock)

	_, err := w.RevokeUserSessions(context.Background(), &stsv1.RevokeUserRequest{UserId: "user-1"})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if err.Error() != "revoke failed" {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestExchangeSession_DoesNotLogSentinelCookie(t *testing.T) {
	const sentinelCookie = "sentinel-session-cookie-secret-98765"
	const sentinelToken = "sentinel-bearer-token-secret-12345"

	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	tracer := noop.NewTracerProvider().Tracer("test")

	mock := &mockSTSClient{
		exchangeResp: &stsv1.ExchangeResponse{
			AccessToken: "minted-jwt-secret",
			ExpiresIn:   3600,
		},
	}
	w := NewSTSClientWrapper(mock, logger, tracer)

	if _, err := w.ExchangeSession(context.Background(), &stsv1.ExchangeRequest{SessionCookie: sentinelCookie}); err != nil {
		t.Fatalf("ExchangeSession failed: %v", err)
	}
	if _, err := w.ExchangeToken(context.Background(), &stsv1.ExchangeTokenRequest{Token: sentinelToken}); err != nil {
		t.Fatalf("ExchangeToken failed: %v", err)
	}

	logged := buf.String()
	if strings.Contains(logged, sentinelCookie) {
		t.Errorf("log output leaked sentinel session cookie: %s", logged)
	}
	if strings.Contains(logged, sentinelToken) {
		t.Errorf("log output leaked sentinel bearer token: %s", logged)
	}
	if strings.Contains(logged, "minted-jwt-secret") {
		t.Errorf("log output leaked minted access token: %s", logged)
	}
}

type stsCtxCaptureHandler struct {
	mu   sync.Mutex
	ctxs []context.Context
	recs []slog.Record
}

func (h *stsCtxCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *stsCtxCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctxs = append(h.ctxs, ctx)
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *stsCtxCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *stsCtxCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestSTSClientWrapper_ContextLogging(t *testing.T) {
	type ctxKey struct{}
	h := &stsCtxCaptureHandler{}
	logger := slog.New(h)
	tracer := noop.NewTracerProvider().Tracer("test")
	mock := &mockSTSClient{
		exchangeResp: &stsv1.ExchangeResponse{AccessToken: "tok", ExpiresIn: 60},
		revokeResp:   &stsv1.RevokeUserResponse{Success: true},
	}
	w := NewSTSClientWrapper(mock, logger, tracer)

	ctx := context.WithValue(context.Background(), ctxKey{}, "sts-req-42")
	_, _ = w.ExchangeSession(ctx, &stsv1.ExchangeRequest{SessionCookie: "c"})
	_, _ = w.ExchangeToken(ctx, &stsv1.ExchangeTokenRequest{Token: "t"})
	_, _ = w.RevokeUserSessions(ctx, &stsv1.RevokeUserRequest{UserId: "u1"})

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ctxs) == 0 {
		t.Fatal("expected log records to be captured")
	}
	for i, c := range h.ctxs {
		if got, _ := c.Value(ctxKey{}).(string); got != "sts-req-42" {
			t.Errorf("record %d (%q) logged without request context: got %q, want %q", i, h.recs[i].Message, got, "sts-req-42")
		}
	}
}

func TestNewConnection_LazyModeDoesNotDialUnreachableAddress(t *testing.T) {
	start := time.Now()
	conn, err := NewConnection(context.Background(), Config{
		Address:              "127.0.0.1:1",
		UseTLS:               false,
		Timeout:              50 * time.Millisecond,
		EagerConnectionCheck: false,
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("expected lazy NewConnection to succeed, got %v", err)
	}
	defer func() { _ = conn.Close() }()

	if conn.GetState() != connectivity.Idle {
		t.Errorf("expected Idle state in lazy mode, got %v", conn.GetState())
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("expected lazy NewConnection to return immediately, took %v", elapsed)
	}
}

func TestNewConnection_LazyModeWithTLS(t *testing.T) {
	conn, err := NewConnection(context.Background(), Config{
		Address:              "127.0.0.1:1",
		UseTLS:               true,
		Timeout:              100 * time.Millisecond,
		EagerConnectionCheck: false,
	})
	if err != nil {
		t.Fatalf("expected lazy TLS NewConnection to succeed, got %v", err)
	}
	_ = conn.Close()
}

func TestNewConnection_EagerModeUnreachableFailsWithinCustomTimeout(t *testing.T) {
	// Allocate and immediately close a local listener to get an unused port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	start := time.Now()
	conn, err := NewConnection(context.Background(), Config{
		Address:              addr,
		UseTLS:               false,
		Timeout:              150 * time.Millisecond,
		EagerConnectionCheck: true,
	})
	elapsed := time.Since(start)
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected eager NewConnection against unreachable endpoint to fail, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("eager NewConnection took %v, expected failure near 150ms (< 2s)", elapsed)
	}
}

func TestNewConnection_EagerModeCancelledContextFailsFast(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	conn, err := NewConnection(ctx, Config{
		Address:              addr,
		UseTLS:               false,
		Timeout:              5 * time.Second,
		EagerConnectionCheck: true,
	})
	elapsed := time.Since(start)
	if err == nil {
		_ = conn.Close()
		t.Fatal("expected error with cancelled parent context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected error to wrap context.Canceled, got %v", err)
	}
	if elapsed >= 500*time.Millisecond {
		t.Errorf("expected fast failure on cancelled context, took %v", elapsed)
	}
}

func TestNewConnection_EagerModeSuccessAgainstLocalGRPCServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srv := grpc.NewServer()
	go func() {
		_ = srv.Serve(ln)
	}()
	t.Cleanup(func() {
		srv.Stop()
		_ = ln.Close()
	})

	conn, err := NewConnection(context.Background(), Config{
		Address:              ln.Addr().String(),
		UseTLS:               false,
		Timeout:              2 * time.Second,
		EagerConnectionCheck: true,
	})
	if err != nil {
		t.Fatalf("expected eager NewConnection against local gRPC server to succeed, got %v", err)
	}
	defer func() { _ = conn.Close() }()

	if conn.GetState() != connectivity.Ready {
		t.Errorf("expected connection state Ready, got %v", conn.GetState())
	}
}
