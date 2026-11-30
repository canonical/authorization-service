// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package postgres

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const defaultConnectTimeout = 10 * time.Second

// EffectiveConnectTimeout returns d when positive, otherwise the default 10s connection timeout.
func EffectiveConnectTimeout(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return defaultConnectTimeout
}

var dsnValueEscaper = strings.NewReplacer(`\`, `\\`, `'`, `\'`)

func quoteDSNValue(v string) string {
	return "'" + dsnValueEscaper.Replace(v) + "'"
}

type redactedError struct {
	msg   string
	cause error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.cause }

// SanitizeError redacts connection strings and passwords from err while preserving error unwrapping.
func SanitizeError(err error, password string) error {
	if err == nil {
		return nil
	}
	var parseErr *pgconn.ParseConfigError
	if errors.As(err, &parseErr) {
		parseErr.ConnString = "[redacted]"
	}
	if password != "" && strings.Contains(err.Error(), password) {
		return &redactedError{
			msg:   strings.ReplaceAll(err.Error(), password, "[redacted]"),
			cause: err,
		}
	}
	return err
}

func sanitizeError(err error, password string) error {
	return SanitizeError(err, password)
}

// DBClientInterface defines the interface for database operations using pgx native types.
type DBClientInterface interface {
	// Query executes a query that returns rows
	Query(ctx context.Context, query string, args ...interface{}) (pgx.Rows, error)
	// QueryRow executes a query that returns at most one row
	QueryRow(ctx context.Context, query string, args ...interface{}) pgx.Row
	// Exec executes a query without returning any rows
	Exec(ctx context.Context, query string, args ...interface{}) (pgconn.CommandTag, error)
	// Begin starts a new transaction
	Begin(ctx context.Context) (pgx.Tx, error)
	// Builder returns a pre-configured squirrel StatementBuilderType for Postgres ($N placeholders)
	Builder() sq.StatementBuilderType
	// Ping verifies the connection to the database is still alive
	Ping(ctx context.Context) error
	// Close closes the connection pool
	Close()
}

// poolInterface defines the subset of pgxpool.Pool methods used by Client.
type poolInterface interface {
	Query(ctx context.Context, sql string, args ...interface{}) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...interface{}) pgx.Row
	Exec(ctx context.Context, sql string, args ...interface{}) (pgconn.CommandTag, error)
	Begin(ctx context.Context) (pgx.Tx, error)
	Ping(ctx context.Context) error
	Close()
}

// builderWithDollar returns a squirrel StatementBuilderType with Dollar placeholders.
func builderWithDollar() sq.StatementBuilderType {
	return sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
}

// Compile-time check to ensure Client implements DBClientInterface
var _ DBClientInterface = (*Client)(nil)

// Client wraps a pgxpool.Pool for PostgreSQL access.
type Client struct {
	pool    poolInterface
	builder sq.StatementBuilderType

	logger *slog.Logger
	tracer trace.Tracer
}

// Config holds PostgreSQL client configuration
type Config struct {
	Host            string
	Port            int
	User            string
	Password        string
	DBName          string
	SSLMode         string
	MaxOpenConns    int32
	MaxIdleConns    int32
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	ConnectTimeout  time.Duration
}

// DSN builds the PostgreSQL connection string (Data Source Name)
func (c *Config) DSN() string {
	timeoutSec := int(EffectiveConnectTimeout(c.ConnectTimeout).Seconds())
	return strings.Join([]string{
		"host=" + quoteDSNValue(c.Host),
		"port=" + strconv.Itoa(c.Port),
		"user=" + quoteDSNValue(c.User),
		"password=" + quoteDSNValue(c.Password),
		"dbname=" + quoteDSNValue(c.DBName),
		"sslmode=" + quoteDSNValue(c.SSLMode),
		"connect_timeout=" + strconv.Itoa(timeoutSec),
	}, " ")
}

func parsePoolConfig(cfg Config) (*pgxpool.Config, error) {
	poolCfg, err := pgxpool.ParseConfig(cfg.DSN())
	if err != nil {
		return nil, fmt.Errorf("failed to parse postgres config: %w", sanitizeError(err, cfg.Password))
	}

	poolCfg.ConnConfig.ConnectTimeout = EffectiveConnectTimeout(cfg.ConnectTimeout)

	if cfg.MaxOpenConns > 0 {
		poolCfg.MaxConns = cfg.MaxOpenConns
	}
	if cfg.MaxIdleConns > 0 {
		poolCfg.MinConns = cfg.MaxIdleConns
	}
	if cfg.ConnMaxLifetime > 0 {
		poolCfg.MaxConnLifetime = cfg.ConnMaxLifetime
	}
	if cfg.ConnMaxIdleTime > 0 {
		poolCfg.MaxConnIdleTime = cfg.ConnMaxIdleTime
	}

	return poolCfg, nil
}

// NewClient creates a new PostgreSQL client backed by a pgxpool.Pool.
func NewClient(ctx context.Context, cfg Config, logger *slog.Logger, tracer trace.Tracer) (*Client, error) {
	poolCfg, err := parsePoolConfig(cfg)
	if err != nil {
		return nil, err
	}

	connectCtx, cancel := context.WithTimeout(ctx, poolCfg.ConnConfig.ConnectTimeout)
	defer cancel()

	pool, err := pgxpool.NewWithConfig(connectCtx, poolCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create pgx pool: %w", sanitizeError(err, cfg.Password))
	}

	// Verify at least one connection can be established
	if err := pool.Ping(connectCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("failed to ping postgres: %w", sanitizeError(err, cfg.Password))
	}

	logger.InfoContext(ctx, "PostgreSQL client connected",
		"host", cfg.Host,
		"port", cfg.Port,
		"dbname", cfg.DBName,
		"sslmode", cfg.SSLMode,
		"max_conns", poolCfg.MaxConns,
		"min_conns", poolCfg.MinConns,
	)

	return &Client{
		pool:    pool,
		builder: builderWithDollar(),
		tracer:  tracer,
		logger:  logger,
	}, nil
}

// Builder returns a pre-configured squirrel StatementBuilderType for Postgres ($ placeholders)
func (c *Client) Builder() sq.StatementBuilderType {
	return c.builder
}

// Query executes a query that returns rows
func (c *Client) Query(ctx context.Context, query string, args ...interface{}) (pgx.Rows, error) {
	ctx, span := c.tracer.Start(ctx, "integration.postgres.Query",
		trace.WithAttributes(attribute.String("db.statement", query)),
	)
	defer span.End()

	start := time.Now()

	rows, err := c.pool.Query(ctx, query, args...)
	duration := time.Since(start)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		c.logger.ErrorContext(ctx, "Failed to execute query", "error", err, "duration_ms", duration.Milliseconds())
		return nil, fmt.Errorf("failed to execute query: %w", err)
	}

	span.SetStatus(codes.Ok, "")
	c.logger.DebugContext(ctx, "Query executed", "duration_ms", duration.Milliseconds())
	return rows, nil
}

// QueryRow executes a query that is expected to return at most one row
func (c *Client) QueryRow(ctx context.Context, query string, args ...interface{}) pgx.Row {
	ctx, span := c.tracer.Start(ctx, "integration.postgres.QueryRow",
		trace.WithAttributes(attribute.String("db.statement", query)),
	)
	defer span.End()

	c.logger.DebugContext(ctx, "QueryRow executed")
	span.SetStatus(codes.Ok, "")
	return c.pool.QueryRow(ctx, query, args...)
}

// Exec executes a query without returning any rows
func (c *Client) Exec(ctx context.Context, query string, args ...interface{}) (pgconn.CommandTag, error) {
	ctx, span := c.tracer.Start(ctx, "integration.postgres.Exec",
		trace.WithAttributes(attribute.String("db.statement", query)),
	)
	defer span.End()

	start := time.Now()

	tag, err := c.pool.Exec(ctx, query, args...)
	duration := time.Since(start)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		c.logger.ErrorContext(ctx, "Failed to execute statement", "error", err, "duration_ms", duration.Milliseconds())
		return pgconn.CommandTag{}, fmt.Errorf("failed to execute statement: %w", err)
	}

	span.SetAttributes(attribute.Int64("db.rows_affected", tag.RowsAffected()))
	span.SetStatus(codes.Ok, "")
	c.logger.DebugContext(ctx, "Exec executed", "rows_affected", tag.RowsAffected(), "duration_ms", duration.Milliseconds())
	return tag, nil
}

// Begin starts a new transaction
func (c *Client) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := c.pool.Begin(ctx)

	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}

	return tx, nil
}

// Ping verifies a connection to the database is still alive
func (c *Client) Ping(ctx context.Context) error {
	if err := c.pool.Ping(ctx); err != nil {
		return fmt.Errorf("postgres ping failed: %w", err)
	}
	return nil
}

// Close closes the pgxpool connection pool
func (c *Client) Close() {
	if c == nil || c.pool == nil {
		return
	}
	c.pool.Close()
}
