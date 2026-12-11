// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/openfga/go-sdk/client"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rulesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/repository"
)

const defaultExternalTimeout = 10 * time.Second

// Compile-time check.
var _ rulesv1.RuleIngestionServiceServer = (*RuleIngestionServer)(nil)

type noopRuleIngestMetrics struct{}

func (noopRuleIngestMetrics) RecordRuleIngest(string, time.Duration) {}

// RuleIngestionServer implements rulesv1.RuleIngestionServiceServer.
// The deployment network is the access-control boundary. The server does not
// authenticate or authorize callers.
type RuleIngestionServer struct {
	rulesv1.UnimplementedRuleIngestionServiceServer

	fga        openfga.OpenFGAClientInterface
	fgaModelID string
	db         postgres.DBClientInterface
	repo       RuleIngestRepository
	metrics    RuleIngestMetrics
	logger     *slog.Logger
}

// NewRuleIngestionServer constructs a RuleIngestionServer.
func NewRuleIngestionServer(
	fga openfga.OpenFGAClientInterface,
	fgaModelID string,
	db postgres.DBClientInterface,
	repo RuleIngestRepository,
	metrics RuleIngestMetrics,
	logger *slog.Logger,
) *RuleIngestionServer {
	if metrics == nil {
		metrics = noopRuleIngestMetrics{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &RuleIngestionServer{
		fga:        fga,
		fgaModelID: fgaModelID,
		db:         db,
		repo:       repo,
		metrics:    metrics,
		logger:     logger,
	}
}

// Register registers RuleIngestionService with grpcServer.
func (s *RuleIngestionServer) Register(grpcServer *grpc.Server) {
	rulesv1.RegisterRuleIngestionServiceServer(grpcServer, s)
}

// IngestServiceRules validates and atomically applies, or dry-run validates, a
// federated service's route rule set. It does not authenticate or authorize the
// caller.
func (s *RuleIngestionServer) IngestServiceRules(
	ctx context.Context,
	req *rulesv1.IngestServiceRulesRequest,
) (*rulesv1.IngestServiceRulesResponse, error) {
	start := time.Now()
	resultLabel := "error"
	defer func() {
		s.metrics.RecordRuleIngest(resultLabel, time.Since(start))
	}()

	serviceSlug := strings.TrimSpace(req.GetService())
	if serviceSlug == "" {
		resultLabel = "invalid"
		return nil, invalidArgumentWithViolations("service", "service must not be empty")
	}

	seedFile := protoToSeedFile(req, serviceSlug)
	var validationErrs []error
	if err := ValidateSeedFile(seedFile); err != nil {
		validationErrs = append(validationErrs, flattenErrors(err)...)
	}

	typeRelations, err := s.loadLiveTypeRelations(ctx)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to read live OpenFGA authorization model", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to read active authorization model")
	}

	if err := CrossValidateRulesWithTypeRelations(typeRelations, []rules.SeedFile{seedFile}); err != nil {
		validationErrs = append(validationErrs, flattenErrors(err)...)
	}

	if len(validationErrs) > 0 {
		resultLabel = "invalid"
		return nil, invalidArgumentFromErrors(validationErrs)
	}

	warnings := s.collectOverlapWarnings(ctx, serviceSlug, seedFile.Rules)

	if req.GetDryRun() {
		activeRev := ""
		stored, err := s.repo.GetServiceRulesBySlug(ctx, serviceSlug)
		if err != nil && !errors.Is(err, repository.ErrServiceRulesNotFound) {
			s.logger.ErrorContext(ctx, "Failed to read active revision during dry-run", "service", serviceSlug, "error", err)
			return nil, status.Error(codes.Internal, "failed to read active revision")
		}
		if stored != nil {
			activeRev = stored.Revision
		}
		resultLabel = "validated"
		s.logger.InfoContext(ctx, "Dry-run rule validation succeeded",
			"service", serviceSlug, "incoming_revision", seedFile.Revision,
			"active_revision", activeRev, "warning_count", len(warnings))
		return &rulesv1.IngestServiceRulesResponse{
			Status:         rulesv1.IngestStatus_INGEST_STATUS_VALIDATED,
			ActiveRevision: activeRev,
			Warnings:       warnings,
		}, nil
	}

	compiledRules, err := compileSeedRules(seedFile.Rules)
	if err != nil {
		resultLabel = "invalid"
		return nil, invalidArgumentWithViolations("rules", err.Error())
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to begin rule ingestion transaction", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to begin transaction")
	}
	defer func() { _ = tx.Rollback(ctx) }()

	serviceID, err := s.repo.UpsertFederatedService(ctx, tx, seedFile.Service, seedFile.Description)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to upsert federated service", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to persist service")
	}

	if err := s.repo.LockFederatedService(ctx, tx, serviceID); err != nil {
		s.logger.ErrorContext(ctx, "Failed to lock federated service", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to lock service")
	}

	dbRevision, found, err := s.repo.GetCurrentRevision(ctx, tx, serviceID)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to read current rule revision", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to read current revision")
	}

	if found && !req.GetForce() {
		switch cmp := CompareRevision(seedFile.Revision, dbRevision); {
		case cmp < 0:
			resultLabel = "skipped"
			s.logger.InfoContext(ctx, "Skipped rule ingestion (rollforward-only)",
				"service", serviceSlug, "incoming_revision", seedFile.Revision,
				"active_revision", dbRevision, "warning_count", len(warnings))
			return &rulesv1.IngestServiceRulesResponse{
				Status:         rulesv1.IngestStatus_INGEST_STATUS_SKIPPED,
				ActiveRevision: dbRevision,
				Warnings:       warnings,
			}, nil
		case cmp == 0:
			current, err := s.repo.GetCurrentRules(ctx, tx, serviceID)
			if err != nil {
				s.logger.ErrorContext(ctx, "Failed to read active rules for revision comparison", "service", serviceSlug, "error", err)
				return nil, status.Error(codes.Internal, "failed to read active rules")
			}
			if ruleSetsEqual(seedFile.Rules, current.Rules) {
				resultLabel = "skipped"
				s.logger.InfoContext(ctx, "Skipped identical rule ingestion",
					"service", serviceSlug, "incoming_revision", seedFile.Revision,
					"active_revision", dbRevision, "warning_count", len(warnings))
				return &rulesv1.IngestServiceRulesResponse{
					Status:         rulesv1.IngestStatus_INGEST_STATUS_SKIPPED,
					ActiveRevision: dbRevision,
					Warnings:       warnings,
				}, nil
			}
			resultLabel = "skipped"
			s.logger.WarnContext(ctx, "Rejected same-revision rule ingestion with different content",
				"service", serviceSlug, "incoming_revision", seedFile.Revision,
				"active_revision", dbRevision)
			return &rulesv1.IngestServiceRulesResponse{
				Status:         rulesv1.IngestStatus_INGEST_STATUS_REJECTED_SAME_REVISION,
				ActiveRevision: dbRevision,
				Warnings:       warnings,
			}, status.Errorf(codes.FailedPrecondition,
				"revision %q is already active for service %q with different content", dbRevision, serviceSlug)
		}
	}

	if found && req.GetForce() {
		warnings = append(warnings, fmt.Sprintf("forced overwrite: replaced active revision %s", dbRevision))
	}

	if err := s.repo.ReplaceServiceRules(ctx, tx, serviceID, seedFile.Revision, compiledRules); err != nil {
		s.logger.ErrorContext(ctx, "Failed to replace service rules", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to persist rules")
	}

	if err := tx.Commit(ctx); err != nil {
		s.logger.ErrorContext(ctx, "Failed to commit rule ingestion transaction", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to commit rules")
	}

	resultLabel = "applied"
	s.logger.InfoContext(ctx, "Applied service rules",
		"service", serviceSlug, "incoming_revision", seedFile.Revision,
		"active_revision", seedFile.Revision, "warning_count", len(warnings))

	return &rulesv1.IngestServiceRulesResponse{
		Status:         rulesv1.IngestStatus_INGEST_STATUS_APPLIED,
		ActiveRevision: seedFile.Revision,
		Warnings:       warnings,
	}, nil
}

// GetServiceRules returns the active revision, description, and route rules for a service.
func (s *RuleIngestionServer) GetServiceRules(
	ctx context.Context,
	req *rulesv1.GetServiceRulesRequest,
) (*rulesv1.GetServiceRulesResponse, error) {
	serviceSlug := strings.TrimSpace(req.GetService())
	if serviceSlug == "" {
		return nil, invalidArgumentWithViolations("service", "service must not be empty")
	}

	stored, err := s.repo.GetServiceRulesBySlug(ctx, serviceSlug)
	if err != nil {
		if errors.Is(err, repository.ErrServiceRulesNotFound) {
			return nil, status.Errorf(codes.NotFound, "no rules found for service %q", serviceSlug)
		}
		s.logger.ErrorContext(ctx, "Failed to query service rules", "service", serviceSlug, "error", err)
		return nil, status.Error(codes.Internal, "failed to query service rules")
	}

	for _, rule := range stored.Rules {
		if rule.Match == "" {
			return nil, status.Errorf(codes.FailedPrecondition,
				"service %q has legacy rules with an empty match; re-seed or re-apply the service rules", serviceSlug)
		}
	}

	resp := &rulesv1.GetServiceRulesResponse{
		Version:     "1",
		Service:     stored.Service,
		Revision:    stored.Revision,
		Description: stored.Description,
		Rules:       make([]*rulesv1.RouteRule, 0, len(stored.Rules)),
	}
	for _, r := range stored.Rules {
		tuples := make([]*rulesv1.RuleTuple, 0, len(r.Tuples))
		for _, t := range r.Tuples {
			tuples = append(tuples, &rulesv1.RuleTuple{
				UserResourceType:   t.UserResourceType,
				Permission:         t.Permission,
				ObjectResourceType: t.ObjectResourceType,
				ObjectResourceId:   t.ObjectResourceId,
			})
		}
		resp.Rules = append(resp.Rules, &rulesv1.RouteRule{
			Method:   r.Method,
			Match:    r.Match,
			Priority: int32(r.Priority),
			Tuples:   tuples,
		})
	}

	return resp, nil
}

func (s *RuleIngestionServer) collectOverlapWarnings(ctx context.Context, serviceSlug string, seedRules []rules.SeedRule) []string {
	active, err := s.repo.GetActiveRuleMetadata(ctx, serviceSlug)
	if err != nil {
		s.logger.WarnContext(ctx, "Failed to read active rule metadata for overlap warnings", "service", serviceSlug, "error", err)
		return nil
	}
	return DetectPathOverlaps(seedRules, active)
}

func (s *RuleIngestionServer) loadLiveTypeRelations(ctx context.Context) (map[string]map[string]struct{}, error) {
	fgaCtx, cancel := context.WithTimeout(ctx, defaultExternalTimeout)
	defer cancel()

	var modelResp *client.ClientReadAuthorizationModelResponse
	var err error
	if s.fgaModelID != "" {
		modelResp, err = s.fga.ReadAuthorizationModel(fgaCtx).Execute()
	} else {
		modelResp, err = s.fga.ReadLatestAuthorizationModel(fgaCtx).Execute()
	}
	if err != nil {
		return nil, err
	}

	authModel := modelResp.GetAuthorizationModel()
	typeDefs := authModel.GetTypeDefinitions()
	typeRelations := make(map[string]map[string]struct{}, len(typeDefs))
	for _, td := range typeDefs {
		rels := make(map[string]struct{}, len(td.GetRelations()))
		for relName := range td.GetRelations() {
			rels[relName] = struct{}{}
		}
		typeRelations[td.GetType()] = rels
	}
	return typeRelations, nil
}

func protoToSeedFile(req *rulesv1.IngestServiceRulesRequest, serviceSlug string) rules.SeedFile {
	seedRules := make([]rules.SeedRule, 0, len(req.GetRules()))
	for _, rr := range req.GetRules() {
		tuples := make([]rules.SeedTuple, 0, len(rr.GetTuples()))
		for _, rt := range rr.GetTuples() {
			tuples = append(tuples, rules.SeedTuple{
				UserResourceType:   rt.GetUserResourceType(),
				Permission:         rt.GetPermission(),
				ObjectResourceType: rt.GetObjectResourceType(),
				ObjectResourceId:   rt.GetObjectResourceId(),
			})
		}
		seedRules = append(seedRules, rules.SeedRule{
			Method:   rr.GetMethod(),
			Match:    rr.GetMatch(),
			Priority: int(rr.GetPriority()),
			Tuples:   tuples,
		})
	}
	return rules.SeedFile{
		Version:     req.GetVersion(),
		Service:     serviceSlug,
		Revision:    req.GetRevision(),
		Description: req.GetDescription(),
		Rules:       seedRules,
	}
}

func compileSeedRules(seedRules []rules.SeedRule) ([]rules.CompiledRuleWithTuples, error) {
	compiled := make([]rules.CompiledRuleWithTuples, 0, len(seedRules))
	for _, r := range seedRules {
		cp, err := CompileMatch(r.Match)
		if err != nil {
			return nil, fmt.Errorf("failed to compile match %q: %w", r.Match, err)
		}
		tuples := make([]rules.CompiledRuleTuple, 0, len(r.Tuples))
		for _, t := range r.Tuples {
			paramName, isDynamic := classifyObjectID(t.ObjectResourceId)
			dbObjID := t.ObjectResourceId
			if isDynamic {
				dbObjID = "{" + paramName + "}"
			}
			tuples = append(tuples, rules.CompiledRuleTuple{
				UserResourceType:   t.UserResourceType,
				Permission:         t.Permission,
				ObjectResourceType: t.ObjectResourceType,
				ObjectResourceId:   dbObjID,
			})
		}
		compiled = append(compiled, rules.CompiledRuleWithTuples{
			Method:       r.Method,
			Match:        r.Match,
			SegmentCount: cp.SegmentCount,
			StaticPrefix: cp.StaticPrefix,
			PathRegex:    cp.PathRegex,
			Priority:     r.Priority,
			Tuples:       tuples,
		})
	}
	return compiled, nil
}

func flattenErrors(err error) []error {
	var ve *ValidationErrors
	if errors.As(err, &ve) {
		return ve.Errors
	}
	return []error{err}
}

func invalidArgumentWithViolations(field, desc string) error {
	st := status.New(codes.InvalidArgument, desc)
	br := &errdetails.BadRequest{
		FieldViolations: []*errdetails.BadRequest_FieldViolation{
			{Field: field, Description: desc},
		},
	}
	if detailed, err := st.WithDetails(br); err == nil {
		return detailed.Err()
	}
	return st.Err()
}

func invalidArgumentFromErrors(errs []error) error {
	msgs := make([]string, len(errs))
	violations := make([]*errdetails.BadRequest_FieldViolation, len(errs))
	for i, err := range errs {
		msgs[i] = err.Error()
		violations[i] = &errdetails.BadRequest_FieldViolation{
			Field:       "rules",
			Description: err.Error(),
		}
	}
	st := status.New(codes.InvalidArgument, strings.Join(msgs, "; "))
	br := &errdetails.BadRequest{FieldViolations: violations}
	if detailed, err := st.WithDetails(br); err == nil {
		return detailed.Err()
	}
	return st.Err()
}
