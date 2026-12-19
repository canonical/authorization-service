// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

// GRPCServer implements messagesv1.RebacManagementServiceServer, translating
// between the protobuf contract and the domain Service.
type GRPCServer struct {
	messagesv1.UnimplementedRebacManagementServiceServer
	svc *Service
}

// NewGRPCServer constructs the gRPC server for the ReBAC management service.
func NewGRPCServer(svc *Service) *GRPCServer {
	return &GRPCServer{svc: svc}
}

// Register registers the service with the gRPC server.
func (s *GRPCServer) Register(grpcServer *grpc.Server) {
	messagesv1.RegisterRebacManagementServiceServer(grpcServer, s)
}

// UnaryInterceptor records operation count and latency for every management RPC.
func (s *GRPCServer) UnaryInterceptor() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		start := time.Now()
		resp, err := handler(ctx, req)
		op := info.FullMethod
		if idx := strings.LastIndex(op, "/"); idx >= 0 {
			op = op[idx+1:]
		}
		op = toSnakeCase(op)
		s.svc.metrics.IncOperation(op, err)
		s.svc.metrics.ObserveOperation(op, time.Since(start))
		return resp, err
	}
}

// toSnakeCase normalizes gRPC method names (e.g. GrantRolePermissions) to
// snake_case metric labels matching ObservePayloadInspection.
func toSnakeCase(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s) + 4)
	runes := []rune(s)
	for i, r := range runes {
		if unicode.IsUpper(r) {
			if i > 0 && (unicode.IsLower(runes[i-1]) || (i+1 < len(runes) && unicode.IsLower(runes[i+1]))) {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// bearerToken extracts the Bearer token from the gRPC metadata authorization header.
func bearerToken(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", errUnauthenticated
	}
	const prefix = "bearer "
	for _, v := range md.Get("authorization") {
		if len(v) >= len(prefix) && strings.EqualFold(v[:len(prefix)], prefix) {
			if tok := strings.TrimSpace(v[len(prefix):]); tok != "" {
				return tok, nil
			}
		}
	}
	return "", errUnauthenticated
}

// idempotencyKey reads the Idempotency-Key header from gRPC metadata.
func idempotencyKey(ctx context.Context) string {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get("idempotency-key")
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// auth authenticates the request and resolves the target tenant.
func (s *GRPCServer) auth(ctx context.Context, tenantParam *string) (*caller, error) {
	token, err := bearerToken(ctx)
	if err != nil {
		return nil, status.Error(codes.Unauthenticated, "missing or invalid bearer token")
	}
	c, err := s.svc.authenticate(ctx, token, tenantParam)
	if err != nil {
		if errors.Is(err, errInvalidArgument) {
			return nil, mapErr(err)
		}
		return nil, status.Error(codes.Unauthenticated, "missing or invalid bearer token")
	}
	return c, nil
}

// authStrictTenant authenticates the request and enforces strict jwt.tenant_id
// scoping, rejecting an empty token tenant claim or a mismatched ?tenant=
// parameter with PermissionDenied.
func (s *GRPCServer) authStrictTenant(ctx context.Context, tenantParam *string) (*caller, error) {
	c, err := s.auth(ctx, tenantParam)
	if err != nil {
		return nil, err
	}
	if c.tokenTenantID == "" || (tenantParam != nil && *tenantParam != c.tokenTenantID) {
		return nil, mapErr(errPermissionDenied)
	}
	return c, nil
}

// setAccepted sets the 202 Accepted status and Location header for async mutations.
// When the resolved tenant differs from the token tenant, ?tenant= is preserved
// so following Location inspects the same tenant scope.
func setAccepted(ctx context.Context, operationID, tenant, tokenTenant string) {
	loc := "/api/v1/operations/" + operationID
	if tenant != tokenTenant {
		loc += "?tenant=" + url.QueryEscape(tenant)
	}
	_ = grpc.SetHeader(ctx, metadata.Pairs(
		"location", loc,
		"x-http-status", "202",
	))
}

// mapErr converts domain sentinel errors to gRPC status errors.
func mapErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errUnauthenticated):
		return status.Error(codes.Unauthenticated, "unauthenticated")
	case errors.Is(err, errPermissionDenied):
		return status.Error(codes.PermissionDenied, "permission denied")
	case errors.Is(err, errInvalidArgument):
		return status.Error(codes.InvalidArgument, "invalid argument")
	case errors.Is(err, errNotFound):
		return status.Error(codes.NotFound, "not found")
	case errors.Is(err, errAlreadyExists):
		return status.Error(codes.AlreadyExists, "already exists")
	case errors.Is(err, errFailedPrecondition):
		return status.Error(codes.FailedPrecondition, "failed precondition")
	default:
		return status.Error(codes.Internal, "internal error")
	}
}

// parseRoleID validates the canonical lowercase UUID form used by OpenFGA role
// objects. Non-canonical aliases are rejected rather than canonicalized.
func parseRoleID(id string) (string, error) {
	parsed, err := uuid.Parse(id)
	if err != nil || parsed.String() != id {
		return "", errInvalidArgument
	}
	return id, nil
}

// normalizePageSize applies the default and maximum page sizes.
func normalizePageSize(pageSize int32) (int, error) {
	if pageSize < 0 || pageSize > 100 {
		return 0, errInvalidArgument
	}
	if pageSize == 0 {
		return 50, nil
	}
	return int(pageSize), nil
}

func isReservedSystemRoleName(name string) bool {
	return permissions.IsBuiltinRoleType(strings.ToLower(strings.TrimSpace(name)))
}

// validateUserID checks the STS subject identifier used in user:<id> tuples.
func validateUserID(id string) (string, error) {
	if !permissions.ValidateUserID(id) {
		return "", errInvalidArgument
	}
	return id, nil
}

// operationStatus maps the worker's internal terminal status to the public
// contract documented in management.proto.
func operationStatus(status permissions.WorkStatus) string {
	if status == permissions.StatusProcessed {
		return "completed"
	}
	return string(status)
}

func toProtoRole(r *permissions.Role) *messagesv1.Role {
	return &messagesv1.Role{
		RoleId:      r.ID,
		Tenant:      r.Tenant,
		Name:        r.Name,
		Description: r.Description,
		IsSystem:    r.IsSystem,
		RoleTypes:   r.RoleTypes,
		CreatedAt:   timestamppb.New(r.CreatedAt),
		UpdatedAt:   timestamppb.New(r.UpdatedAt),
	}
}

func toProtoGrant(g *permissions.DirectGrant) *messagesv1.PermissionGrant {
	return &messagesv1.PermissionGrant{
		ResourceType:   g.ObjectType,
		ResourceId:     g.ObjectID,
		PermissionType: g.Relation,
		SubjectType:    g.SubjectType,
		SubjectId:      g.SubjectID,
	}
}

// ── Roles ─────────────────────────────────────────────────────────────────

func (s *GRPCServer) ListRoles(ctx context.Context, req *messagesv1.ListRolesRequest) (*messagesv1.ListRolesResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	after, err := decodeCursor(cursorScopeRoles, req.GetAfter())
	if err != nil {
		return nil, mapErr(err)
	}
	pageSize, err := normalizePageSize(req.GetPageSize())
	if err != nil {
		return nil, mapErr(err)
	}
	roles, next, err := s.svc.mgmt.ListRoles(ctx, tenant, after, pageSize)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRolesResponse{}
	for i := range roles {
		out.Roles = append(out.Roles, toProtoRole(&roles[i]))
	}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScopeRoles, next)
	}
	return out, nil
}

func (s *GRPCServer) GetRole(ctx context.Context, req *messagesv1.GetRoleRequest) (*messagesv1.GetRoleResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	role, err := s.svc.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return nil, mapErr(err)
	}
	if role == nil {
		return nil, mapErr(errNotFound)
	}
	return &messagesv1.GetRoleResponse{Role: toProtoRole(role)}, nil
}

func (s *GRPCServer) UpsertRole(ctx context.Context, req *messagesv1.UpsertRoleRequest) (*messagesv1.UpsertRoleResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	if strings.TrimSpace(req.GetName()) == "" {
		return nil, mapErr(errInvalidArgument)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	existing, err := s.svc.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return nil, mapErr(err)
	}
	if existing != nil && existing.IsSystem && existing.Name != req.GetName() {
		return nil, mapErr(errFailedPrecondition)
	}
	if (existing == nil || !existing.IsSystem) && isReservedSystemRoleName(req.GetName()) {
		return nil, mapErr(errFailedPrecondition)
	}
	role := &permissions.Role{
		ID:          roleID,
		Tenant:      tenant,
		Name:        req.GetName(),
		Description: req.GetDescription(),
	}
	written, err := s.svc.mgmt.UpsertRole(ctx, role)
	if errors.Is(err, repository.ErrAlreadyExists) {
		return nil, mapErr(errAlreadyExists)
	}
	if err != nil {
		return nil, mapErr(err)
	}
	if !written {
		return nil, mapErr(errPermissionDenied)
	}
	stored, err := s.svc.mgmt.GetRole(ctx, tenant, role.ID)
	if err != nil {
		return nil, mapErr(err)
	}
	if stored == nil {
		return nil, mapErr(errNotFound)
	}
	return &messagesv1.UpsertRoleResponse{Role: toProtoRole(stored)}, nil
}

func (s *GRPCServer) DeleteRole(ctx context.Context, req *messagesv1.DeleteRoleRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	opID, err := s.svc.softDeleteRole(ctx, c, tenant, roleID, idempotencyKey(ctx), req)
	if err != nil {
		return nil, mapErr(err)
	}
	if opID == "" {
		return nil, mapErr(errNotFound)
	}
	setAccepted(ctx, opID, tenant, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

// ── Permission catalog ────────────────────────────────────────────────────

func (s *GRPCServer) ListAvailablePermissions(ctx context.Context, req *messagesv1.ListAvailablePermissionsRequest) (*messagesv1.ListAvailablePermissionsResponse, error) {
	if _, err := s.auth(ctx, nil); err != nil {
		return nil, err
	}
	catalog := s.svc.insp.AssignableCatalog(req.GetResourceType())
	out := &messagesv1.ListAvailablePermissionsResponse{}
	types := make([]string, 0, len(catalog))
	for t := range catalog {
		types = append(types, t)
	}
	slices.Sort(types)
	for _, t := range types {
		out.ResourceTypes = append(out.ResourceTypes, &messagesv1.AssignablePermissions{
			ResourceType:    t,
			PermissionTypes: catalog[t],
		})
	}
	return out, nil
}

// ── Role-types catalog ────────────────────────────────────────────────────

func toProtoRoleType(rt *permissions.RoleType) *messagesv1.RoleType {
	rules := make([]*messagesv1.RoleTypeRule, 0, len(rt.Rules))
	for _, r := range rt.Rules {
		rules = append(rules, &messagesv1.RoleTypeRule{
			ObjectResourceType: r.ObjectResourceType,
			Relations:          r.Relations,
		})
	}
	return &messagesv1.RoleType{
		Id:          rt.ID,
		Slug:        rt.Slug,
		Service:     rt.Service,
		Description: rt.Description,
		IsBuiltin:   rt.IsBuiltin,
		Rules:       rules,
	}
}

func (s *GRPCServer) ListRoleTypes(ctx context.Context, req *messagesv1.ListRoleTypesRequest) (*messagesv1.ListRoleTypesResponse, error) {
	if _, err := s.auth(ctx, nil); err != nil {
		return nil, err
	}
	roleTypes, err := s.svc.mgmt.ListRoleTypes(ctx, req.GetService(), req.GetResourceType())
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRoleTypesResponse{
		RoleTypes: make([]*messagesv1.RoleType, 0, len(roleTypes)),
	}
	for i := range roleTypes {
		out.RoleTypes = append(out.RoleTypes, toProtoRoleType(&roleTypes[i]))
	}
	return out, nil
}

// GetRoleType returns a single role type by slug.
// TODO: standardize future service-scoped role type slugs on GCP IAM-style
// single-segment "<service>.<rolename>" identifiers rather than slash paths.
func (s *GRPCServer) GetRoleType(ctx context.Context, req *messagesv1.GetRoleTypeRequest) (*messagesv1.GetRoleTypeResponse, error) {
	if _, err := s.auth(ctx, nil); err != nil {
		return nil, err
	}
	if req.GetSlug() == "" {
		return nil, mapErr(errInvalidArgument)
	}
	rt, err := s.svc.mgmt.GetRoleType(ctx, req.GetSlug())
	if err != nil {
		return nil, mapErr(err)
	}
	if rt == nil {
		return nil, mapErr(errNotFound)
	}
	return &messagesv1.GetRoleTypeResponse{RoleType: toProtoRoleType(rt)}, nil
}

// ── Direct permission listing ─────────────────────────────────────────────

func (s *GRPCServer) listPermissions(
	cursorScope string,
	listFn func(f repository.PermissionFilter) ([]permissions.DirectGrant, int64, error),
	reqResourceType, reqResourceID, reqPermissionType string,
	exact bool,
	after string,
	pageSizeRaw int32,
) (*messagesv1.ListManagementPermissionsResponse, error) {
	cursor, err := decodeCursor(cursorScope, after)
	if err != nil {
		return nil, mapErr(err)
	}
	pageSize, err := normalizePageSize(pageSizeRaw)
	if err != nil {
		return nil, mapErr(err)
	}
	f := repository.PermissionFilter{
		ResourceType:   reqResourceType,
		ResourceID:     reqResourceID,
		PermissionType: reqPermissionType,
		Exact:          exact,
		After:          cursor,
		PageSize:       pageSize,
	}
	if reqPermissionType != "" && !exact {
		if reqResourceType == "" {
			typeRels, expErr := s.svc.insp.ExpandPermissionTypeAll(reqPermissionType)
			if expErr != nil {
				return nil, mapErr(errInvalidArgument)
			}
			f.TypeRelations = typeRels
		} else {
			relations, expErr := s.svc.insp.ExpandPermissionType(reqResourceType, reqPermissionType, false)
			if expErr != nil {
				return nil, mapErr(errInvalidArgument)
			}
			f.Relations = relations
		}
	}
	grants, next, err := listFn(f)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListManagementPermissionsResponse{}
	for i := range grants {
		out.Permissions = append(out.Permissions, toProtoGrant(&grants[i]))
	}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScope, next)
	}
	return out, nil
}

func (s *GRPCServer) ListRolePermissions(ctx context.Context, req *messagesv1.ListRolePermissionsRequest) (*messagesv1.ListManagementPermissionsResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	role, err := s.svc.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return nil, mapErr(err)
	}
	if role == nil {
		return nil, mapErr(errNotFound)
	}
	return s.listPermissions(cursorScopeRolePermissions, func(f repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
		return s.svc.mgmt.ListRolePermissions(ctx, tenant, roleID, f)
	}, req.GetResourceType(), req.GetResourceId(), req.GetPermissionType(), req.GetExact(), req.GetAfter(), req.GetPageSize())
}

func (s *GRPCServer) prepareRoleSubjectList(ctx context.Context, cursorScope string, reqTenant *string, roleIDRaw, afterRaw string, pageSizeRaw int32) (tenant, roleID string, after int64, pageSize int, err error) {
	c, err := s.auth(ctx, reqTenant)
	if err != nil {
		return "", "", 0, 0, err
	}
	tenant = c.tenantID
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return "", "", 0, 0, mapErr(err)
	}
	roleID, err = parseRoleID(roleIDRaw)
	if err != nil {
		return "", "", 0, 0, mapErr(err)
	}
	role, err := s.svc.mgmt.GetRole(ctx, tenant, roleID)
	if err != nil {
		return "", "", 0, 0, mapErr(err)
	}
	if role == nil {
		return "", "", 0, 0, mapErr(errNotFound)
	}
	after, err = decodeCursor(cursorScope, afterRaw)
	if err != nil {
		return "", "", 0, 0, mapErr(err)
	}
	pageSize, err = normalizePageSize(pageSizeRaw)
	if err != nil {
		return "", "", 0, 0, mapErr(err)
	}
	return tenant, roleID, after, pageSize, nil
}

func (s *GRPCServer) ListRoleUsers(ctx context.Context, req *messagesv1.ListRoleUsersRequest) (*messagesv1.ListRoleUsersResponse, error) {
	tenant, roleID, after, pageSize, err := s.prepareRoleSubjectList(ctx, cursorScopeRoleUsers, req.Tenant, req.GetRoleId(), req.GetAfter(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	userIDs, next, err := s.svc.mgmt.ListRoleUsers(ctx, tenant, roleID, after, pageSize)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRoleUsersResponse{UserIds: userIDs}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScopeRoleUsers, next)
	}
	return out, nil
}

func (s *GRPCServer) ListRoleGroups(ctx context.Context, req *messagesv1.ListRoleGroupsRequest) (*messagesv1.ListRoleGroupsResponse, error) {
	tenant, roleID, after, pageSize, err := s.prepareRoleSubjectList(ctx, cursorScopeRoleGroups, req.Tenant, req.GetRoleId(), req.GetAfter(), req.GetPageSize())
	if err != nil {
		return nil, err
	}
	groupIDs, next, err := s.svc.mgmt.ListRoleGroups(ctx, tenant, roleID, after, pageSize)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRoleGroupsResponse{GroupIds: groupIDs}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScopeRoleGroups, next)
	}
	return out, nil
}

func (s *GRPCServer) ListUserPermissions(ctx context.Context, req *messagesv1.ListUserPermissionsRequest) (*messagesv1.ListManagementPermissionsResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	tenant := c.tenantID
	if userID != c.sub {
		if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
			return nil, mapErr(err)
		}
	}
	return s.listPermissions(cursorScopeUserPermissions, func(f repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
		return s.svc.mgmt.ListUserPermissions(ctx, tenant, userID, f)
	}, req.GetResourceType(), req.GetResourceId(), req.GetPermissionType(), req.GetExact(), req.GetAfter(), req.GetPageSize())
}

func (s *GRPCServer) ListGroupPermissions(ctx context.Context, req *messagesv1.ListGroupPermissionsRequest) (*messagesv1.ListManagementPermissionsResponse, error) {
	c, err := s.authStrictTenant(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	if !permissions.ValidateGroupUUID(req.GetGroupId()) {
		return nil, mapErr(errInvalidArgument)
	}
	if err := s.svc.requireGroupAccess(ctx, c, req.GetGroupId(), "can_view"); err != nil {
		return nil, mapErr(err)
	}
	return s.listPermissions(cursorScopeGroupPermissions, func(f repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
		return s.svc.mgmt.ListGroupPermissions(ctx, c.tokenTenantID, req.GetGroupId(), f)
	}, req.GetResourceType(), req.GetResourceId(), req.GetPermissionType(), req.GetExact(), req.GetAfter(), req.GetPageSize())
}

// ── Permission grants/revokes ─────────────────────────────────────────────

func toPermissionItems(items []*messagesv1.PermissionItem) []permissions.PermissionItem {
	out := make([]permissions.PermissionItem, 0, len(items))
	for _, it := range items {
		out = append(out, permissions.PermissionItem{
			ResourceType:   it.GetResourceType(),
			ResourceID:     it.GetResourceId(),
			PermissionType: it.GetPermissionType(),
		})
	}
	return out
}

func (s *GRPCServer) grantOrRevoke(ctx context.Context, c *caller, tenant, subjectKind, operation string, items []*messagesv1.PermissionItem, subjectOf func(*messagesv1.PermissionItem) (subject, relation, object string), idem string, request proto.Message) (*messagesv1.MutationAccepted, error) {
	domainItems := toPermissionItems(items)
	if err := s.svc.inspectGrantPayload(ctx, c, domainItems, subjectKind, operation); err != nil {
		return nil, mapErr(err)
	}
	ops := make([]*messagesv1.PermissionOperation, 0, len(items))
	for _, it := range items {
		subject, relation, object := subjectOf(it)
		ops = append(ops, &messagesv1.PermissionOperation{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
			Subject:  subject,
			Relation: relation,
			Object:   object,
		})
	}
	opID, err := s.svc.enqueue(ctx, c, tenant, operation, ops, idem, request)
	if err != nil {
		return nil, mapErr(err)
	}
	setAccepted(ctx, opID, tenant, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

func (s *GRPCServer) revoke(ctx context.Context, c *caller, tenant, subjectKind, operation string, items []*messagesv1.PermissionItem, subjectOf func(*messagesv1.PermissionItem) (subject, relation, object string), idem string, request proto.Message) (*messagesv1.MutationAccepted, error) {
	domainItems := toPermissionItems(items)
	if err := s.svc.inspectGrantPayload(ctx, c, domainItems, subjectKind, operation); err != nil {
		return nil, mapErr(err)
	}
	ops := make([]*messagesv1.PermissionOperation, 0, len(items))
	for _, it := range items {
		subject, relation, object := subjectOf(it)
		ops = append(ops, &messagesv1.PermissionOperation{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
			Subject:  subject,
			Relation: relation,
			Object:   object,
		})
	}
	opID, err := s.svc.enqueue(ctx, c, tenant, operation, ops, idem, request)
	if err != nil {
		return nil, mapErr(err)
	}
	setAccepted(ctx, opID, tenant, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

func (s *GRPCServer) GrantRolePermissions(ctx context.Context, req *messagesv1.GrantRolePermissionsRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireActiveRole(ctx, tenant, roleID); err != nil {
		return nil, mapErr(err)
	}
	subject := "role:" + roleID + "#assignee"
	return s.grantOrRevoke(ctx, c, tenant, "role", "grant_role_permissions", req.GetItems(), func(it *messagesv1.PermissionItem) (string, string, string) {
		return subject, it.GetPermissionType(), it.GetResourceType() + ":" + it.GetResourceId()
	}, idempotencyKey(ctx), req)
}

func (s *GRPCServer) RevokeRolePermissions(ctx context.Context, req *messagesv1.RevokeRolePermissionsRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireActiveRole(ctx, tenant, roleID); err != nil {
		return nil, mapErr(err)
	}
	subject := "role:" + roleID + "#assignee"
	return s.revoke(ctx, c, tenant, "role", "revoke_role_permissions", req.GetItems(), func(it *messagesv1.PermissionItem) (string, string, string) {
		return subject, it.GetPermissionType(), it.GetResourceType() + ":" + it.GetResourceId()
	}, idempotencyKey(ctx), req)
}

func (s *GRPCServer) GrantUserPermissions(ctx context.Context, req *messagesv1.GrantUserPermissionsRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	// TODO(#160): revisit caller/target tenant scope checks once direct
	// permission grants carry resource-derived tenancy.
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireTenantUserMembership(ctx, c, tenant, userID); err != nil {
		return nil, mapErr(err)
	}
	subject := "user:" + userID
	return s.grantOrRevoke(ctx, c, tenant, "user", "grant_user_permissions", req.GetItems(), func(it *messagesv1.PermissionItem) (string, string, string) {
		return subject, it.GetPermissionType(), it.GetResourceType() + ":" + it.GetResourceId()
	}, idempotencyKey(ctx), req)
}

func (s *GRPCServer) RevokeUserPermissions(ctx context.Context, req *messagesv1.RevokeUserPermissionsRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	// TODO(#160): revisit caller tenant scope checks once direct permission
	// grants carry resource-derived tenancy.
	if err := s.svc.requireTenantRead(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	subject := "user:" + userID
	return s.revoke(ctx, c, tenant, "user", "revoke_user_permissions", req.GetItems(), func(it *messagesv1.PermissionItem) (string, string, string) {
		return subject, it.GetPermissionType(), it.GetResourceType() + ":" + it.GetResourceId()
	}, idempotencyKey(ctx), req)
}

// ── User/Group role assignments ───────────────────────────────────────────

func (s *GRPCServer) ListUserRoles(ctx context.Context, req *messagesv1.ListUserRolesRequest) (*messagesv1.ListRolesResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	if userID != c.sub {
		if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
			return nil, mapErr(err)
		}
	}
	after, err := decodeCursor(cursorScopeUserRoles, req.GetAfter())
	if err != nil {
		return nil, mapErr(err)
	}
	pageSize, err := normalizePageSize(req.GetPageSize())
	if err != nil {
		return nil, mapErr(err)
	}
	roles, next, err := s.svc.mgmt.ListUserRoles(ctx, tenant, userID, after, pageSize)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRolesResponse{}
	for i := range roles {
		out.Roles = append(out.Roles, toProtoRole(&roles[i]))
	}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScopeUserRoles, next)
	}
	return out, nil
}

// TODO(#160): revisit whether role assignment requires caller privilege checks
// against role grants or continues following tenant-admin IAM delegation.
func (s *GRPCServer) AssignUserRole(ctx context.Context, req *messagesv1.AssignUserRoleRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireActiveRole(ctx, tenant, roleID); err != nil {
		return nil, mapErr(err)
	}
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireTenantUserMembership(ctx, c, tenant, userID); err != nil {
		return nil, mapErr(err)
	}
	ops := []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  "user:" + userID,
		Relation: "assignee",
		Object:   "role:" + roleID,
	}}
	opID, err := s.svc.enqueue(ctx, c, tenant, "assign_user_role", ops, idempotencyKey(ctx), req)
	if err != nil {
		return nil, mapErr(err)
	}
	setAccepted(ctx, opID, tenant, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

func (s *GRPCServer) RemoveUserRole(ctx context.Context, req *messagesv1.RemoveRoleAssignmentRequest) (*messagesv1.MutationAccepted, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	if err := s.svc.requireAdmin(ctx, c, tenant); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(req.GetRoleId())
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireActiveRole(ctx, tenant, roleID); err != nil {
		return nil, mapErr(err)
	}
	userID, err := validateUserID(req.GetUserId())
	if err != nil {
		return nil, mapErr(err)
	}
	ops := []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
		Subject:  "user:" + userID,
		Relation: "assignee",
		Object:   "role:" + roleID,
	}}
	opID, err := s.svc.enqueue(ctx, c, tenant, "remove_user_role", ops, idempotencyKey(ctx), req)
	if err != nil {
		return nil, mapErr(err)
	}
	setAccepted(ctx, opID, tenant, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

func (s *GRPCServer) ListGroupRoles(ctx context.Context, req *messagesv1.ListGroupRolesRequest) (*messagesv1.ListRolesResponse, error) {
	c, err := s.authStrictTenant(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	if !permissions.ValidateGroupUUID(req.GetGroupId()) {
		return nil, mapErr(errInvalidArgument)
	}
	if err := s.svc.requireGroupAccess(ctx, c, req.GetGroupId(), "can_view"); err != nil {
		return nil, mapErr(err)
	}
	after, err := decodeCursor(cursorScopeGroupRoles, req.GetAfter())
	if err != nil {
		return nil, mapErr(err)
	}
	pageSize, err := normalizePageSize(req.GetPageSize())
	if err != nil {
		return nil, mapErr(err)
	}
	roles, next, err := s.svc.mgmt.ListGroupRoles(ctx, c.tokenTenantID, req.GetGroupId(), after, pageSize)
	if err != nil {
		return nil, mapErr(err)
	}
	out := &messagesv1.ListRolesResponse{}
	for i := range roles {
		out.Roles = append(out.Roles, toProtoRole(&roles[i]))
	}
	if next > 0 {
		out.NextCursor = encodeCursor(cursorScopeGroupRoles, next)
	}
	return out, nil
}

// TODO(#160): revisit whether role assignment requires caller privilege checks
// against role grants or continues following tenant-admin IAM delegation.
func (s *GRPCServer) AssignGroupRole(ctx context.Context, req *messagesv1.AssignGroupRoleRequest) (*messagesv1.MutationAccepted, error) {
	return s.mutateGroupRole(ctx, req.Tenant, req.GetGroupId(), req.GetRoleId(), messagesv1.PermissionOp_PERMISSION_OP_WRITE, "assign_group_role", req)
}

func (s *GRPCServer) RemoveGroupRole(ctx context.Context, req *messagesv1.RemoveGroupRoleAssignmentRequest) (*messagesv1.MutationAccepted, error) {
	return s.mutateGroupRole(ctx, req.Tenant, req.GetGroupId(), req.GetRoleId(), messagesv1.PermissionOp_PERMISSION_OP_DELETE, "remove_group_role", req)
}

func (s *GRPCServer) mutateGroupRole(ctx context.Context, reqTenant *string, groupID, rawRoleID string, op messagesv1.PermissionOp, rpc string, request proto.Message) (*messagesv1.MutationAccepted, error) {
	c, err := s.authStrictTenant(ctx, reqTenant)
	if err != nil {
		return nil, err
	}
	if !permissions.ValidateGroupUUID(groupID) {
		return nil, mapErr(errInvalidArgument)
	}
	if err := s.svc.requireGroupAccess(ctx, c, groupID, "can_edit"); err != nil {
		return nil, mapErr(err)
	}
	roleID, err := parseRoleID(rawRoleID)
	if err != nil {
		return nil, mapErr(err)
	}
	if err := s.svc.requireActiveRole(ctx, c.tokenTenantID, roleID); err != nil {
		return nil, mapErr(err)
	}
	ops := []*messagesv1.PermissionOperation{{
		Op:       op,
		Subject:  "group:" + groupID + "#member",
		Relation: "assignee",
		Object:   "role:" + roleID,
	}}
	opID, err := s.svc.enqueue(ctx, c, c.tokenTenantID, rpc, ops, idempotencyKey(ctx), request)
	if err != nil {
		return nil, mapErr(err)
	}
	setAccepted(ctx, opID, c.tokenTenantID, c.tokenTenantID)
	return &messagesv1.MutationAccepted{OperationId: opID, Status: "received"}, nil
}

// ── Operation status ──────────────────────────────────────────────────────

func isOperationCreator(idempotencyKey, tenant, sub string) bool {
	if sub == "" {
		return false
	}
	return strings.HasPrefix(idempotencyKey, tenant+":"+sub+":")
}

func (s *GRPCServer) GetOperation(ctx context.Context, req *messagesv1.GetOperationRequest) (*messagesv1.GetOperationResponse, error) {
	c, err := s.auth(ctx, req.Tenant)
	if err != nil {
		return nil, err
	}
	tenant := c.tenantID
	operationID, err := uuid.Parse(req.GetOperationId())
	if err != nil {
		if authErr := s.svc.requireTenantRead(ctx, c, tenant); authErr != nil {
			if errors.Is(authErr, errPermissionDenied) {
				return nil, mapErr(errNotFound)
			}
			return nil, mapErr(authErr)
		}
		return nil, mapErr(errNotFound)
	}
	rec, err := s.svc.work.GetByID(ctx, operationID.String())
	if err != nil {
		return nil, mapErr(err)
	}
	visibleMatch := rec != nil && rec.Service == managementServiceSlug && rec.Tenant == tenant
	if !visibleMatch || !isOperationCreator(rec.IdempotencyKey, tenant, c.sub) {
		if authErr := s.svc.requireTenantRead(ctx, c, tenant); authErr != nil {
			if errors.Is(authErr, errPermissionDenied) {
				return nil, mapErr(errNotFound)
			}
			return nil, mapErr(authErr)
		}
		if !visibleMatch {
			return nil, mapErr(errNotFound)
		}
	}
	out := &messagesv1.GetOperationResponse{
		OperationId: rec.ID,
		Status:      operationStatus(rec.Status),
		CreatedAt:   timestamppb.New(rec.CreatedAt),
		UpdatedAt:   timestamppb.New(rec.UpdatedAt),
	}
	if rec.Status == permissions.StatusFailed {
		if rec.LastErrorCode != nil {
			out.Error = *rec.LastErrorCode
		} else if rec.LastError != nil {
			out.Error = "operation_failed"
		}
	}
	return out, nil
}
