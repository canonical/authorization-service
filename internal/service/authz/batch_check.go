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
	"unicode/utf8"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	fgaIntegration "github.com/canonical/authorization-service/internal/integration/openfga"
)

const (
	// MaxBatchCheckItems is our per-request limit on checks in a single BatchCheck call.
	MaxBatchCheckItems = 50
	// MaxBatchCheckContextualTuples is OpenFGA's maximum number of contextual tuples per check item.
	MaxBatchCheckContextualTuples = 100

	maxSubjectBytes  = 512
	maxObjectBytes   = 256
	maxRelationChars = 50

	defaultBatchCheckTimeout = 10 * time.Second
)

// BatchCheckFGAClient is the narrow consumer interface required by BatchCheckService.
type BatchCheckFGAClient interface {
	BatchCheck(ctx context.Context) client.SdkClientBatchCheckRequestInterface
}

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

	checks := req.GetChecks()
	if len(checks) == 0 {
		return nil, status.Errorf(codes.InvalidArgument, "checks must contain between 1 and %d items", MaxBatchCheckItems)
	}
	if len(checks) > MaxBatchCheckItems {
		return nil, status.Errorf(codes.InvalidArgument, "checks count %d exceeds maximum of %d", len(checks), MaxBatchCheckItems)
	}

	fgaChecks, err := buildFGABatchCheckItems(checks)
	if err != nil {
		s.logger.DebugContext(ctx, "Rejected invalid BatchCheck request", "check_count", len(checks), "error", err)
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	if s.fga == nil {
		s.metrics.IncBackendError("openfga_error")
		s.logger.ErrorContext(ctx, "OpenFGA client is nil in BatchCheckService")
		return nil, status.Error(codes.Internal, "authorization backend is not configured")
	}

	fgaCtx, cancel := context.WithTimeout(ctx, s.fgaTimeout)
	defer cancel()

	fgaStart := time.Now()
	resp, err := s.fga.
		BatchCheck(fgaCtx).
		Body(client.ClientBatchCheckRequest{Checks: fgaChecks}).
		Execute()
	s.metrics.ObserveOpenFGACheck(time.Since(fgaStart))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(fgaCtx.Err(), context.DeadlineExceeded) {
			s.metrics.IncBackendError("timeout")
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck timed out", "check_count", len(checks), "error", err)
			return nil, status.Error(codes.DeadlineExceeded, "authorization check timed out")
		}
		if errors.Is(err, context.Canceled) {
			s.metrics.IncBackendError("canceled")
			s.logger.DebugContext(ctx, "OpenFGA BatchCheck canceled", "check_count", len(checks), "error", err)
			return nil, status.Error(codes.Canceled, "authorization check canceled")
		}
		var validationErr openfga.FgaApiValidationError
		if errors.As(err, &validationErr) {
			s.metrics.IncBackendError("invalid_argument")
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck rejected invalid input", "check_count", len(checks), "error", err)
			return nil, status.Error(codes.InvalidArgument, "invalid authorization check input")
		}
		s.metrics.IncBackendError("openfga_error")
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck failed", "check_count", len(checks), "error", err)
		return nil, status.Error(codes.Unavailable, "authorization backend unavailable")
	}

	if resp == nil {
		s.metrics.IncBackendError("openfga_error")
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck returned nil response", "check_count", len(checks))
		return nil, status.Error(codes.Internal, "authorization backend returned no results")
	}

	resultsMap, ok := resp.GetResultOk()
	if !ok || resultsMap == nil {
		s.metrics.IncBackendError("openfga_error")
		s.logger.ErrorContext(ctx, "OpenFGA BatchCheck returned empty result map", "check_count", len(checks))
		return nil, status.Error(codes.Internal, "authorization backend returned no results")
	}

	var allowedCount, deniedCount, errCount int
	results := make([]*v1.BatchCheckSingleResult, len(checks))
	for i := range checks {
		itemRes, exists := (*resultsMap)[strconv.Itoa(i)]
		if !exists {
			errCount++
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck item missing result", "index", i)
			results[i] = &v1.BatchCheckSingleResult{
				Allowed:   false,
				Error:     "missing result from authorization backend",
				ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNKNOWN,
			}
			continue
		}
		if itemRes.HasError() {
			errCount++
			msg, errCode := formatOpenFGACheckError(itemRes.GetError())
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck item returned error", "index", i, "error_code", errCode.String(), "error", msg)
			results[i] = &v1.BatchCheckSingleResult{
				Allowed:   false,
				Error:     msg,
				ErrorCode: errCode,
			}
			continue
		}
		allowed, ok := itemRes.GetAllowedOk()
		if !ok || allowed == nil {
			errCount++
			s.logger.WarnContext(ctx, "OpenFGA BatchCheck item missing decision", "index", i)
			results[i] = &v1.BatchCheckSingleResult{
				Allowed:   false,
				Error:     "missing decision from authorization backend",
				ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNKNOWN,
			}
			continue
		}
		if *allowed {
			allowedCount++
		} else {
			deniedCount++
		}
		results[i] = &v1.BatchCheckSingleResult{
			Allowed: *allowed,
		}
	}

	s.metrics.RecordBatchItems(allowedCount, deniedCount, errCount)
	s.logger.DebugContext(ctx, "BatchCheck completed",
		"check_count", len(checks),
		"allowed_count", allowedCount,
		"denied_count", deniedCount,
		"error_count", errCount,
	)
	return &v1.BatchCheckResponse{Results: results}, nil
}

type contextualTupleKey struct {
	subject  string
	relation string
	object   string
}

func buildFGABatchCheckItems(checks []*v1.BatchCheckItem) ([]client.ClientBatchCheckItem, error) {
	items := make([]client.ClientBatchCheckItem, len(checks))
	for i, check := range checks {
		if check == nil {
			return nil, fmt.Errorf("checks[%d] must not be nil", i)
		}
		if err := validateCheckSubject(check.GetSubject()); err != nil {
			return nil, fmt.Errorf("checks[%d].subject: %w", i, err)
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

		items[i] = client.ClientBatchCheckItem{
			User:             check.GetSubject(),
			Relation:         check.GetRelation(),
			Object:           check.GetObject(),
			CorrelationId:    strconv.Itoa(i),
			ContextualTuples: contextual,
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
		subject := tuple.GetSubject()
		relation := tuple.GetRelation()
		object := tuple.GetObject()

		if err := validateCheckSubject(subject); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].subject: %w", checkIdx, j, err)
		}
		if err := validateCheckRelation(relation); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].relation: %w", checkIdx, j, err)
		}
		if err := validateCheckObject(object); err != nil {
			return nil, fmt.Errorf("checks[%d].contextual_tuples[%d].object: %w", checkIdx, j, err)
		}

		key := contextualTupleKey{subject: subject, relation: relation, object: object}
		if _, exists := seen[key]; exists {
			continue
		}
		if len(contextual) >= MaxBatchCheckContextualTuples {
			return nil, fmt.Errorf("checks[%d].contextual_tuples exceeds maximum of %d unique tuples", checkIdx, MaxBatchCheckContextualTuples)
		}
		seen[key] = struct{}{}
		contextual = append(contextual, client.ClientContextualTupleKey{
			User:     subject,
			Relation: relation,
			Object:   object,
		})
	}

	return contextual, nil
}

func validateCheckSubject(v string) error {
	if v == "" || len(v) > maxSubjectBytes || hasSpaceOrControl(v) {
		return fmt.Errorf("%q must be a non-empty \"type:id\" or \"type:id#relation\" up to %d bytes", v, maxSubjectBytes)
	}
	base, rel, hasRel := strings.Cut(v, "#")
	if hasRel {
		if err := validateCheckRelation(rel); err != nil {
			return fmt.Errorf("%q has an invalid userset relation: %w", v, err)
		}
	}
	typ, id, ok := strings.Cut(base, ":")
	if !ok || typ == "" || id == "" || strings.Contains(typ, "#") {
		return fmt.Errorf("%q is not in \"type:id\" or \"type:id#relation\" form", v)
	}
	return nil
}

func validateCheckRelation(v string) error {
	if v == "" || utf8.RuneCountInString(v) > maxRelationChars || hasSpaceOrControl(v) || strings.ContainsAny(v, ":#@") {
		return fmt.Errorf("%q must be a non-empty relation name up to %d characters without ':', '#', or '@'", v, maxRelationChars)
	}
	return nil
}

func validateCheckObject(v string) error {
	if v == "" || len(v) > maxObjectBytes || hasSpaceOrControl(v) || strings.Contains(v, "#") {
		return fmt.Errorf("%q must be a non-empty \"type:id\" up to %d bytes", v, maxObjectBytes)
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

func formatOpenFGACheckError(err openfga.CheckError) (string, v1.BatchCheckErrorCode) {
	code := v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNKNOWN
	if err.HasInputError() {
		code = v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INPUT_ERROR
	} else if err.HasInternalError() {
		code = v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INTERNAL_ERROR
	}

	if msg := err.GetMessage(); msg != "" {
		return msg, code
	}
	if err.HasInputError() {
		return fmt.Sprintf("input error: %s", err.GetInputError()), code
	}
	if err.HasInternalError() {
		return fmt.Sprintf("internal error: %s", err.GetInternalError()), code
	}
	return "unknown OpenFGA check error", code
}
