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

	openfgasdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	rulesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/repository"
)

const (
	defaultExternalTimeout = 10 * time.Second
	// MaxRulesPerRequest caps the number of route rules accepted in a single
	// IngestServiceRules call to bound validation and overlap-check work.
	MaxRulesPerRequest = 1000
	errorInfoDomain    = "authorization-service.canonical.com"
)

// Compile-time check.
var _ rulesv1.RuleIngestionServiceServer = (*RuleIngestionServer)(nil)

type noopRuleIngestMetrics struct{}

func (noopRuleIngestMetrics) RecordRuleIngest(string, time.Duration) {}

// RuleIngestionServer implements rulesv1.RuleIngestionServiceServer.
// Phase 1 runs on the shared internal gRPC listener without application
// authentication or authorization; any workload reaching port 9091 can call it.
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

	peerAddr, reqID := requestMetadata(ctx)

	serviceSlug := strings.TrimSpace(req.GetService())
	if err := validateServiceSlug(serviceSlug); err != nil {
		resultLabel = "invalid"
		s.logger.WarnContext(ctx, "Rejected rule ingestion with invalid service slug",
			"request_id", reqID, "service", serviceSlug, "result", resultLabel, "peer", peerAddr, "error", err)
		return nil, invalidArgumentWithViolations("service", fmt.Sprintf("service %s", err.Error()))
	}

	if len(req.GetRules()) > MaxRulesPerRequest {
		resultLabel = "invalid"
		msg := fmt.Sprintf("too many rules: %d exceeds maximum of %d", len(req.GetRules()), MaxRulesPerRequest)
		s.logger.WarnContext(ctx, "Rejected rule ingestion exceeding max rule count",
			"request_id", reqID, "service", serviceSlug, "rule_count", len(req.GetRules()),
			"result", resultLabel, "peer", peerAddr)
		return nil, invalidArgumentWithViolations("rules", msg)
	}

	seedFile := protoToSeedFile(req, serviceSlug)
	var validationErrs []error
	if err := ValidateSeedFile(seedFile); err != nil {
		validationErrs = append(validationErrs, flattenErrors(err)...)
	}

	typeRelations, allowedSubjects, err := s.loadLiveTypeRelations(ctx)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to read live OpenFGA authorization model",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to read active authorization model")
	}

	if err := CrossValidateRulesWithTypeRelations(typeRelations, allowedSubjects, []rules.SeedFile{seedFile}); err != nil {
		validationErrs = append(validationErrs, flattenErrors(err)...)
	}

	if len(validationErrs) > 0 {
		resultLabel = "invalid"
		s.logger.WarnContext(ctx, "Rejected rule ingestion due to validation errors",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "violation_count", len(validationErrs), "peer", peerAddr)
		return nil, invalidArgumentFromErrors(validationErrs)
	}

	warnings := s.collectOverlapWarnings(ctx, serviceSlug, seedFile.Rules)

	if req.GetDryRun() {
		dbCtx, cancel := context.WithTimeout(ctx, defaultExternalTimeout)
		defer cancel()

		activeRev := ""
		stored, err := s.repo.GetServiceRulesBySlug(dbCtx, serviceSlug)
		if err != nil && !errors.Is(err, repository.ErrServiceRulesNotFound) {
			s.logger.ErrorContext(ctx, "Failed to read active revision during dry-run",
				"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
				"result", resultLabel, "peer", peerAddr, "error", err)
			return nil, status.Error(codes.Internal, "failed to read active revision")
		}
		if stored != nil {
			activeRev = stored.Revision
			if !req.GetForce() {
				switch cmp := CompareRevision(seedFile.Revision, activeRev); {
				case cmp < 0:
					resultLabel = "skipped"
					s.logger.InfoContext(ctx, "Dry-run rule validation would skip (rollforward-only)",
						"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
						"active_revision", activeRev, "result", resultLabel,
						"warning_count", len(warnings), "peer", peerAddr)
					return &rulesv1.IngestServiceRulesResponse{
						Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED,
						ActiveRevision: activeRev,
						Warnings:       warnings,
					}, nil
				case cmp == 0:
					if ruleSetsEqual(seedFile.Rules, stored.Rules) {
						resultLabel = "skipped"
						s.logger.InfoContext(ctx, "Dry-run rule validation would skip identical revision",
							"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
							"active_revision", activeRev, "result", resultLabel,
							"warning_count", len(warnings), "peer", peerAddr)
						return &rulesv1.IngestServiceRulesResponse{
							Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED,
							ActiveRevision: activeRev,
							Warnings:       warnings,
						}, nil
					}
					resultLabel = "invalid"
					s.logger.WarnContext(ctx, "Dry-run rejected same-revision rule ingestion with different content",
						"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
						"active_revision", activeRev, "result", resultLabel,
						"warning_count", len(warnings), "peer", peerAddr)
					return nil, sameRevisionConflictError(serviceSlug, activeRev)
				}
			} else if CompareRevision(seedFile.Revision, activeRev) <= 0 {
				warnings = append(warnings, fmt.Sprintf("forced overwrite: replaced active revision %s", activeRev))
			}
		}
		resultLabel = "validated"
		s.logger.InfoContext(ctx, "Dry-run rule validation succeeded",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"active_revision", activeRev, "result", resultLabel,
			"warning_count", len(warnings), "peer", peerAddr)
		return &rulesv1.IngestServiceRulesResponse{
			Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_VALIDATED,
			ActiveRevision: activeRev,
			Warnings:       warnings,
		}, nil
	}

	compiledRules, err := compileSeedRules(seedFile)
	if err != nil {
		resultLabel = "invalid"
		return nil, invalidArgumentWithViolations("rules", err.Error())
	}

	txCtx, txCancel := context.WithTimeout(ctx, defaultExternalTimeout)
	defer txCancel()

	tx, err := s.db.Begin(txCtx)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to begin rule ingestion transaction",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to begin transaction")
	}
	defer func() { _ = tx.Rollback(txCtx) }()

	serviceID, err := s.repo.UpsertFederatedService(txCtx, tx, seedFile.Service, seedFile.Description)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to upsert federated service",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to persist service")
	}

	if err := s.repo.LockFederatedService(txCtx, tx, serviceID); err != nil {
		s.logger.ErrorContext(ctx, "Failed to lock federated service",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to lock service")
	}

	dbRevision, found, err := s.repo.GetCurrentRevision(txCtx, tx, serviceID)
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to read current rule revision",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to read current revision")
	}

	if found && !req.GetForce() {
		switch cmp := CompareRevision(seedFile.Revision, dbRevision); {
		case cmp < 0:
			resultLabel = "skipped"
			s.logger.InfoContext(ctx, "Skipped rule ingestion (rollforward-only)",
				"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
				"active_revision", dbRevision, "result", resultLabel,
				"warning_count", len(warnings), "peer", peerAddr)
			return &rulesv1.IngestServiceRulesResponse{
				Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED,
				ActiveRevision: dbRevision,
				Warnings:       warnings,
			}, nil
		case cmp == 0:
			current, err := s.repo.GetCurrentRules(txCtx, tx, serviceID)
			if err != nil {
				s.logger.ErrorContext(ctx, "Failed to read active rules for revision comparison",
					"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
					"result", resultLabel, "peer", peerAddr, "error", err)
				return nil, status.Error(codes.Internal, "failed to read active rules")
			}
			if ruleSetsEqual(seedFile.Rules, current.Rules) {
				resultLabel = "skipped"
				s.logger.InfoContext(ctx, "Skipped identical rule ingestion",
					"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
					"active_revision", dbRevision, "result", resultLabel,
					"warning_count", len(warnings), "peer", peerAddr)
				return &rulesv1.IngestServiceRulesResponse{
					Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED,
					ActiveRevision: dbRevision,
					Warnings:       warnings,
				}, nil
			}
			resultLabel = "invalid"
			s.logger.WarnContext(ctx, "Rejected same-revision rule ingestion with different content",
				"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
				"active_revision", dbRevision, "result", resultLabel,
				"warning_count", len(warnings), "peer", peerAddr)
			return nil, sameRevisionConflictError(serviceSlug, dbRevision)
		}
	}

	if found && req.GetForce() && CompareRevision(seedFile.Revision, dbRevision) <= 0 {
		warnings = append(warnings, fmt.Sprintf("forced overwrite: replaced active revision %s", dbRevision))
	}

	if err := s.repo.ReplaceServiceRules(txCtx, tx, serviceID, seedFile.Revision, compiledRules); err != nil {
		s.logger.ErrorContext(ctx, "Failed to replace service rules",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to persist rules")
	}

	if err := tx.Commit(txCtx); err != nil {
		s.logger.ErrorContext(ctx, "Failed to commit rule ingestion transaction",
			"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
			"result", resultLabel, "peer", peerAddr, "error", err)
		return nil, status.Error(codes.Internal, "failed to commit rules")
	}

	resultLabel = "applied"
	s.logger.InfoContext(ctx, "Applied service rules",
		"request_id", reqID, "service", serviceSlug, "revision", seedFile.Revision,
		"active_revision", seedFile.Revision, "result", resultLabel,
		"warning_count", len(warnings), "peer", peerAddr)

	return &rulesv1.IngestServiceRulesResponse{
		Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED,
		ActiveRevision: seedFile.Revision,
		Warnings:       warnings,
	}, nil
}

// GetServiceRules returns the active revision, description, and route rules for a service.
func (s *RuleIngestionServer) GetServiceRules(
	ctx context.Context,
	req *rulesv1.GetServiceRulesRequest,
) (*rulesv1.GetServiceRulesResponse, error) {
	peerAddr, reqID := requestMetadata(ctx)

	serviceSlug := strings.TrimSpace(req.GetService())
	if err := validateServiceSlug(serviceSlug); err != nil {
		return nil, invalidArgumentWithViolations("service", fmt.Sprintf("service %s", err.Error()))
	}

	dbCtx, cancel := context.WithTimeout(ctx, defaultExternalTimeout)
	defer cancel()

	stored, err := s.repo.GetServiceRulesBySlug(dbCtx, serviceSlug)
	if err != nil {
		if errors.Is(err, repository.ErrServiceRulesNotFound) {
			return nil, status.Errorf(codes.NotFound, "no rules found for service %q", serviceSlug)
		}
		s.logger.ErrorContext(ctx, "Failed to query service rules",
			"request_id", reqID, "service", serviceSlug, "peer", peerAddr, "error", err)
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
	dbCtx, cancel := context.WithTimeout(ctx, defaultExternalTimeout)
	defer cancel()

	active, err := s.repo.GetActiveRuleMetadata(dbCtx, serviceSlug)
	if err != nil {
		peerAddr, reqID := requestMetadata(ctx)
		s.logger.WarnContext(ctx, "Failed to read active rule metadata for overlap warnings",
			"request_id", reqID, "service", serviceSlug, "peer", peerAddr, "error", err)
		return []string{"overlap check did not run: failed to query active rules"}
	}
	return DetectPathOverlaps(seedRules, active)
}

func requestMetadata(ctx context.Context) (peerAddr, reqID string) {
	peerAddr = "unknown"
	if p, ok := peer.FromContext(ctx); ok && p != nil && p.Addr != nil {
		peerAddr = p.Addr.String()
	}
	if reqID = logging.RequestIDFromContext(ctx); reqID != "" {
		return peerAddr, reqID
	}
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		for _, key := range []string{"x-request-id", "request-id"} {
			if vals := md.Get(key); len(vals) > 0 && vals[0] != "" {
				reqID = vals[0]
				break
			}
		}
	}
	return peerAddr, reqID
}

func sameRevisionConflictError(serviceSlug, activeRev string) error {
	st := status.Newf(codes.FailedPrecondition,
		"revision %q is already active for service %q with different content", activeRev, serviceSlug)
	info := &errdetails.ErrorInfo{
		Reason: "REJECTED_SAME_REVISION",
		Domain: errorInfoDomain,
		Metadata: map[string]string{
			"active_revision": activeRev,
			"service":         serviceSlug,
		},
	}
	if detailed, err := st.WithDetails(info); err == nil {
		return detailed.Err()
	}
	return st.Err()
}

func (s *RuleIngestionServer) loadLiveTypeRelations(ctx context.Context) (map[string]map[string]struct{}, map[string]map[string]map[string]struct{}, error) {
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
		return nil, nil, err
	}

	authModel := modelResp.GetAuthorizationModel()
	typeDefs := authModel.GetTypeDefinitions()
	modelDefs := make([]ModelTypeDef, 0, len(typeDefs))
	for _, td := range typeDefs {
		relDefs := make(map[string]ModelRelationDef, len(td.GetRelations()))
		meta := td.GetMetadata()
		relMeta := map[string]openfgasdk.RelationMetadata{}
		if meta.Relations != nil {
			relMeta = meta.GetRelations()
		}
		for relName, us := range td.GetRelations() {
			var directTypes []ModelRelationRef
			if rm, ok := relMeta[relName]; ok && len(rm.GetDirectlyRelatedUserTypes()) > 0 {
				directTypes = make([]ModelRelationRef, 0, len(rm.GetDirectlyRelatedUserTypes()))
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
					directTypes = append(directTypes, ModelRelationRef{
						Type:     drut.GetType(),
						Relation: drut.GetRelation(),
					})
				}
			}
			relDefs[relName] = ModelRelationDef{
				Userset:     sdkUsersetToModelUserset(us),
				DirectTypes: directTypes,
			}
		}
		modelDefs = append(modelDefs, ModelTypeDef{
			Type:      td.GetType(),
			Relations: relDefs,
		})
	}
	typeRelations, allowedSubjects := BuildModelValidationMaps(modelDefs)
	return typeRelations, allowedSubjects, nil
}

func sdkUsersetToModelUserset(us openfgasdk.Userset) *ModelUserset {
	switch {
	case us.This != nil:
		return &ModelUserset{Direct: true}
	case us.ComputedUserset != nil:
		return &ModelUserset{ComputedRelation: us.ComputedUserset.GetRelation()}
	case us.TupleToUserset != nil:
		return &ModelUserset{
			TupleToUserset: &ModelTupleToUserset{
				TuplesetRelation: us.TupleToUserset.Tupleset.GetRelation(),
				ComputedRelation: us.TupleToUserset.ComputedUserset.GetRelation(),
			},
		}
	case us.Union != nil:
		children := make([]*ModelUserset, 0, len(us.Union.GetChild()))
		for _, c := range us.Union.GetChild() {
			children = append(children, sdkUsersetToModelUserset(c))
		}
		return &ModelUserset{Union: children}
	case us.Intersection != nil:
		children := make([]*ModelUserset, 0, len(us.Intersection.GetChild()))
		for _, c := range us.Intersection.GetChild() {
			children = append(children, sdkUsersetToModelUserset(c))
		}
		return &ModelUserset{Intersection: children}
	case us.Difference != nil:
		return &ModelUserset{
			Difference: &ModelDifference{
				Base:     sdkUsersetToModelUserset(us.Difference.Base),
				Subtract: sdkUsersetToModelUserset(us.Difference.Subtract),
			},
		}
	default:
		return nil
	}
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

func violationField(msg string) string {
	switch {
	case strings.HasPrefix(msg, "invalid version "):
		return "version"
	case strings.HasPrefix(msg, "service slug "), strings.HasPrefix(msg, "invalid service slug "):
		return "service"
	case strings.HasPrefix(msg, "revision "):
		return "revision"
	default:
		return "rules"
	}
}

func invalidArgumentFromErrors(errs []error) error {
	msgs := make([]string, len(errs))
	violations := make([]*errdetails.BadRequest_FieldViolation, len(errs))
	for i, err := range errs {
		msg := err.Error()
		msgs[i] = msg
		violations[i] = &errdetails.BadRequest_FieldViolation{
			Field:       violationField(msg),
			Description: msg,
		}
	}
	st := status.New(codes.InvalidArgument, strings.Join(msgs, "; "))
	br := &errdetails.BadRequest{FieldViolations: violations}
	if detailed, err := st.WithDetails(br); err == nil {
		return detailed.Err()
	}
	return st.Err()
}
