// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/spf13/cobra"

	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/version"
)

var (
	checkCookie string
	checkToken  string
	checkPath   string
	checkMethod string
	checkHost   string
)

// checkCmd represents the check command for testing Envoy authorization
var checkCmd = &cobra.Command{
	Use:   "check",
	Short: "Test the Envoy authorization Check method",
	Long: `Test the Envoy authorization Check method by simulating a request with a session cookie
or a Bearer token.

This command is useful for debugging and verifying the STS integration flow without
needing a full Envoy proxy setup.`,
	RunE: runCheck,
}

func init() {
	checkCmd.Flags().StringVar(&checkCookie, "cookie", "", "Session cookie header value (e.g., 'session_id=abc123')")
	checkCmd.Flags().StringVar(&checkToken, "token", "", "Raw Bearer access token value")
	checkCmd.Flags().StringVar(&checkPath, "path", "/api/test", "Request path to check")
	checkCmd.Flags().StringVar(&checkMethod, "method", "GET", "HTTP method")
	checkCmd.Flags().StringVar(&checkHost, "host", "example.com", "Host header value")
}

func buildCheckRequest(method, path, host, cookie, token string) (*authv3.CheckRequest, error) {
	hasCookie := strings.TrimSpace(cookie) != ""
	hasToken := strings.TrimSpace(token) != ""
	if !hasCookie && !hasToken {
		return nil, fmt.Errorf("at least one of --cookie or --token must be provided")
	}

	headers := map[string]string{
		"host": host,
	}
	if hasCookie {
		headers["cookie"] = cookie
	}
	if hasToken {
		headers["authorization"] = "Bearer " + token
	}

	return &authv3.CheckRequest{
		Attributes: &authv3.AttributeContext{
			Request: &authv3.AttributeContext_Request{
				Http: &authv3.AttributeContext_HttpRequest{
					Method:   method,
					Path:     path,
					Host:     host,
					Headers:  headers,
					Protocol: "HTTP/1.1",
				},
			},
		},
	}, nil
}

func isSensitiveHeader(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "authorization", "cookie", "set-cookie":
		return true
	default:
		return false
	}
}

func runCheck(cmd *cobra.Command, _ []string) error {
	checkReq, err := buildCheckRequest(checkMethod, checkPath, checkHost, checkCookie, checkToken)
	if err != nil {
		return err
	}

	ctx := cmp.Or(cmd.Context(), context.Background())

	cfg, err := config.LoadConfigFor(cmd,
		config.ComponentPostgres,
		config.ComponentOpenFGA,
		config.ComponentValkey,
		config.ComponentSTS,
		config.ComponentExtAuthz,
		config.ComponentLogging,
		config.ComponentTelemetry,
		config.ComponentShutdown,
	)
	if err != nil {
		return err
	}

	logger := cfg.Logging.SetupLogger(cfg.Telemetry.ServiceName, version.Version)

	tracer, tracerShutdown, err := cfg.Telemetry.SetupTelemetry(ctx, logger)
	if err != nil {
		return fmt.Errorf("failed to setup telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Server.GracefulShutdownTimeout)
		defer cancel()
		if shutdownErr := tracerShutdown(shutdownCtx); shutdownErr != nil {
			logger.ErrorContext(shutdownCtx, "Failed to shutdown telemetry", "error", shutdownErr)
		}
	}()

	// Initialize integrations and services
	integrations, err := config.InitializeIntegrations(ctx, cfg, logger, tracer)
	if err != nil {
		return fmt.Errorf("failed to initialize integrations: %w", err)
	}
	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Server.GracefulShutdownTimeout)
		defer cancel()
		_ = integrations.CleanupIntegrations(cleanupCtx, logger)
	}()

	// This is a one-off debugging command, not continuously scraped, so the registry is discarded.
	services := integrations.InitializeServices(tracer, logger, metrics.NewRegistry())

	logger.InfoContext(ctx, "Calling Check method",
		"method", checkMethod,
		"path", checkPath,
		"host", checkHost,
		"has_cookie", strings.TrimSpace(checkCookie) != "",
		"has_token", strings.TrimSpace(checkToken) != "",
	)

	// Call the Check method
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	resp, err := services.ExternalAuthz.Check(checkCtx, checkReq)
	if err != nil {
		return fmt.Errorf("check call failed: %w", err)
	}

	return formatCheckResponse(cmd, resp)
}

func formatCheckResponse(cmd *cobra.Command, resp *authv3.CheckResponse) error {
	if resp == nil {
		return fmt.Errorf("received nil check response")
	}

	out := cmd.OutOrStdout()
	_, _ = fmt.Fprintln(out, "\n=== Check Response ===")
	_, _ = fmt.Fprintf(out, "Status Code: %d\n", resp.GetStatus().GetCode())
	_, _ = fmt.Fprintf(out, "Status Message: %s\n", resp.GetStatus().GetMessage())

	switch httpResp := resp.GetHttpResponse().(type) {
	case *authv3.CheckResponse_OkResponse:
		_, _ = fmt.Fprintln(out, "\n✅ Request ALLOWED")
		if httpResp.OkResponse != nil && len(httpResp.OkResponse.GetHeaders()) > 0 {
			_, _ = fmt.Fprintln(out, "\nHeaders to add to upstream request:")
			for _, header := range httpResp.OkResponse.GetHeaders() {
				key := header.GetHeader().GetKey()
				val := header.GetHeader().GetValue()
				if isSensitiveHeader(key) {
					val = "[redacted]"
				}
				_, _ = fmt.Fprintf(out, "  %s: %s\n", key, val)
			}
		}
	case *authv3.CheckResponse_DeniedResponse:
		_, _ = fmt.Fprintln(out, "\n❌ Request DENIED")
		if httpResp.DeniedResponse != nil {
			if status := httpResp.DeniedResponse.GetStatus(); status != nil {
				statusCode := status.GetCode()
				statusName := typev3.StatusCode_name[int32(statusCode)]
				_, _ = fmt.Fprintf(out, "HTTP Status: %d (%s)\n", statusCode, statusName)
			}
			if body := httpResp.DeniedResponse.GetBody(); body != "" {
				_, _ = fmt.Fprintf(out, "Response Body: %s\n", body)
			}
		}
	default:
		return fmt.Errorf("unexpected check response type: %T", resp.GetHttpResponse())
	}

	return nil
}
