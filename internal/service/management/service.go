// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/google/uuid"
	"github.com/openfga/go-sdk/client"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	"log/slog"
	"slices"
	"time"
	"unicode"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

const (
	// managementServiceSlug is the reserved service slug for management work rows.
	managementServiceSlug = permissions.ReservedManagementSlug
	// maxBatchItems caps the number of permission items inspected in one request.
	maxBatchItems = 50
	// maxContextualGroups caps unique contextual group tuples per request.
	maxContextualGroups = 100
)

// TokenClaimsCarrier is the minimal verified-token surface the management
// service needs to read raw claims JSON (satisfied by *oidc.IDToken).
type TokenClaimsCarrier interface {
	Claims(v interface{}) error
}

// tokenVerifier verifies an STS JWT and returns a claims carrier.
type tokenVerifier interface {
	Verify(ctx context.Context, token string) (TokenClaimsCarrier, error)
}

// oidcVerifierAdapter adapts a go-oidc verifier (whose Verify returns
// *oidc.IDToken) to the tokenVerifier contract.
type oidcVerifierAdapter struct {
	verify func(ctx context.Context, token string) (TokenClaimsCarrier, error)
}

// NewOIDCVerifierAdapter wraps a function that verifies a token and returns a
// claims carrier (for example config's OIDC verifier) for the management service.
func NewOIDCVerifierAdapter(verify func(ctx context.Context, token string) (TokenClaimsCarrier, error)) tokenVerifier {
	return &oidcVerifierAdapter{verify: verify}
}

func (a *oidcVerifierAdapter) Verify(ctx context.Context, token string) (TokenClaimsCarrier, error) {
	return a.verify(ctx, token)
}

// Service implements the ReBAC management domain logic shared by the gRPC and
// REST transports. It verifies STS Bearer tokens, resolves the target tenant,
// injects contextual group tuples, inspects write payloads against OpenFGA, and
// persists mutations through the durable work queue.
type Service struct {
	verifier tokenVerifier
	fga      openfgaChecker
	mgmt     repository.ManagementRepository
	work     repository.PermissionWorkRepository
	insp     *permissions.ModelInspector
	metrics  Recorder
	logger   *slog.Logger
}

// Recorder is the management metrics surface (satisfied by metrics.ManagementRecorder).
type Recorder interface {
	IncOperation(operation string, err error)
	ObserveOperation(operation string, duration time.Duration)
	ObservePayloadInspection(operation string, duration time.Duration)
}

// openfgaChecker is the subset of the OpenFGA client used for payload inspection.
type openfgaChecker interface {
	BatchCheck(ctx context.Context) client.SdkClientBatchCheckRequestInterface
}

// NewService constructs a management Service.
func NewService(
	verifier tokenVerifier,
	fga openfgaChecker,
	mgmt repository.ManagementRepository,
	work repository.PermissionWorkRepository,
	insp *permissions.ModelInspector,
	metrics Recorder,
	logger *slog.Logger,
) *Service {
	if metrics == nil {
		metrics = discardRecorder{}
	}
	return &Service{
		verifier: verifier,
		fga:      fga,
		mgmt:     mgmt,
		work:     work,
		insp:     insp,
		metrics:  metrics,
		logger:   logger,
	}
}

type discardRecorder struct{}

func (discardRecorder) IncOperation(string, error)                     {}
func (discardRecorder) ObserveOperation(string, time.Duration)         {}
func (discardRecorder) ObservePayloadInspection(string, time.Duration) {}

// caller holds the authenticated principal and its resolved tenant scope.
type caller struct {
	sub           string
	tokenTenantID string
	tenantID      string
	groups        []string
	contextual    []client.ClientContextualTupleKey
}

// authenticate verifies the Bearer token and resolves the target tenant. A nil
// tenantParam means the caller did not supply the optional field and the token
// tenant applies. A non-nil pointer, including an empty string, selects that
// scope explicitly.
func (s *Service) authenticate(ctx context.Context, bearerToken string, tenantParam *string) (*caller, error) {
	tok, err := s.verifier.Verify(ctx, bearerToken)
	if err != nil {
		return nil, errUnauthenticated
	}

	var raw json.RawMessage
	if err := tok.Claims(&raw); err != nil {
		return nil, errUnauthenticated
	}

	var claims stsv1.TokenClaims
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(raw, &claims); err != nil {
		cleaned, shouldRetry, normErr := stsv1.NormalizeRFC7519Claims(raw)
		if normErr != nil || !shouldRetry {
			return nil, errUnauthenticated
		}
		if err2 := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(cleaned, &claims); err2 != nil {
			return nil, errUnauthenticated
		}
	}
	if !permissions.ValidateSubjectID(claims.GetSub()) {
		return nil, errUnauthenticated
	}

	tokenTenant := claims.GetTenantId()
	if tokenTenant != "" && !permissions.ValidateObject("tenant", tokenTenant) {
		return nil, errUnauthenticated
	}
	tenant := tokenTenant
	if tenantParam != nil {
		tenant = *tenantParam
		if tenant != "" && !permissions.ValidateObject("tenant", tenant) {
			return nil, errInvalidArgument
		}
	}

	ctxTuples, normalizedGroups, err := buildContextualTuples(claims.GetSub(), claims.GetGroups())
	if err != nil {
		s.logger.WarnContext(ctx, "Invalid groups claim in management token", "subject", claims.GetSub(), "tenant", tenant)
		return nil, errUnauthenticated
	}

	return &caller{
		sub:           claims.GetSub(),
		tokenTenantID: tokenTenant,
		tenantID:      tenant,
		groups:        normalizedGroups,
		contextual:    ctxTuples,
	}, nil
}

// Sentinel errors mapped to gRPC status codes by the transport layer.
var (
	errUnauthenticated    = errors.New("unauthenticated")
	errPermissionDenied   = errors.New("permission denied")
	errInvalidArgument    = errors.New("invalid argument")
	errNotFound           = errors.New("not found")
	errAlreadyExists      = errors.New("already exists")
	errFailedPrecondition = errors.New("failed precondition")
)

// buildContextualTuples builds deduplicated contextual group membership tuples
// and returns the deduplicated canonical group identifiers.
func buildContextualTuples(userSub string, groups []string) ([]client.ClientContextualTupleKey, []string, error) {
	if len(groups) == 0 {
		return nil, nil, nil
	}
	seen := make(map[string]struct{}, min(len(groups), maxContextualGroups))
	out := make([]client.ClientContextualTupleKey, 0, min(len(groups), maxContextualGroups))
	normalized := make([]string, 0, min(len(groups), maxContextualGroups))
	user := "user:" + userSub
	for _, g := range groups {
		if g == "" {
			continue
		}
		canonical, ok := permissions.CanonicalGroupUUID(g)
		if !ok {
			return nil, nil, fmt.Errorf("invalid group identifier")
		}
		if _, ok := seen[canonical]; ok {
			continue
		}
		if len(out) >= maxContextualGroups {
			return nil, nil, fmt.Errorf("group count exceeds maximum")
		}
		seen[canonical] = struct{}{}
		out = append(out, client.ClientContextualTupleKey{User: user, Relation: "member", Object: "group:" + canonical})
		normalized = append(normalized, canonical)
	}
	return out, normalized, nil
}

// requireAdmin enforces the tenant/global admin gate for role and assignment
// mutations and cross-user reads. When tenant != "" the caller must hold
// can_edit on tenant:{tenant}; when tenant == "" it must hold assignee on
// role:admin.
func (s *Service) requireAdmin(ctx context.Context, c *caller, tenant string) error {
	var relation, object string
	if tenant != "" {
		relation = "can_edit"
		object = "tenant:" + tenant
	} else {
		relation = "assignee"
		object = "role:admin"
	}
	allowed, err := s.check(ctx, c, "user:"+c.sub, relation, object)
	if err != nil {
		return err
	}
	if !allowed {
		return errPermissionDenied
	}
	return nil
}

// requireTenantRead authorizes read access to a resolved tenant. Non-empty
// tenants require can_view on tenant:{tenant}; global scope requires the
// platform role:admin assignee gate.
func (s *Service) requireTenantRead(ctx context.Context, c *caller, tenant string) error {
	if tenant == "" {
		return s.requireAdmin(ctx, c, "")
	}
	allowed, err := s.check(ctx, c, "user:"+c.sub, "can_view", "tenant:"+tenant)
	if err != nil {
		return err
	}
	if !allowed {
		return errPermissionDenied
	}
	return nil
}

// requireGroupRead enforces the Phase 1 interim group read gate: the caller must
// be a contextual member of group:{groupID} (with tenant read access) or a
// tenant/global admin.
func (s *Service) requireGroupRead(ctx context.Context, c *caller, tenant, groupID string) error {
	// Fast path: caller's token lists the group, but still enforce tenant read
	// so a group member cannot probe cross-tenant or global role metadata.
	if slices.Contains(c.groups, groupID) {
		return s.requireTenantRead(ctx, c, tenant)
	}
	return s.requireAdmin(ctx, c, tenant)
}

// requireActiveRole verifies roleID references an active role in the tenant.
func (s *Service) requireActiveRole(ctx context.Context, tenant, roleID string) error {
	role, err := s.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return err
	}
	if role == nil {
		return errPermissionDenied
	}
	return nil
}

// requireTenantUserMembership enforces that, for tenant != "", the target user
// holds can_view on tenant:{tenant}. For tenant == "" there is no membership gate.
func (s *Service) requireTenantUserMembership(ctx context.Context, c *caller, tenant, userID string) error {
	if tenant == "" {
		return nil
	}
	allowed, err := s.check(ctx, c, "user:"+userID, "can_view", "tenant:"+tenant)
	if err != nil {
		return err
	}
	if !allowed {
		return errPermissionDenied
	}
	return nil
}

// mutationIdentity binds an idempotency key to the caller, RPC, tenant, and
// canonical request body.
type mutationIdentity struct {
	key         string
	requestHash string
}

// identifyMutation builds the namespaced idempotency key and request hash.
func (s *Service) identifyMutation(c *caller, tenant, rpc, idem string, request proto.Message) (mutationIdentity, error) {
	if idem == "" {
		id, err := uuid.NewV7()
		if err != nil {
			return mutationIdentity{}, err
		}
		idem = id.String()
	} else if !isValidIdempotencyKey(idem) {
		return mutationIdentity{}, errInvalidArgument
	}

	identity := mutationIdentity{key: tenant + ":" + c.sub + ":" + rpc + ":" + idem}
	if request != nil {
		payload, err := (proto.MarshalOptions{Deterministic: true}).Marshal(request)
		if err != nil {
			return mutationIdentity{}, fmt.Errorf("failed to hash request: %w", err)
		}
		identity.requestHash = fmt.Sprintf("%x", sha256.Sum256(payload))
	}
	return identity, nil
}

func isValidIdempotencyKey(key string) bool {
	if len(key) > 255 {
		return false
	}
	for _, r := range key {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// softDeleteRole soft-deletes a role and inserts a resumable cleanup work row in
// the same transaction. Returns "" when the role does not exist in the tenant.
func (s *Service) softDeleteRole(ctx context.Context, c *caller, tenant, roleID, idem string, request proto.Message) (string, error) {
	existing, err := s.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return "", err
	}
	if existing != nil && existing.IsSystem {
		return "", errFailedPrecondition
	}

	identity, err := s.identifyMutation(c, tenant, "delete_role", idem, request)
	if err != nil {
		return "", err
	}

	opID, found, err := s.mgmt.SoftDeleteRole(ctx, tenant, roleID, func() (permissions.WorkRow, error) {
		return s.newWorkRow(identity, tenant, nil, &roleID)
	})
	if errors.Is(err, repository.ErrDuplicate) {
		return s.replayOrConflict(ctx, identity)
	}
	if err != nil {
		return "", err
	}
	if !found {
		// A retry after a successful delete finds no active role. Return the
		// original operation when the caller supplied the same idempotency key.
		if idem != "" {
			existing, lookupErr := s.replayOrConflict(ctx, identity)
			if lookupErr == nil {
				return existing, nil
			}
			if !errors.Is(lookupErr, errNotFound) {
				return "", lookupErr
			}
		}
		return "", nil
	}
	return opID, nil
}

// check runs a single OpenFGA check with the caller's contextual group tuples.
func (s *Service) check(ctx context.Context, c *caller, user, relation, object string) (bool, error) {
	item := client.ClientBatchCheckItem{
		User:          user,
		Relation:      relation,
		Object:        object,
		CorrelationId: uuid.NewString(),
	}
	if len(c.contextual) > 0 {
		item.ContextualTuples = c.contextual
	}
	resp, err := s.fga.BatchCheck(ctx).Body(client.ClientBatchCheckRequest{
		Checks: []client.ClientBatchCheckItem{item},
	}).Execute()
	if err != nil {
		return false, fmt.Errorf("openfga batch check: %w", err)
	}
	results, ok := resp.GetResultOk()
	if !ok {
		return false, errors.New("openfga batch check returned no result")
	}
	for _, result := range *results {
		if result.HasError() {
			return false, fmt.Errorf("openfga check error: %v", result.GetError())
		}
		if allowed, ok := result.GetAllowedOk(); ok {
			return *allowed, nil
		}
	}
	return false, nil
}

// inspectGrantPayload validates and authorizes a permission grant/revoke payload:
// 1-50 assignable items for the subject kind. For resource types defining
// can_edit, the caller must hold both can_edit (baseline floor) and the
// requested permission_type (attenuation ceiling); for temporary */group types
// lacking can_edit, only permission_type is checked.
func (s *Service) inspectGrantPayload(ctx context.Context, c *caller, items []permissions.PermissionItem, subjectKind, operation string) error {
	start := time.Now()
	defer func() { s.metrics.ObservePayloadInspection(operation, time.Since(start)) }()

	if len(items) == 0 || len(items) > maxBatchItems {
		return errInvalidArgument
	}

	user := "user:" + c.sub
	checks := make([]client.ClientBatchCheckItem, 0, len(items))
	seenChecks := make(map[string]struct{}, len(items))

	for _, it := range items {
		if it.ResourceType == "" || it.ResourceID == "" || it.PermissionType == "" {
			return errInvalidArgument
		}
		if !permissions.ValidateObject(it.ResourceType, it.ResourceID) {
			return errInvalidArgument
		}
		if !s.insp.IsAssignable(it.ResourceType, it.PermissionType, subjectKind) {
			return errInvalidArgument
		}
		rels, err := s.insp.RequiredGrantChecks(it.ResourceType, it.PermissionType)
		if err != nil {
			return errInvalidArgument
		}
		object := it.ResourceType + ":" + it.ResourceID
		for _, rel := range rels {
			key := rel + "\x00" + object
			if _, ok := seenChecks[key]; ok {
				continue
			}
			seenChecks[key] = struct{}{}
			chk := client.ClientBatchCheckItem{
				User:          user,
				Relation:      rel,
				Object:        object,
				CorrelationId: uuid.NewString(),
			}
			if len(c.contextual) > 0 {
				chk.ContextualTuples = c.contextual
			}
			checks = append(checks, chk)
		}
	}

	for startIdx := 0; startIdx < len(checks); startIdx += maxBatchItems {
		endIdx := min(startIdx+maxBatchItems, len(checks))
		batch := checks[startIdx:endIdx]
		resp, err := s.fga.BatchCheck(ctx).Body(client.ClientBatchCheckRequest{
			Checks: batch,
		}).Execute()
		if err != nil {
			return fmt.Errorf("openfga payload inspection: %w", err)
		}
		results, ok := resp.GetResultOk()
		if !ok || results == nil || len(*results) != len(batch) {
			return errors.New("openfga payload inspection returned incomplete result")
		}
		for _, chk := range batch {
			result, found := (*results)[chk.CorrelationId]
			if !found {
				return errors.New("openfga payload inspection missing correlation result")
			}
			if result.HasError() {
				return fmt.Errorf("openfga check error: %v", result.GetError())
			}
			allowed, ok := result.GetAllowedOk()
			if !ok || !*allowed {
				return errPermissionDenied
			}
		}
	}
	return nil
}

// newWorkRow builds a durable work row for a management mutation.
func (s *Service) newWorkRow(identity mutationIdentity, tenant string, ops []*messagesv1.PermissionOperation, cleanupRoleID *string) (permissions.WorkRow, error) {
	msgID, err := uuid.NewV7()
	if err != nil {
		return permissions.WorkRow{}, err
	}

	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        managementServiceSlug,
		MessageId:      msgID.String(),
		IdempotencyKey: identity.key,
		EventTime:      timestamppb.Now(),
		IngestionTime:  timestamppb.Now(),
		Operations:     ops,
		Tenant:         &tenant,
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		return permissions.WorkRow{}, fmt.Errorf("failed to marshal envelope: %w", err)
	}

	return permissions.WorkRow{
		Service:        managementServiceSlug,
		MessageID:      env.GetMessageId(),
		IdempotencyKey: identity.key,
		Version:        env.GetVersion(),
		EventTime:      new(env.EventTime.AsTime()),
		IngestionTime:  env.IngestionTime.AsTime(),
		Payload:        payload,
		Partition:      -1,
		Offset:         -1,
		RequestHash:    &identity.requestHash,
		CleanupRoleID:  cleanupRoleID,
	}, nil
}

// replayOrConflict resolves an idempotent replay to the original operation ID.
// Reusing the key for a different request returns errAlreadyExists.
func (s *Service) replayOrConflict(ctx context.Context, identity mutationIdentity) (string, error) {
	if identity.key == "" {
		return "", errNotFound
	}
	id, hash, err := s.work.GetIDByIdempotencyKey(ctx, managementServiceSlug, identity.key)
	if err != nil {
		return "", err
	}
	if id == "" {
		return "", errNotFound
	}
	if hash == nil || *hash != identity.requestHash {
		return "", errAlreadyExists
	}
	return id, nil
}

// enqueue builds a PermissionUpdateEnvelope and persists it via the work queue,
// returning the operation_id. Replays of the same idempotency key and request
// return the original operation ID.
func (s *Service) enqueue(ctx context.Context, c *caller, tenant, rpc string, ops []*messagesv1.PermissionOperation, idem string, request proto.Message) (string, error) {
	if len(ops) > 100 {
		return "", errInvalidArgument
	}
	identity, err := s.identifyMutation(c, tenant, rpc, idem, request)
	if err != nil {
		return "", err
	}
	row, err := s.newWorkRow(identity, tenant, ops, nil)
	if err != nil {
		return "", err
	}
	opID, err := s.work.InsertReturningID(ctx, row)
	if errors.Is(err, repository.ErrDuplicate) {
		return s.replayOrConflict(ctx, identity)
	}
	if err != nil {
		return "", err
	}
	return opID, nil
}
