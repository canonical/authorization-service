// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package postgres

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"

	"github.com/canonical/authorization-service/internal/testutil"
)

// newTestClient builds a Client with the given mock pool, bypassing NewClient's
// real connection logic.
func newTestClient(t *testing.T, pool poolInterface) *Client {
	t.Helper()

	return &Client{
		pool:    pool,
		builder: builderWithDollar(),
		tracer:  testutil.TestTracer(t),
		logger:  testutil.TestLogger(t),
	}
}

// newMockPool creates a pgxmock pool and registers cleanup.
func newMockPool(t *testing.T) pgxmock.PgxPoolIface {
	t.Helper()
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}
	t.Cleanup(func() { mock.Close() })
	return mock
}

// ── Config ────────────────────────────────────────────────────────────────────

func TestConfig_DSN_RoundTrip(t *testing.T) {
	tests := []struct {
		name string
		cfg  Config
	}{
		{
			name: "standard TCP host",
			cfg: Config{
				Host:           "localhost",
				Port:           5432,
				User:           "user",
				Password:       "pass",
				DBName:         "authz",
				SSLMode:        "disable",
				ConnectTimeout: 10 * time.Second,
			},
		},
		{
			name: "special characters with spaces single quotes and backslashes",
			cfg: Config{
				Host:           "db host.internal",
				Port:           5433,
				User:           `user'name\admin`,
				Password:       `p@ss 'word' \secret\`,
				DBName:         `authz 'db'\1`,
				SSLMode:        "require",
				ConnectTimeout: 5 * time.Second,
			},
		},
		{
			name: "empty password",
			cfg: Config{
				Host:           "db",
				Port:           5432,
				User:           "u",
				Password:       "",
				DBName:         "d",
				SSLMode:        "require",
				ConnectTimeout: 10 * time.Second,
			},
		},
		{
			name: "unix domain socket host",
			cfg: Config{
				Host:           "/var/run/postgresql",
				Port:           5432,
				User:           "postgres",
				Password:       "",
				DBName:         "authz",
				SSLMode:        "disable",
				ConnectTimeout: 10 * time.Second,
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := pgx.ParseConfig(tt.cfg.DSN())
			if err != nil {
				t.Fatalf("pgx.ParseConfig(%q) failed: %v", tt.cfg.DSN(), err)
			}
			if parsed.Host != tt.cfg.Host {
				t.Errorf("Host = %q, want %q", parsed.Host, tt.cfg.Host)
			}
			if int(parsed.Port) != tt.cfg.Port {
				t.Errorf("Port = %d, want %d", parsed.Port, tt.cfg.Port)
			}
			if parsed.User != tt.cfg.User {
				t.Errorf("User = %q, want %q", parsed.User, tt.cfg.User)
			}
			if parsed.Password != tt.cfg.Password {
				t.Errorf("Password = %q, want %q", parsed.Password, tt.cfg.Password)
			}
			if parsed.Database != tt.cfg.DBName {
				t.Errorf("Database = %q, want %q", parsed.Database, tt.cfg.DBName)
			}
		})
	}
}

func TestEffectiveConnectTimeout(t *testing.T) {
	tests := []struct {
		name     string
		input    time.Duration
		expected time.Duration
	}{
		{"positive duration preserved", 15 * time.Second, 15 * time.Second},
		{"subsecond duration preserved", 250 * time.Millisecond, 250 * time.Millisecond},
		{"zero duration falls back to 10s", 0, 10 * time.Second},
		{"negative duration falls back to 10s", -5 * time.Second, 10 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EffectiveConnectTimeout(tt.input); got != tt.expected {
				t.Errorf("EffectiveConnectTimeout(%v) = %v, want %v", tt.input, got, tt.expected)
			}
		})
	}
}

func TestParsePoolConfig_ConnectTimeoutAndPoolSettings(t *testing.T) {
	tests := []struct {
		name        string
		timeout     time.Duration
		wantTimeout time.Duration
	}{
		{"subsecond timeout preserved", 250 * time.Millisecond, 250 * time.Millisecond},
		{"multi-second timeout preserved", 3 * time.Second, 3 * time.Second},
		{"zero timeout falls back to 10s", 0, 10 * time.Second},
		{"negative timeout falls back to 10s", -2 * time.Second, 10 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := Config{
				Host:            "localhost",
				Port:            5432,
				User:            "authz",
				Password:        "secret",
				DBName:          "authz",
				SSLMode:         "disable",
				MaxOpenConns:    20,
				MaxIdleConns:    4,
				ConnMaxLifetime: 15 * time.Minute,
				ConnMaxIdleTime: 2 * time.Minute,
				ConnectTimeout:  tt.timeout,
			}
			poolCfg, err := parsePoolConfig(cfg)
			if err != nil {
				t.Fatalf("parsePoolConfig failed: %v", err)
			}
			if poolCfg.ConnConfig.ConnectTimeout != tt.wantTimeout {
				t.Errorf("ConnConfig.ConnectTimeout = %v, want %v", poolCfg.ConnConfig.ConnectTimeout, tt.wantTimeout)
			}
			if poolCfg.MaxConns != 20 {
				t.Errorf("MaxConns = %d, want 20", poolCfg.MaxConns)
			}
			if poolCfg.MinConns != 4 {
				t.Errorf("MinConns = %d, want 4", poolCfg.MinConns)
			}
		})
	}
}

func TestNewClient_CancelledParentContextFailsFast(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	client, err := NewClient(ctx, Config{
		Host:           "127.0.0.1",
		Port:           port,
		User:           "authz",
		Password:       "super-secret-sentinel-pw",
		DBName:         "authz",
		SSLMode:        "disable",
		ConnectTimeout: 5 * time.Second,
	}, testutil.TestLogger(t), testutil.TestTracer(t))
	elapsed := time.Since(start)

	if err == nil {
		client.Close()
		t.Fatal("expected error with cancelled parent context, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("expected error to wrap context.Canceled, got %v", err)
	}
	if elapsed >= time.Second {
		t.Errorf("expected fast failure on cancelled context, took %v", elapsed)
	}
}

func TestNewClient_StalledServerHonorsCustomConnectTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	done := make(chan struct{})
	var accepted []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		close(done)
		_ = ln.Close()
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})

	_, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort: %v", err)
	}
	port, _ := strconv.Atoi(portStr)

	start := time.Now()
	client, err := NewClient(context.Background(), Config{
		Host:           "127.0.0.1",
		Port:           port,
		User:           "authz",
		Password:       "sentinel-password-value",
		DBName:         "authz",
		SSLMode:        "disable",
		ConnectTimeout: 200 * time.Millisecond,
	}, testutil.TestLogger(t), testutil.TestTracer(t))
	elapsed := time.Since(start)

	if err == nil {
		client.Close()
		t.Fatal("expected timeout error against stalled server, got nil")
	}
	if elapsed >= 2*time.Second {
		t.Errorf("NewClient took %v, expected failure near 200ms (< 2s)", elapsed)
	}
}

func TestNewClient_ErrorDoesNotLeakSentinelPassword(t *testing.T) {
	const sentinel = `s3ntinel'pass\word secret`

	t.Run("parse failure redacts password and DSN", func(t *testing.T) {
		_, err := NewClient(context.Background(), Config{
			Host:           "127.0.0.1",
			Port:           -1,
			User:           "authz",
			Password:       sentinel,
			DBName:         "authz",
			SSLMode:        "invalid-sslmode",
			ConnectTimeout: 100 * time.Millisecond,
		}, testutil.TestLogger(t), testutil.TestTracer(t))
		if err == nil {
			t.Fatal("expected config parse error, got nil")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "s3ntinel") {
			t.Errorf("error leaked sentinel password: %v", err)
		}
	})

	t.Run("connect failure redacts password and DSN", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := NewClient(ctx, Config{
			Host:           "127.0.0.1",
			Port:           5432,
			User:           "authz",
			Password:       sentinel,
			DBName:         "authz",
			SSLMode:        "disable",
			ConnectTimeout: 100 * time.Millisecond,
		}, testutil.TestLogger(t), testutil.TestTracer(t))
		if err == nil {
			t.Fatal("expected connect error, got nil")
		}
		if strings.Contains(err.Error(), sentinel) || strings.Contains(err.Error(), "s3ntinel") {
			t.Errorf("error leaked sentinel password: %v", err)
		}
	})
}

// ── Builder ───────────────────────────────────────────────────────────────────

func TestClient_Builder(t *testing.T) {
	mock := newMockPool(t)
	client := newTestClient(t, mock)
	b := client.Builder()

	// Dollar placeholders must be used
	sql, args, err := b.Select("id").From("users").Where("id = ?", 42).ToSql()
	if err != nil {
		t.Fatalf("ToSql failed: %v", err)
	}
	if sql != "SELECT id FROM users WHERE id = $1" {
		t.Errorf("unexpected SQL: %q", sql)
	}
	if len(args) != 1 || args[0] != 42 {
		t.Errorf("unexpected args: %v", args)
	}
}

// ── Query ─────────────────────────────────────────────────────────────────────

func TestClient_Query_Success(t *testing.T) {

	mock := newMockPool(t)

	rows := mock.NewRows([]string{"id"}).AddRow(1)
	mock.ExpectQuery("SELECT 1").WillReturnRows(rows)

	client := newTestClient(t, mock)
	result, err := client.Query(context.Background(), "SELECT 1")

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if result == nil {
		t.Error("expected non-nil rows")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_Query_Error(t *testing.T) {
	mock := newMockPool(t)
	dbErr := errors.New("connection reset")

	mock.ExpectQuery("SELECT 1").WillReturnError(dbErr)

	client := newTestClient(t, mock)
	result, err := client.Query(context.Background(), "SELECT 1")

	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if result != nil {
		t.Error("expected nil rows on error")
	}
	if !errors.Is(err, dbErr) {
		t.Errorf("expected error to wrap %v, got %v", dbErr, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_Query_WithArgs(t *testing.T) {
	mock := newMockPool(t)

	rows := mock.NewRows([]string{"id", "name"})
	mock.ExpectQuery("SELECT \\* FROM t WHERE id = \\$1").
		WithArgs(99).
		WillReturnRows(rows)

	client := newTestClient(t, mock)
	_, err := client.Query(context.Background(), "SELECT * FROM t WHERE id = $1", 99)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

// ── QueryRow ──────────────────────────────────────────────────────────────────

func TestClient_QueryRow_Success(t *testing.T) {
	mock := newMockPool(t)

	rows := mock.NewRows([]string{"result"}).AddRow(1)
	mock.ExpectQuery("SELECT 1").WillReturnRows(rows)

	client := newTestClient(t, mock)
	row := client.QueryRow(context.Background(), "SELECT 1")

	if row == nil {
		t.Error("expected non-nil row")
	}

	var result int
	if err := row.Scan(&result); err != nil {
		t.Fatalf("Scan failed: %v", err)
	}
	if result != 1 {
		t.Errorf("expected 1, got %d", result)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_QueryRow_WithArgs(t *testing.T) {
	mock := newMockPool(t)

	rows := mock.NewRows([]string{"id"}).AddRow(7)
	mock.ExpectQuery("SELECT id FROM t WHERE id = \\$1").
		WithArgs(7).
		WillReturnRows(rows)

	client := newTestClient(t, mock)
	row := client.QueryRow(context.Background(), "SELECT id FROM t WHERE id = $1", 7)
	if row == nil {
		t.Error("expected non-nil row")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

// ── Exec ──────────────────────────────────────────────────────────────────────

func TestClient_Exec_Success(t *testing.T) {
	mock := newMockPool(t)

	mock.ExpectExec("INSERT INTO t VALUES \\(\\$1\\)").
		WithArgs(1).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	client := newTestClient(t, mock)
	tag, err := client.Exec(context.Background(), "INSERT INTO t VALUES ($1)", 1)

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if tag.RowsAffected() != 1 {
		t.Errorf("expected 1 row affected, got %d", tag.RowsAffected())
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_Exec_Error(t *testing.T) {
	mock := newMockPool(t)
	dbErr := errors.New("unique constraint violation")

	mock.ExpectExec("INSERT INTO t VALUES \\(\\$1\\)").
		WithArgs(1).
		WillReturnError(dbErr)

	client := newTestClient(t, mock)
	_, err := client.Exec(context.Background(), "INSERT INTO t VALUES ($1)", 1)

	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !errors.Is(err, dbErr) {
		t.Errorf("expected error to wrap %v, got %v", dbErr, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

// ── Begin ─────────────────────────────────────────────────────────────────────

func TestClient_Begin_Success(t *testing.T) {
	mock := newMockPool(t)

	mock.ExpectBegin()

	client := newTestClient(t, mock)
	tx, err := client.Begin(context.Background())

	if err != nil {
		t.Fatalf("expected no error, got %v", err)
	}
	if tx == nil {
		t.Error("expected non-nil tx")
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_Begin_Error(t *testing.T) {
	mock := newMockPool(t)
	dbErr := errors.New("pool exhausted")

	mock.ExpectBegin().WillReturnError(dbErr)

	client := newTestClient(t, mock)
	tx, err := client.Begin(context.Background())

	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if tx != nil {
		t.Error("expected nil tx on error")
	}
	if !errors.Is(err, dbErr) {
		t.Errorf("expected error to wrap %v, got %v", dbErr, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

// ── Ping ──────────────────────────────────────────────────────────────────────

func TestClient_Ping_Success(t *testing.T) {
	mock := newMockPool(t)

	mock.ExpectPing()

	client := newTestClient(t, mock)
	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("expected no error, got %v", err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

func TestClient_Ping_Error(t *testing.T) {
	mock := newMockPool(t)
	dbErr := errors.New("connection refused")

	mock.ExpectPing().WillReturnError(dbErr)

	client := newTestClient(t, mock)
	err := client.Ping(context.Background())

	if err == nil {
		t.Fatal("expected an error, got nil")
	}
	if !errors.Is(err, dbErr) {
		t.Errorf("expected error to wrap %v, got %v", dbErr, err)
	}

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

// ── Close ─────────────────────────────────────────────────────────────────────

func TestClient_Close(t *testing.T) {
	mock, err := pgxmock.NewPool()
	if err != nil {
		t.Fatalf("failed to create pgxmock pool: %v", err)
	}

	mock.ExpectClose()

	client := newTestClient(t, mock)
	client.Close() // must not panic and must call pool.Close exactly once

	if err := mock.ExpectationsWereMet(); err != nil {
		t.Errorf("unfulfilled expectations: %v", err)
	}
}

type ctxCaptureHandler struct {
	mu   sync.Mutex
	ctxs []context.Context
	recs []slog.Record
}

func (h *ctxCaptureHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *ctxCaptureHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctxs = append(h.ctxs, ctx)
	h.recs = append(h.recs, r.Clone())
	return nil
}
func (h *ctxCaptureHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *ctxCaptureHandler) WithGroup(string) slog.Handler      { return h }

func TestClient_ContextLogging(t *testing.T) {
	type ctxKey struct{}
	mock := newMockPool(t)
	h := &ctxCaptureHandler{}
	client := &Client{
		pool:    mock,
		builder: builderWithDollar(),
		tracer:  testutil.TestTracer(t),
		logger:  slog.New(h),
	}

	ctx := context.WithValue(context.Background(), ctxKey{}, "req-123")

	rows := mock.NewRows([]string{"id"}).AddRow(1)
	mock.ExpectQuery("SELECT 1").WillReturnRows(rows)
	if _, err := client.Query(ctx, "SELECT 1"); err != nil {
		t.Fatalf("Query failed: %v", err)
	}

	_ = client.QueryRow(ctx, "SELECT 2")

	mock.ExpectExec("DELETE FROM t").WillReturnResult(pgxmock.NewResult("DELETE", 1))
	if _, err := client.Exec(ctx, "DELETE FROM t"); err != nil {
		t.Fatalf("Exec failed: %v", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ctxs) < 3 {
		t.Fatalf("expected at least 3 log records, got %d", len(h.ctxs))
	}
	for i, loggedCtx := range h.ctxs {
		if got, _ := loggedCtx.Value(ctxKey{}).(string); got != "req-123" {
			t.Errorf("record %d (%q) logged without request context: got %q, want %q", i, h.recs[i].Message, got, "req-123")
		}
	}
}
