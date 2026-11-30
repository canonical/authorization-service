// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package sts

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
)

const defaultTimeout = 10 * time.Second

// Config holds STS gRPC connection configuration.
type Config struct {
	Address              string
	UseTLS               bool
	Timeout              time.Duration
	EagerConnectionCheck bool
}

func effectiveTimeout(d time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return defaultTimeout
}

// NewConnection creates a gRPC connection to the STS service.
func NewConnection(ctx context.Context, cfg Config) (*grpc.ClientConn, error) {
	var credentialsOpt grpc.DialOption
	if cfg.UseTLS {
		credentialsOpt = grpc.WithTransportCredentials(
			credentials.NewTLS(
				&tls.Config{
					MinVersion: tls.VersionTLS12,
				},
			),
		)
	} else {
		credentialsOpt = grpc.WithTransportCredentials(insecure.NewCredentials())
	}

	conn, err := grpc.NewClient(cfg.Address, credentialsOpt)
	if err != nil {
		return nil, fmt.Errorf("failed to create STS connection for %s: %w", cfg.Address, err)
	}

	if cfg.EagerConnectionCheck {
		if err := waitForConnectionReady(ctx, conn, cfg.Address, effectiveTimeout(cfg.Timeout)); err != nil {
			return nil, err
		}
	}

	return conn, nil
}

func waitForConnectionReady(ctx context.Context, conn *grpc.ClientConn, address string, timeout time.Duration) error {
	conn.Connect()

	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for {
		state := conn.GetState()
		if state == connectivity.Ready {
			return nil
		}

		if !conn.WaitForStateChange(dialCtx, state) {
			_ = conn.Close()
			return fmt.Errorf("timeout waiting for STS connection to %s: %w", address, dialCtx.Err())
		}
	}
}

var _ stsv1.SecurityTokenServiceClient = (*STSClientWrapper)(nil)

// STSClientWrapper wraps the SecurityTokenServiceClient with tracing and logging
type STSClientWrapper struct {
	delegate stsv1.SecurityTokenServiceClient
	logger   *slog.Logger
	tracer   trace.Tracer
}

func NewSTSClientWrapper(client stsv1.SecurityTokenServiceClient, logger *slog.Logger, tracer trace.Tracer) *STSClientWrapper {
	return &STSClientWrapper{
		delegate: client,
		logger:   logger,
		tracer:   tracer,
	}
}

func (w *STSClientWrapper) ExchangeSession(ctx context.Context, in *stsv1.ExchangeRequest, opts ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
	ctx, span := w.tracer.Start(ctx, "service.sts.ExchangeSession")
	defer span.End()

	start := time.Now()
	w.logger.DebugContext(ctx, "Calling STS ExchangeSession",
		"session_cookie_present", in.GetSessionCookie() != "",
	)

	resp, err := w.delegate.ExchangeSession(ctx, in, opts...)
	duration := time.Since(start)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.logger.ErrorContext(ctx, "STS ExchangeSession failed",
			"error", err,
			"duration_ms", duration.Milliseconds(),
		)
		return nil, err
	}

	span.SetAttributes(
		attribute.String("access_token_present", fmt.Sprintf("%t", resp.GetAccessToken() != "")),
		attribute.Int64("expires_in", resp.GetExpiresIn()),
	)
	span.SetStatus(codes.Ok, "Success")

	w.logger.DebugContext(ctx, "STS ExchangeSession succeeded",
		"expires_in", resp.GetExpiresIn(),
		"duration_ms", duration.Milliseconds(),
	)

	return resp, nil
}

func (w *STSClientWrapper) ExchangeToken(ctx context.Context, in *stsv1.ExchangeTokenRequest, opts ...grpc.CallOption) (*stsv1.ExchangeResponse, error) {
	ctx, span := w.tracer.Start(ctx, "service.sts.ExchangeToken")
	defer span.End()

	start := time.Now()
	w.logger.DebugContext(ctx, "Calling STS ExchangeToken")

	resp, err := w.delegate.ExchangeToken(ctx, in, opts...)
	duration := time.Since(start)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.logger.ErrorContext(ctx, "STS ExchangeToken failed",
			"error", err,
			"duration_ms", duration.Milliseconds(),
		)
		return nil, err
	}

	span.SetAttributes(
		attribute.String("access_token_present", fmt.Sprintf("%t", resp.GetAccessToken() != "")),
		attribute.Int64("expires_in", resp.GetExpiresIn()),
	)
	span.SetStatus(codes.Ok, "Success")

	w.logger.DebugContext(ctx, "STS ExchangeToken succeeded",
		"expires_in", resp.GetExpiresIn(),
		"duration_ms", duration.Milliseconds(),
	)

	return resp, nil
}

func (w *STSClientWrapper) RevokeUserSessions(ctx context.Context, in *stsv1.RevokeUserRequest, opts ...grpc.CallOption) (*stsv1.RevokeUserResponse, error) {
	ctx, span := w.tracer.Start(ctx, "service.sts.RevokeUserSessions",
		trace.WithAttributes(
			attribute.String("user_id", in.GetUserId()),
		),
	)
	defer span.End()

	start := time.Now()
	w.logger.DebugContext(ctx, "Calling STS RevokeUserSessions",
		"user_id", in.GetUserId(),
	)

	resp, err := w.delegate.RevokeUserSessions(ctx, in, opts...)
	duration := time.Since(start)

	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		w.logger.ErrorContext(ctx, "STS RevokeUserSessions failed",
			"error", err,
			"user_id", in.GetUserId(),
			"duration_ms", duration.Milliseconds(),
		)
		return nil, err
	}

	span.SetAttributes(
		attribute.Bool("success", resp.GetSuccess()),
	)
	span.SetStatus(codes.Ok, "Success")

	w.logger.InfoContext(ctx, "STS RevokeUserSessions succeeded",
		"user_id", in.GetUserId(),
		"success", resp.GetSuccess(),
		"duration_ms", duration.Milliseconds(),
	)

	return resp, nil
}
