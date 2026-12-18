// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rest

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/health"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/metrics"
)

// requestIDHeader is the HTTP header carrying the request ID, forwarded from
// or generated at the REST edge, echoed back to the caller, and bridged into
// the outgoing gRPC call's metadata (see requestIDAnnotator) so both sides of
// the in-process proxy log the same ID.
const requestIDHeader = "X-Request-Id"

// requestIDMetadataKey is the gRPC metadata key requestIDAnnotator forwards
// the request ID under; must match server/grpc's requestIDInterceptor.
const requestIDMetadataKey = "x-request-id"

// ServerConfig represents server configuration
type ServerConfig interface {
	GetHTTPAddress() string
}

// Gateway represents the REST API gateway
type Gateway struct {
	server *http.Server
	mux    *runtime.ServeMux
	logger *slog.Logger
}

// NewGateway creates a new REST API gateway. reg registers the request-count
// and latency collectors; pass a fresh internal/metrics.NewRegistry() per process.
func NewGateway(cfg ServerConfig, reg *prometheus.Registry, logger *slog.Logger) (*Gateway, error) {
	mux := runtime.NewServeMux(
		runtime.WithMetadata(requestIDAnnotator),
		runtime.WithIncomingHeaderMatcher(managementHeaderMatcher),
		runtime.WithForwardResponseOption(acceptedStatusModifier),
	)
	if err := mux.HandlePath(http.MethodGet, "/healthz", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		health.HandleHealthz(w, r)
	}); err != nil {
		return nil, fmt.Errorf("failed to register healthz handler: %w", err)
	}

	gateway := &Gateway{
		mux:    mux,
		logger: logger,
	}

	restMetrics := metrics.NewRESTMetrics(reg)
	server := &http.Server{
		Addr:    cfg.GetHTTPAddress(),
		Handler: requestIDMiddleware(restMetrics.Middleware(loggingMiddleware(mux, logger))),
	}

	gateway.server = server

	return gateway, nil
}

// Start starts the REST gateway and connects to the gRPC server
func (g *Gateway) Start(grpcAddress string) error {
	// Connect to gRPC server
	conn, err := grpc.NewClient(
		grpcAddress,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		return fmt.Errorf("failed to connect to gRPC server: %w", err)
	}
	defer conn.Close()

	// Register the ReBAC management service handler, mapping async mutations to
	// HTTP 202 Accepted with a Location header pointing at the operation.
	err = messagesv1.RegisterRebacManagementServiceHandler(context.Background(), g.mux, conn)
	if err != nil {
		return fmt.Errorf("failed to register ReBAC management service handler: %w", err)
	}

	g.logger.Info("REST gateway listening", "address", g.server.Addr)
	return g.server.ListenAndServe()
}

// Shutdown gracefully shuts down the gateway, forcing close if ctx expires.
func (g *Gateway) Shutdown(ctx context.Context) error {
	g.logger.InfoContext(ctx, "Shutting down REST gateway")
	if err := g.server.Shutdown(ctx); err != nil {
		return errors.Join(err, g.server.Close())
	}
	return nil
}

// managementHeaderMatcher maps the REST idempotency header into the gRPC
// metadata key the management handlers read. grpc-gateway v2.30.0 already
// forwards Authorization as "authorization", so the matcher deliberately does
// not map it again. It also does not forward Grpc-Metadata-* request headers,
// so a client cannot smuggle a second authorization value alongside the real
// Authorization header.
func managementHeaderMatcher(key string) (string, bool) {
	canonical := http.CanonicalHeaderKey(key)
	switch canonical {
	case "Authorization":
		// The built-in pass-through supplies "authorization". Returning false
		// also stops DefaultHeaderMatcher from adding a second copy under the
		// grpcgateway- prefix.
		return "", false
	case "Idempotency-Key":
		return "idempotency-key", true
	}
	if strings.HasPrefix(canonical, "Grpc-Metadata-") {
		return "", false
	}
	return runtime.DefaultHeaderMatcher(key)
}

// acceptedStatusModifier translates the gRPC `x-http-status: 202` header set by
// asynchronous management mutations into an HTTP 202 Accepted response and
// surfaces the operation Location header set alongside it.
func acceptedStatusModifier(ctx context.Context, w http.ResponseWriter, _ proto.Message) error {
	md, ok := runtime.ServerMetadataFromContext(ctx)
	if !ok {
		return nil
	}
	// The default outgoing header matcher would otherwise expose these as
	// Grpc-Metadata-* response headers.
	w.Header().Del("Grpc-Metadata-Location")
	w.Header().Del("Grpc-Metadata-X-Http-Status")
	if loc := md.HeaderMD.Get("location"); len(loc) > 0 {
		w.Header().Set("Location", loc[0])
	}
	if st := md.HeaderMD.Get("x-http-status"); len(st) > 0 && st[0] == "202" {
		w.WriteHeader(http.StatusAccepted)
	}
	return nil
}

// requestIDMiddleware sets the request ID for the request if not present in
// requestIDHeader from the incoming request, stores it in the context for
// downstream logging, and echoes it back as a response header. It also
// normalizes the request's own header so requestIDAnnotator can forward id
// into the proxied gRPC call. It must wrap everything else, including
// metrics middleware, so every later handler can log the request ID.
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := r.Header.Get(requestIDHeader)
		if requestID == "" {
			requestID = uuid.NewString()
			r.Header.Set(requestIDHeader, requestID)
		}

		w.Header().Set(requestIDHeader, requestID)
		next.ServeHTTP(w, r.WithContext(logging.ContextWithRequestID(r.Context(), requestID)))
	})
}

// requestIDAnnotator forwards the REST request ID into the outgoing gRPC
// call's metadata, so requestIDInterceptor on the gRPC side reuses it
// instead of generating a second one for the same logical request.
func requestIDAnnotator(_ context.Context, r *http.Request) metadata.MD {
	requestID := r.Header.Get(requestIDHeader)
	if requestID == "" {
		return nil
	}
	return metadata.Pairs(requestIDMetadataKey, requestID)
}

// statusRecorder wraps an http.ResponseWriter to capture the status code
// written by the handler for logging.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// loggingMiddleware logs HTTP requests
func loggingMiddleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}

		next.ServeHTTP(rec, r)

		logger.InfoContext(r.Context(), "HTTP request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(),
			"remote", r.RemoteAddr,
			"request_id", logging.RequestIDFromContext(r.Context()),
		)
	})
}
