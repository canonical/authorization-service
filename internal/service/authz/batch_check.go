// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/canonical/authorization-service/api/v1"
	fgaIntegration "github.com/canonical/authorization-service/internal/integration/openfga"
)

const (
	// MaxBatchCheckItems is OpenFGA's maximum number of checks per BatchCheck call.
	MaxBatchCheckItems = 50
	// MaxBatchCheckContextualTuples is OpenFGA's maximum number of contextual tuples per check item.
	MaxBatchCheckContextualTuples = 100

	defaultBatchCheckTimeout = 10 * time.Second
)

// BatchCheckFGAClient is the narrow consumer interface required by BatchCheckService.
type BatchCheckFGAClient interface {
	BatchCheck(ctx context.Context) client.SdkClientBatchCheckRequestInterface
}

// BatchCheckMetrics is the observability seam for AuthorizationCheckService.BatchCheck.
type BatchCheckMetrics interface {
	RecordBatchCheck(result string, itemCount int, duration time.Duration)
}

// NoopBatchCheckMetrics is a BatchCheckMetrics implementation that records nothing.
type NoopBatchCheckMetrics struct{}

// RecordBatchCheck implements BatchCheckMetrics as a no-op.
func (NoopBatchCheckMetrics) RecordBatchCheck(string, int, time.Duration) {}

// BatchCheckServiceInterface defines the contract exposed by BatchCheckService.
type BatchCheckServiceInterface interface {
	Register(grpcServer *grpc.Server)
	BatchCheck(ctx context.Context, req *v1.BatchCheckRequest) (*v1.BatchCheckResponse, error)
}

var (
	_ BatchCheckFGAClient        = (fgaIntegration.OpenFGAClientInterface)(nil)
	_ BatchCheckServiceInterface = (*BatchCheckService)(nil)
)

// BatchCheckService implements authorization.service.api.v1.AuthorizationCheckServiceServer
// by forwarding validated batches directly to OpenFGA's BatchCheck API.
type BatchCheckService struct {
	v1.UnimplementedAuthorizationCheckServiceServer

	fga        BatchCheckFGAClient
	fgaTimeout time.Duration
	metrics    BatchCheckMetrics
	logger     *slog.Logger
	tracer     trace.Tracer
}

// NewBatchCheckService constructs a BatchCheckService. Nil optional dependencies
// default to safe no-op implementations and non-positive fgaTimeout defaults to 10s.
func NewBatchCheckService(
	fga BatchCheckFGAClient,
	fgaTimeout time.Duration,
	metrics BatchCheckMetrics,
	logger *slog.Logger,
	tracer trace.Tracer,
) *BatchCheckService {
	if fgaTimeout <= 0 {
		fgaTimeout = defaultBatchCheckTimeout
	}
	if metrics == nil {
		metrics = NoopBatchCheckMetrics{}
	}
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if tracer == nil {
		tracer = noop.NewTracerProvider().Tracer("authz")
	}

	return &BatchCheckService{
		fga:        fga,
		fgaTimeout: fgaTimeout,
		metrics:    metrics,
		logger:     logger,
		tracer:     tracer,
	}
}

// Register registers AuthorizationCheckService with the gRPC server.
func (s *BatchCheckService) Register(grpcServer *grpc.Server) {
	v1.RegisterAuthorizationCheckServiceServer(grpcServer, s)
}

// BatchCheck validates 1..50 check items, forwards them to OpenFGA BatchCheck with
// positional correlation IDs, and returns positional results preserving per-item errors.
func (s *BatchCheckService) BatchCheck(ctx context.Context, req *v1.BatchCheckRequest) (*v1.BatchCheckResponse, error) {
	ctx, span := s.tracer.Start(ctx, "authz.BatchCheckService.BatchCheck")
	defer span.End()

	start := time.Now()

	checks := req.GetChecks()
	if len(checks) == 0 {
		s.metrics.RecordBatchCheck("invalid_argument", 0, time.Since(start))
		return nil, status.Errorf(codes.InvalidArgument, "checks must contain between 1 and %d items", MaxBatchCheckItems)
	}
	if len(checks) > MaxBatchCheckItems {
		s.metrics.RecordBatchCheck("invalid_argument", len(checks), time.Since(start))
		return nil, status.Errorf(codes.InvalidArgument, "checks count %d exceeds maximum of %d", len(checks), MaxBatchCheckItems)
	}

	fgaChecks, err := buildFGABatchCheckItems(checks)
	if err != nil {
		s.metrics.RecordBatchCheck("invalid_argument", len(checks), time.Since(start))
		s.logger.DebugContext(ctx, "Rejected invalid BatchCheck request", "check_count", len(checks), "error", err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if s.fga == nil {
		s.metrics.RecordBatchCheck("openfga_error", len(checks), time.Since(start))
		s.logger.ErrorContext(ctx, "OpenFGA client is nil in BatchCheckService")
		return nil, status.Error(codes.Internal, "authorization backend is not configured")
	}

	fgaCtx, cancel := context.WithTimeout(ctx, s.fgaTimeout)
	defer cancel()

	resp, err := s.fga.
		BatchCheck(fgaCtx).
		Body(client.ClientBatchCheckRequest{Checks: fgaChecks}).
		Execute()
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(fgaCtx.Err(), context.DeadlineExceeded) {
			s.metrics.RecordBatchCheck("timeout", len(checks), time.Since(start))
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck timed out", "check_count", len(checks), "error", err)
			return nil, status.Error(codes.DeadlineExceeded, "authorization check timed out")
		}
		if errors.Is(err, context.Canceled) {
			s.metrics.RecordBatchCheck("openfga_error", len(checks), time.Since(start))
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck canceled", "check_count", len(checks), "error", err)
			return nil, status.Error(codes.Canceled, "authorization check canceled")
		}
		s.metrics.RecordBatchCheck("openfga_error", len(checks), time.Since(start))
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck failed", "check_count", len(checks), "error", err)
		return nil, status.Error(codes.Unavailable, "authorization backend unavailable")
	}

	if resp == nil {
		s.metrics.RecordBatchCheck("openfga_error", len(checks), time.Since(start))
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck returned nil response", "check_count", len(checks))
		return nil, status.Error(codes.Internal, "authorization backend returned no results")
	}

	resultsMap, ok := resp.GetResultOk()
	if !ok || resultsMap == nil {
		s.metrics.RecordBatchCheck("openfga_error", len(checks), time.Since(start))
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck returned empty result map", "check_count", len(checks))
		return nil, status.Error(codes.Internal, "authorization backend returned no results")
	}

	results := make([]*v1.BatchCheckSingleResult, len(checks))
	for i := range checks {
		itemRes, exists := (*resultsMap)[strconv.Itoa(i)]
		if !exists {
			results[i] = &v1.BatchCheckSingleResult{
				Allowed: false,
				Error:   "missing result from authorization backend",
			}
			continue
		}
		if itemRes.HasError() {
			results[i] = &v1.BatchCheckSingleResult{
				Allowed: false,
				Error:   formatOpenFGACheckError(itemRes.GetError()),
			}
			continue
		}
		allowed, ok := itemRes.GetAllowedOk()
		if !ok || allowed == nil {
			results[i] = &v1.BatchCheckSingleResult{
				Allowed: false,
				Error:   "missing decision from authorization backend",
			}
			continue
		}
		results[i] = &v1.BatchCheckSingleResult{
			Allowed: *allowed,
		}
	}

	s.metrics.RecordBatchCheck("ok", len(checks), time.Since(start))
	s.logger.DebugContext(ctx, "BatchCheck completed", "check_count", len(checks))
	return &v1.BatchCheckResponse{Results: results}, nil
}

type contextualTupleKey struct {
	user     string
	relation string
	object   string
}

func buildFGABatchCheckItems(checks []*v1.BatchCheckItem) ([]client.ClientBatchCheckItem, error) {
	items := make([]client.ClientBatchCheckItem, len(checks))
	for i, check := range checks {
		if check == nil {
			return nil, fmt.Errorf("checks[%d] must not be nil", i)
		}
		if err := validateCheckSubject(check.GetUser()); err != nil {
			return nil, fmt.Errorf("checks[%d].user: %w", i, err)
		}
		if err := validateCheckRelation(check.GetRelation()); err != nil {
			return nil, fmt.Errorf("checks[%d].relation: %w", i, err)
		}
		if err := validateCheckObject(check.GetObject()); err != nil {
			return nil, fmt.Errorf("checks[%d].object: %w", i, err)
		}

		contextual, err := buildCheckContextualTuples(i, check.GetContextualTuples())
		if err != nil {
			return nil, err
		}

		var checkCtx *map[string]any
		if st := check.GetContext(); st != nil && len(st.GetFields()) > 0 {
			m := st.AsMap()
			checkCtx = &m
		}

		items[i] = client.ClientBatchCheckItem{
			User:             check.GetUser(),
			Relation:         check.GetRelation(),
			Object:           check.GetObject(),
			CorrelationId:    strconv.Itoa(i),
			ContextualTuples: contextual,
			Context:          checkCtx,
		}
	}
	return items, nil
}

func buildCheckContextualTuples(checkIdx int, raw []*v1.TupleKey) ([]client.ClientContextualTupleKey, error) {
	if len(raw) == 0 {
		return nil, nil
	}

	capHint := min(len(raw), MaxBatchCheckContextualTuples)
	seen := make(map[contextualTupleKey]struct{}, capHint)
	contextual := make([]client.ClientContextualTupleKey, 0, capHint)

	for j, tuple := range raw {
		if tuple == nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d] must not be nil", checkIdx, j)
		}
		user := tuple.GetUser()
		relation := tuple.GetRelation()
		object := tuple.GetObject()

		if err := validateCheckSubject(user); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].user: %w", checkIdx, j, err)
		}
		if err := validateCheckRelation(relation); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].relation: %w", checkIdx, j, err)
		}
		if err := validateCheckObject(object); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].object: %w", checkIdx, j, err)
		}

		key := contextualTupleKey{user: user, relation: relation, object: object}
		if _, exists := seen[key]; exists {
			continue
		}
		if len(contextual) >= MaxBatchCheckContextualTuples {
			return nil, fmt.Errorf("checks[%d].contextual_tuples exceeds maximum of %d unique tuples", checkIdx, MaxBatchCheckContextualTuples)
		}
		seen[key] = struct{}{}
		contextual = append(contextual, client.ClientContextualTupleKey{
			User:     user,
			Relation: relation,
			Object:   object,
		})
	}

	return contextual, nil
}

func validateCheckSubject(v string) error {
	if v == "" || hasSpaceOrControl(v) {
		return fmt.Errorf("%q is not in \"type:id\" or \"type:id#relation\" form", v)
	}
	base, rel, hasRel := strings.Cut(v, "#")
	if hasRel && (rel == "" || strings.ContainsAny(rel, ":#")) {
		return fmt.Errorf("%q has an invalid userset relation", v)
	}
	typ, id, ok := strings.Cut(base, ":")
	if !ok || typ == "" || id == "" || strings.Contains(typ, "#") {
		return fmt.Errorf("%q is not in \"type:id\" or \"type:id#relation\" form", v)
	}
	return nil
}

func validateCheckRelation(v string) error {
	if v == "" || hasSpaceOrControl(v) || strings.ContainsAny(v, ":#") {
		return fmt.Errorf("%q must be a non-empty relation name", v)
	}
	return nil
}

func validateCheckObject(v string) error {
	if v == "" || hasSpaceOrControl(v) || strings.Contains(v, "#") {
		return fmt.Errorf("%q is not in \"type:id\" form", v)
	}
	typ, id, ok := strings.Cut(v, ":")
	if !ok || typ == "" || id == "" {
		return fmt.Errorf("%q is not in \"type:id\" form", v)
	}
	return nil
}

func hasSpaceOrControl(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func formatOpenFGACheckError(err openfga.CheckError) string {
	if msg := err.GetMessage(); msg != "" {
		return msg
	}
	if err.HasInputError() {
		return fmt.Sprintf("input error: %s", err.GetInputError())
	}
	if err.HasInternalError() {
		return fmt.Sprintf("internal error: %s", err.GetInternalError())
	}
	return "unknown OpenFGA check error"
}
