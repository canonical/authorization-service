//go:build integration

// Package management_test exercises the ReBAC management service end-to-end
// through its gRPC transport against real PostgreSQL and OpenFGA containers,
// using a stub token verifier in place of a live STS JWKS.
package management_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	openfga "github.com/openfga/go-sdk"
	fgaclient "github.com/openfga/go-sdk/client"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	mgmt "github.com/canonical/authorization-service/internal/service/management"
	"github.com/canonical/authorization-service/internal/service/worker"
	"github.com/canonical/authorization-service/internal/testutil"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

// stubToken carries claims to the management service.
type stubToken struct{ claims map[string]any }

func (s *stubToken) Claims(v interface{}) error {
	raw, err := json.Marshal(s.claims)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

// stubVerifier maps bearer token strings to claims.
type stubVerifier struct {
	tokens map[string]map[string]any
}

func (v *stubVerifier) Verify(_ context.Context, token string) (mgmt.TokenClaimsCarrier, error) {
	claims, ok := v.tokens[token]
	if !ok {
		return nil, fmt.Errorf("unknown token")
	}
	return &stubToken{claims: claims}, nil
}

// testModel is a minimal OpenFGA model for management E2E: tenant admin via
// tenant can_delete, standardized generic-asset, and temporary support/group.
const testModel = `
model
  schema 1.1

type user

type group
  relations
    define member: [user]
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit or member

type role
  relations
    define assignee: [user, group#member]
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit or assignee

type tenant
  relations
    define can_delete: [user, group#member, role#assignee]
    define can_edit: [user, group#member, role#assignee] or can_delete
    define can_view: [user, group#member, role#assignee] or can_edit

type generic-asset
  relations
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit

type support/group
  relations
    define member: [user]
`

type mgmtFixture struct {
	client   messagesv1.RebacManagementServiceClient
	verifier *stubVerifier
}

// bearer returns outgoing gRPC metadata carrying the token.
func bearer(token string) metadata.MD {
	return metadata.Pairs("authorization", "Bearer "+token)
}

func TestManagement_EndToEnd(t *testing.T) {
	ctx := context.Background()

	// PostgreSQL + migrations.
	pgCtr, pgDSN, pgCfg, err := suite.StartPostgres(ctx)
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer testutil.StopContainer(ctx, pgCtr)
	if err := suite.RunMigrations(ctx, pgDSN); err != nil {
		t.Fatalf("run migrations: %v", err)
	}
	pgClient, pgPool := suite.NewTestPostgres(t, pgDSN, pgCfg)

	// OpenFGA + test model.
	fgaReq := testcontainers.ContainerRequest{
		Image:        "openfga/openfga:v1.14.1",
		ExposedPorts: []string{"8080/tcp"},
		Cmd:          []string{"run"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
	}
	fgaCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{ContainerRequest: fgaReq, Started: true})
	if err != nil {
		t.Fatalf("start openfga: %v", err)
	}
	defer testutil.StopContainer(ctx, fgaCtr)
	fgaPort, err := fgaCtr.MappedPort(ctx, "8080/tcp")
	if err != nil {
		t.Fatalf("openfga port: %v", err)
	}
	fgaHost, err := fgaCtr.Host(ctx)
	if err != nil {
		t.Fatalf("openfga host: %v", err)
	}
	fga, err := fgaclient.NewSdkClient(&fgaclient.ClientConfiguration{ApiUrl: "http://" + net.JoinHostPort(fgaHost, fgaPort.Port())})
	if err != nil {
		t.Fatalf("openfga client: %v", err)
	}
	store, err := fga.CreateStore(ctx).Body(fgaclient.ClientCreateStoreRequest{Name: "mgmt-store"}).Execute()
	if err != nil {
		t.Fatalf("create store: %v", err)
	}
	fga.SetStoreId(store.GetId())

	parsed, err := transformer.TransformDSLToProto(testModel)
	if err != nil {
		t.Fatalf("compile model: %v", err)
	}
	writeReq := fgaclient.ClientWriteAuthorizationModelRequest{}
	modelJSON, err := protojson.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshal model: %v", err)
	}
	if err := json.Unmarshal(modelJSON, &writeReq); err != nil {
		t.Fatalf("decode model into write request: %v", err)
	}
	modelResp, err := fga.WriteAuthorizationModel(ctx).Body(writeReq).Execute()
	if err != nil {
		t.Fatalf("write model: %v", err)
	}
	modelID := modelResp.GetAuthorizationModelId()
	if err := fga.SetAuthorizationModelId(modelID); err != nil {
		t.Fatalf("set model id: %v", err)
	}

	const (
		groupAdmins      = "aaaaaaaa-bbbb-cccc-8ddd-eeeeeeeeeeee"
		groupOtherAdmins = "bbbbbbbb-cccc-dddd-8eee-ffffffffffff"
		groupOps         = "cccccccc-dddd-eeee-8fff-000000000000"
	)

	// Seed OpenFGA: a tenant admin group holding can_delete on tenant:acme,
	// u-alice with can_edit on generic-asset:doc-1 (and member of support/group),
	// u-bob with only can_view (below baseline), and u-super with can_delete.
	if _, err := fga.Write(ctx).Body(fgaclient.ClientWriteRequest{
		Writes: []fgaclient.ClientTupleKey{
			{User: "group:" + groupAdmins + "#member", Relation: "can_delete", Object: "tenant:acme"},
			{User: "group:" + groupOtherAdmins + "#member", Relation: "can_delete", Object: "tenant:other"},
			{User: "user:u-global-admin", Relation: "assignee", Object: "role:admin"},
			{User: "user:u-alice", Relation: "can_edit", Object: "generic-asset:doc-1"},
			{User: "user:u-alice", Relation: "can_edit", Object: "group:" + groupOps},
			{User: "user:u-group-editor", Relation: "can_edit", Object: "group:" + groupOps},
			{User: "user:u-alice", Relation: "member", Object: "support/group:g-support"},
			{User: "user:u-erin", Relation: "can_edit", Object: "generic-asset:doc-1"},
			{User: "user:u-bob", Relation: "can_view", Object: "tenant:acme"},
			{User: "user:u-bob", Relation: "can_view", Object: "tenant:other"},
			{User: "user:u-bob", Relation: "can_view", Object: "generic-asset:doc-1"},
			{User: "user:u-super", Relation: "can_delete", Object: "generic-asset:doc-1"},
			{User: "user:u-super", Relation: "can_view", Object: "tenant:acme"},
		},
	}).Execute(); err != nil {
		t.Fatalf("seed openfga tuples: %v", err)
	}
	insp, err := permissions.NewModelInspector(parsed)
	if err != nil {
		t.Fatalf("build inspector: %v", err)
	}
	reg := metrics.NewRegistry()
	mgmtRepo := repository.NewPostgresManagementRepository(pgClient, nil)
	workRepo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)

	verifier := &stubVerifier{tokens: map[string]map[string]any{
		"tok-group-admin":  {"sub": "u-alice", "tenant_id": "acme", "groups": []any{groupAdmins}},
		"tok-group-editor": {"sub": "u-group-editor", "tenant_id": "acme"},
		"tok-group-member": {"sub": "u-bob", "tenant_id": "acme", "groups": []any{groupOps}},
		"tok-plain":        {"sub": "u-bob", "tenant_id": "acme"},
		"tok-no-tenant":    {"sub": "u-carol"},
		"tok-other-tenant": {"sub": "u-dave", "tenant_id": "other"},
		"tok-other-admin":  {"sub": "u-erin", "tenant_id": "other", "groups": []any{groupOtherAdmins}},
		"tok-super":        {"sub": "u-super", "tenant_id": "acme"},
		"tok-acme-no-view": {"sub": "u-outsider", "tenant_id": "acme"},
		"tok-global-admin": {"sub": "u-global-admin"},
	}}
	svc := mgmt.NewService(
		mgmt.NewOIDCVerifierAdapter(func(ctx context.Context, token string) (mgmt.TokenClaimsCarrier, error) {
			return verifier.Verify(ctx, token)
		}),
		&fgaChecker{client: fga},
		mgmtRepo,
		workRepo,
		insp,
		metrics.NewManagementRecorder(reg),
		suite.TestLogger,
	)

	processor := worker.NewProcessor(
		workRepo,
		worker.NewOpenFGAApplier(fga, modelID),
		listen.NewDecoder(),
		5,
		metrics.NewProcessorRecorder(reg),
		suite.TestLogger,
	)
	claimOne := func() permissions.ClaimedRow {
		t.Helper()
		rows, err := workRepo.ClaimBatch(ctx, 10, 0)
		if err != nil {
			t.Fatalf("claim work: %v", err)
		}
		if len(rows) != 1 {
			t.Fatalf("expected one work row, got %d", len(rows))
		}
		return rows[0]
	}
	grpcSvc := mgmt.NewGRPCServer(svc)

	// Serve gRPC on an in-process listener with the production metrics interceptor.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer(grpc.UnaryInterceptor(grpcSvc.UnaryInterceptor()))
	grpcSvc.Register(grpcServer)
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.GracefulStop()

	conn, err := grpc.NewClient(lis.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	cli := messagesv1.NewRebacManagementServiceClient(conn)

	// ── Permission catalog ────────────────────────────────────────────────
	catResp, err := cli.ListAvailablePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListAvailablePermissionsRequest{})
	if err != nil {
		t.Fatalf("ListAvailablePermissions: %v", err)
	}
	var sawGenericAsset, sawSupportGroup, sawGroup, sawRole bool
	for _, rt := range catResp.GetResourceTypes() {
		switch rt.GetResourceType() {
		case "generic-asset":
			sawGenericAsset = true
			for _, p := range rt.GetPermissionTypes() {
				if p == "can_grant" {
					t.Fatalf("can_grant must not exist in assignable catalog")
				}
			}
		case "group":
			sawGroup = true
			for _, p := range rt.GetPermissionTypes() {
				if p == "member" {
					t.Fatalf("ephemeral group#member must not appear in assignable catalog")
				}
			}
		case "role":
			sawRole = true
			for _, p := range rt.GetPermissionTypes() {
				if p == "assignee" {
					t.Fatalf("reserved role#assignee must not appear in assignable catalog")
				}
			}
		case "support/group":
			sawSupportGroup = true
		case "user", "service":
			t.Fatalf("core primitive %q must be excluded from assignable catalog", rt.GetResourceType())
		}
	}
	if !sawGenericAsset || !sawSupportGroup || !sawGroup || !sawRole {
		t.Fatalf("expected generic-asset, group, role, and support/group in permission catalog, got %+v", catResp.GetResourceTypes())
	}
	// ── Auth: missing/unknown token → Unauthenticated ─────────────────────
	if _, err := cli.ListAvailablePermissions(metadata.NewOutgoingContext(ctx, bearer("bogus")), &messagesv1.ListAvailablePermissionsRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("expected Unauthenticated for unknown token, got %v", err)
	}

	// ── Role CRUD (tenant-scoped, group-backed admin) ─────────────────────
	roleID := "00000000-0000-7000-8000-0000000000a1"
	upResp, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: roleID,
		Name:   "editors",
	})
	if err != nil {
		// Surface the underlying OpenFGA error for debugging.
		t.Logf("UpsertRole error details: %+v", err)
		t.Fatalf("UpsertRole: %v", err)
	}
	if upResp.GetRole().GetName() != "editors" || upResp.GetRole().GetTenant() != "acme" {
		t.Fatalf("unexpected upserted role: %+v", upResp.GetRole())
	}

	// Duplicate active role name in the same tenant → AlreadyExists.
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: "00000000-0000-7000-8000-0000000000a3",
		Name:   "editors",
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists for duplicate role name, got %v", err)
	}

	// Non-admin (plain member, no can_edit on tenant:acme) is denied role writes.
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.UpsertRoleRequest{
		RoleId: "00000000-0000-7000-8000-0000000000a2",
		Name:   "nope",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-admin role write, got %v", err)
	}

	// Explicit empty tenant selects global scope, not the token tenant.
	if _, err := cli.ListRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListRolesRequest{
		Tenant: new(""),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected global-scope denial for explicit empty tenant, got %v", err)
	}

	// ── User role assignment (group-backed admin) ─────────────────────────
	role2ID := "00000000-0000-7000-8000-0000000000a4"
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: role2ID,
		Name:   "auditors",
	}); err != nil {
		t.Fatalf("UpsertRole second role: %v", err)
	}

	assignMD := metadata.Pairs(
		"authorization", "Bearer tok-group-admin",
		"idempotency-key", "assign-u-bob-1",
	)
	assignReq := &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: roleID,
	}
	assignResp, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, assignMD), assignReq)
	if err != nil {
		t.Fatalf("AssignUserRole: %v", err)
	}
	if assignResp.GetOperationId() == "" || assignResp.GetStatus() != "received" {
		t.Fatalf("expected 202-style operation, got %+v", assignResp)
	}

	// Replaying the identical request returns the original operation.
	replayResp, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, assignMD), assignReq)
	if err != nil {
		t.Fatalf("AssignUserRole replay: %v", err)
	}
	if replayResp.GetOperationId() != assignResp.GetOperationId() {
		t.Fatalf("expected replayed operation %q, got %q", assignResp.GetOperationId(), replayResp.GetOperationId())
	}

	// Reusing the key for a different request is rejected.
	if _, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, assignMD), &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: role2ID,
	}); status.Code(err) != codes.AlreadyExists {
		t.Fatalf("expected AlreadyExists for idempotency-key reuse, got %v", err)
	}

	// Operation status is visible to the same tenant.
	opResp, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GetOperationRequest{
		OperationId: assignResp.GetOperationId(),
	})
	if err != nil {
		t.Fatalf("GetOperation: %v", err)
	}
	if opResp.GetOperationId() != assignResp.GetOperationId() {
		t.Fatalf("GetOperation returned wrong id: %v", opResp.GetOperationId())
	}

	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GetOperationRequest{
		OperationId: "not-a-uuid",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for malformed operation id, got %v", err)
	}
	if _, err := cli.ListRoles(metadata.NewOutgoingContext(ctx, bearer("tok-acme-no-view")), &messagesv1.ListRolesRequest{}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for same-token-tenant caller without can_view, got %v", err)
	}
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-acme-no-view")), &messagesv1.GetOperationRequest{
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for GetOperation without tenant read, got %v", err)
	}
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.GetOperationRequest{
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for cross-tenant GetOperation, got %v", err)
	}
	if selfGlobal, err := cli.ListUserRoles(metadata.NewOutgoingContext(ctx, bearer("tok-no-tenant")), &messagesv1.ListUserRolesRequest{
		UserId: "u-carol",
	}); err != nil || len(selfGlobal.GetRoles()) != 0 {
		t.Fatalf("expected empty self ListUserRoles at global scope, got %+v err=%v", selfGlobal, err)
	}
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		Tenant: new(""),
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-admin explicit global grant, got %v", err)
	}

	// Run the worker and verify the assignment is applied to OpenFGA and mirrored.
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process assignment: %v", err)
	}
	opResp, err = cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GetOperationRequest{
		OperationId: assignResp.GetOperationId(),
	})
	if err != nil {
		t.Fatalf("GetOperation after worker: %v", err)
	}
	if opResp.GetStatus() != "completed" {
		t.Fatalf("expected completed operation, got %q", opResp.GetStatus())
	}
	rolesResp, err := cli.ListUserRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserRolesRequest{
		UserId: "u-bob",
	})
	if err != nil {
		t.Fatalf("ListUserRoles after worker: %v", err)
	}
	if len(rolesResp.GetRoles()) != 1 || rolesResp.GetRoles()[0].GetRoleId() != roleID {
		t.Fatalf("expected assigned role in mirror, got %+v", rolesResp.GetRoles())
	}
	usersResp, err := cli.ListRoleUsers(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRoleUsersRequest{
		RoleId: roleID,
	})
	if err != nil {
		t.Fatalf("ListRoleUsers after worker: %v", err)
	}
	if len(usersResp.GetUserIds()) != 1 || usersResp.GetUserIds()[0] != "u-bob" {
		t.Fatalf("expected direct role assignee u-bob, got %+v", usersResp.GetUserIds())
	}

	// A caller whose token tenant differs cannot read the operation even when it
	// names the operation's tenant explicitly.
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-other-tenant")), &messagesv1.GetOperationRequest{
		Tenant:      new("acme"),
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for explicit cross-tenant read, got %v", err)
	}
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.GetOperationRequest{
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for token-tenant read, got %v", err)
	}

	// Operation from tenant acme is hidden from a different tenant scope.
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-no-tenant")), &messagesv1.GetOperationRequest{
		Tenant:      new("other-tenant"),
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for cross-tenant operation, got %v", err)
	}

	// A no-tenant caller cannot read an acme operation either.
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-no-tenant")), &messagesv1.GetOperationRequest{
		Tenant:      new("acme"),
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for no-tenant caller reading acme, got %v", err)
	}

	// ── Group role read gate: member allowed, non-member denied ───────────
	// u-alice is a contextual member of groupAdmins.
	// u-bob holds only can_view on tenant:acme (not admin) and is a contextual member of groupOps.
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-member")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
	}); err != nil {
		t.Fatalf("ListGroupRoles by non-admin contextual member: %v", err)
	}
	// Contextual member of groupOps is still denied on groupAdmins.
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-member")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupAdmins,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-member group role read, got %v", err)
	}
	// u-bob without groupOps in token is denied on groupOps.
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-member group role read, got %v", err)
	}

	// ── Direct user permission read (self) ────────────────────────────────
	permResp, err := cli.ListUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserPermissionsRequest{
		UserId: "u-bob",
	})
	if err != nil {
		t.Fatalf("ListUserPermissions self: %v", err)
	}
	_ = permResp // empty is fine pre-worker; assert no error and well-formed response

	// ── Baseline can_edit floor denial (u-bob holds only can_view) ────────
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied when caller lacks baseline can_edit, got %v", err)
	}

	// ── Attenuation ceiling denial (u-alice holds can_edit, not can_delete) ─
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_delete"},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied when caller escalates above can_edit, got %v", err)
	}

	// ── Non-member group can_edit + strict jwt.tenant_id gates ────────────
	if _, err := cli.AssignGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-editor")), &messagesv1.AssignGroupRoleRequest{
		GroupId: groupOps,
		RoleId:  role2ID,
	}); err != nil {
		t.Fatalf("AssignGroupRole by group can_edit editor: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process AssignGroupRole by group editor: %v", err)
	}
	if _, err := cli.RemoveGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-editor")), &messagesv1.RemoveGroupRoleAssignmentRequest{
		GroupId: groupOps,
		RoleId:  role2ID,
	}); err != nil {
		t.Fatalf("RemoveGroupRole by group can_edit editor: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process RemoveGroupRole by group editor: %v", err)
	}
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-no-tenant")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for empty jwt.tenant_id, got %v", err)
	}
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
		Tenant:  new("other"),
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for mismatched ?tenant=, got %v", err)
	}

	// ── Core primitives & group#member / non-UUID group rejected with InvalidArgument ─
	for _, tc := range []struct {
		rt, id, perm string
	}{
		{"role", "id-1", "member"},
		{"service", "id-1", "member"},
		{"group", groupOps, "member"},
		{"group", "non-uuid", "can_view"},
	} {
		if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
			UserId: "u-bob",
			Items: []*messagesv1.PermissionItem{
				{ResourceType: tc.rt, ResourceId: tc.id, PermissionType: tc.perm},
			},
		}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("expected InvalidArgument for %+v, got %v", tc, err)
		}
	}
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "group", ResourceId: groupOps, PermissionType: "can_view"},
		},
	}); err != nil {
		t.Fatalf("GrantUserPermissions on manageable core group: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process group can_view grant: %v", err)
	}
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
	}); err != nil {
		t.Fatalf("expected non-member with direct group can_view to list group roles, got %v", err)
	}
	if _, err := cli.RevokeUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RevokeUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "group", ResourceId: groupOps, PermissionType: "can_view"},
		},
	}); err != nil {
		t.Fatalf("RevokeUserPermissions on manageable core group: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process group can_view revoke: %v", err)
	}

	// ── Temporary */group allowance works as-is ───────────────────────────
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "support/group", ResourceId: "g-support", PermissionType: "member"},
		},
	}); err != nil {
		t.Fatalf("GrantUserPermissions on temporary */group: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process support/group grant: %v", err)
	}

	// ── Direct user permission grant (attenuated + higher-priority) & revoke ─
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-super")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_delete"},
		},
	}); err != nil {
		t.Fatalf("GrantUserPermissions can_delete by u-super: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process can_delete grant: %v", err)
	}
	if _, err := cli.RevokeUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-super")), &messagesv1.RevokeUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_delete"},
		},
	}); err != nil {
		t.Fatalf("RevokeUserPermissions can_delete by u-super: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process can_delete revoke: %v", err)
	}

	if _, err := fga.Write(ctx).Body(fgaclient.ClientWriteRequest{
		Deletes: []fgaclient.ClientTupleKeyWithoutCondition{
			{User: "user:u-bob", Relation: "can_view", Object: "generic-asset:doc-1"},
		},
	}).Execute(); err != nil {
		t.Fatalf("delete u-bob seed tuple: %v", err)
	}
	grantResp, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	})
	if err != nil {
		t.Fatalf("GrantUserPermissions: %v", err)
	}
	if grantResp.GetOperationId() == "" {
		t.Fatalf("expected grant operation id, got %+v", grantResp)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process grant: %v", err)
	}

	permResp, err = cli.ListUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserPermissionsRequest{
		UserId:       "u-bob",
		ResourceType: "generic-asset",
	})
	if err != nil {
		t.Fatalf("ListUserPermissions after grant: %v", err)
	}
	if len(permResp.GetPermissions()) != 1 || permResp.GetPermissions()[0].GetPermissionType() != "can_view" {
		t.Fatalf("expected direct can_view grant, got %+v", permResp.GetPermissions())
	}
	grantCheck, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
		User:     "user:u-bob",
		Relation: "can_view",
		Object:   "generic-asset:doc-1",
	}).Execute()
	if err != nil {
		t.Fatalf("check grant in OpenFGA: %v", err)
	}
	if !grantCheck.GetAllowed() {
		t.Fatal("expected OpenFGA to allow the direct grant")
	}

	if _, err := cli.RevokeUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RevokeUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	}); err != nil {
		t.Fatalf("RevokeUserPermissions: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process revoke: %v", err)
	}

	permResp, err = cli.ListUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserPermissionsRequest{
		UserId:       "u-bob",
		ResourceType: "generic-asset",
	})
	if err != nil {
		t.Fatalf("ListUserPermissions after revoke: %v", err)
	}
	if len(permResp.GetPermissions()) != 0 {
		t.Fatalf("expected direct grant to be removed, got %+v", permResp.GetPermissions())
	}
	revokeCheck, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
		User:     "user:u-bob",
		Relation: "can_view",
		Object:   "generic-asset:doc-1",
	}).Execute()
	if err != nil {
		t.Fatalf("check revoke in OpenFGA: %v", err)
	}
	if revokeCheck.GetAllowed() {
		t.Fatal("expected OpenFGA to deny the revoked grant")
	}
	// ── Two-tenant role isolation ─────────────────────────────────────────
	otherRoleID := "00000000-0000-7000-8000-0000000000b1"
	// Identical role name "editors" in tenant "other" must succeed.
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: otherRoleID,
		Name:   "editors",
	}); err != nil {
		t.Fatalf("UpsertRole in other tenant: %v", err)
	}
	// Cross-tenant overwrite by UUID must be denied.
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: roleID,
		Name:   "hijacked",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for cross-tenant UUID overwrite, got %v", err)
	}
	// Cross-tenant isolation (both implicit "other" and explicit Tenant: "acme").
	acmeScope := "acme"
	for _, tc := range []struct {
		name         string
		tenant       *string
		readOrDelErr codes.Code
	}{
		{name: "implicit", tenant: nil, readOrDelErr: codes.NotFound},
		{name: "explicit acme", tenant: &acmeScope, readOrDelErr: codes.PermissionDenied},
	} {
		t.Run("cross-tenant_"+tc.name, func(t *testing.T) {
			ctxOther := metadata.NewOutgoingContext(ctx, bearer("tok-other-admin"))
			if _, err := cli.AssignUserRole(ctxOther, &messagesv1.AssignUserRoleRequest{Tenant: tc.tenant, UserId: "u-bob", RoleId: roleID}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("AssignUserRole: expected PermissionDenied, got %v", err)
			}
			if _, err := cli.AssignGroupRole(ctxOther, &messagesv1.AssignGroupRoleRequest{Tenant: tc.tenant, GroupId: groupOps, RoleId: roleID}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("AssignGroupRole: expected PermissionDenied, got %v", err)
			}
			if _, err := cli.GrantRolePermissions(ctxOther, &messagesv1.GrantRolePermissionsRequest{
				Tenant: tc.tenant,
				RoleId: roleID,
				Items:  []*messagesv1.PermissionItem{{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"}},
			}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("GrantRolePermissions: expected PermissionDenied, got %v", err)
			}
			if _, err := cli.RemoveUserRole(ctxOther, &messagesv1.RemoveRoleAssignmentRequest{Tenant: tc.tenant, UserId: "u-bob", RoleId: roleID}); status.Code(err) != codes.PermissionDenied {
				t.Fatalf("RemoveUserRole: expected PermissionDenied, got %v", err)
			}
			if _, err := cli.DeleteRole(ctxOther, &messagesv1.DeleteRoleRequest{Tenant: tc.tenant, RoleId: roleID}); status.Code(err) != tc.readOrDelErr {
				t.Fatalf("DeleteRole: expected %v, got %v", tc.readOrDelErr, err)
			}
			if _, err := cli.ListRoleUsers(ctxOther, &messagesv1.ListRoleUsersRequest{Tenant: tc.tenant, RoleId: roleID}); status.Code(err) != tc.readOrDelErr {
				t.Fatalf("ListRoleUsers: expected %v, got %v", tc.readOrDelErr, err)
			}
			if _, err := cli.ListRolePermissions(ctxOther, &messagesv1.ListRolePermissionsRequest{Tenant: tc.tenant, RoleId: roleID}); status.Code(err) != tc.readOrDelErr {
				t.Fatalf("ListRolePermissions: expected %v, got %v", tc.readOrDelErr, err)
			}
		})
	}
	if _, err := cli.GetRole(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.GetRoleRequest{RoleId: roleID}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for cross-tenant GetRole, got %v", err)
	}
	stillOrig, err := cli.GetRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GetRoleRequest{RoleId: roleID})
	if err != nil || stillOrig.GetRole().GetName() != "editors" {
		t.Fatalf("expected role name editors intact after cross-tenant attempts, got %+v err=%v", stillOrig, err)
	}
	otherRoles, err := cli.ListRoles(metadata.NewOutgoingContext(ctx, bearer("tok-other-admin")), &messagesv1.ListRolesRequest{})
	if err != nil {
		t.Fatalf("ListRoles other tenant: %v", err)
	}
	var sawOtherEditors bool
	for _, r := range otherRoles.GetRoles() {
		if r.GetTenant() != "other" {
			t.Fatalf("expected only tenant 'other' roles, got %+v", r)
		}
		if r.GetRoleId() == otherRoleID {
			sawOtherEditors = true
		}
	}
	if !sawOtherEditors || len(otherRoles.GetRoles()) != 1 {
		t.Fatalf("expected only other tenant's custom role from read-only ListRoles, got %+v", otherRoles.GetRoles())
	}

	// ── Active-role RemoveUserRole / RemoveGroupRole end-to-end ─────────────
	if _, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: role2ID,
	}); err != nil {
		t.Fatalf("AssignUserRole role2: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process AssignUserRole role2: %v", err)
	}
	if _, err := cli.AssignGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignGroupRoleRequest{
		GroupId: groupOps,
		RoleId:  role2ID,
	}); err != nil {
		t.Fatalf("AssignGroupRole role2: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process AssignGroupRole role2: %v", err)
	}
	if _, err := cli.RemoveUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RemoveRoleAssignmentRequest{
		UserId: "u-bob",
		RoleId: role2ID,
	}); err != nil {
		t.Fatalf("RemoveUserRole role2: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process RemoveUserRole role2: %v", err)
	}
	if _, err := cli.RemoveGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RemoveGroupRoleAssignmentRequest{
		GroupId: groupOps,
		RoleId:  role2ID,
	}); err != nil {
		t.Fatalf("RemoveGroupRole role2: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process RemoveGroupRole role2: %v", err)
	}
	for _, tc := range []struct{ user, rel, obj string }{
		{"user:u-bob", "assignee", "role:" + role2ID},
		{"group:" + groupOps + "#member", "assignee", "role:" + role2ID},
	} {
		chk, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{User: tc.user, Relation: tc.rel, Object: tc.obj}).Execute()
		if err != nil || chk.GetAllowed() {
			t.Fatalf("expected removed assignment %+v to be false in OpenFGA, allowed=%v err=%v", tc, chk.GetAllowed(), err)
		}
	}
	var r2Users, r2Groups int
	if err := pgPool.QueryRow(ctx, `SELECT count(*) FROM user_roles WHERE role_id = $1`, role2ID).Scan(&r2Users); err != nil || r2Users != 0 {
		t.Fatalf("expected 0 user_roles for role2ID after removal, got %d err=%v", r2Users, err)
	}
	if err := pgPool.QueryRow(ctx, `SELECT count(*) FROM group_roles WHERE role_id = $1`, role2ID).Scan(&r2Groups); err != nil || r2Groups != 0 {
		t.Fatalf("expected 0 group_roles for role2ID after removal, got %d err=%v", r2Groups, err)
	}
	// ── Group assignment + role grant + positive OpenFGA controls before cleanup ─
	if _, err := cli.AssignGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignGroupRoleRequest{
		GroupId: groupOps,
		RoleId:  roleID,
	}); err != nil {
		t.Fatalf("AssignGroupRole: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process group assignment: %v", err)
	}
	// Verify ListRoleGroups returns the assigned group UUID.
	roleGroupsResp, err := cli.ListRoleGroups(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRoleGroupsRequest{
		RoleId: roleID,
	})
	if err != nil {
		t.Fatalf("ListRoleGroups: %v", err)
	}
	if len(roleGroupsResp.GetGroupIds()) != 1 || roleGroupsResp.GetGroupIds()[0] != groupOps {
		t.Fatalf("expected %s in ListRoleGroups, got %+v", groupOps, roleGroupsResp.GetGroupIds())
	}
	if _, err := cli.GrantRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantRolePermissionsRequest{
		RoleId: roleID,
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_edit"},
		},
	}); err != nil {
		t.Fatalf("GrantRolePermissions: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process role grant: %v", err)
	}

	// Positive ListRolePermissions with concentric vs exact filters and keyset pagination.
	rolePermsEdit, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId:         roleID,
		PermissionType: "can_edit",
	})
	if err != nil || len(rolePermsEdit.GetPermissions()) != 1 || rolePermsEdit.GetPermissions()[0].GetPermissionType() != "can_edit" {
		t.Fatalf("expected only can_edit under cross-type permission_type=can_edit, got %+v err=%v", rolePermsEdit, err)
	}
	rolePermsViewPage1, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId:         roleID,
		ResourceType:   "generic-asset",
		ResourceId:     "doc-1",
		PermissionType: "can_view",
		PageSize:       1,
	})
	if err != nil || len(rolePermsViewPage1.GetPermissions()) != 1 || rolePermsViewPage1.GetNextCursor() == "" {
		t.Fatalf("expected page 1 with next_cursor for concentric can_view, got %+v err=%v", rolePermsViewPage1, err)
	}
	rolePermsViewPage2, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId:         roleID,
		ResourceType:   "generic-asset",
		ResourceId:     "doc-1",
		PermissionType: "can_view",
		After:          rolePermsViewPage1.GetNextCursor(),
		PageSize:       1,
	})
	if err != nil || len(rolePermsViewPage2.GetPermissions()) != 1 || rolePermsViewPage2.GetNextCursor() != "" {
		t.Fatalf("expected page 2 without next_cursor, got %+v err=%v", rolePermsViewPage2, err)
	}
	// Verify opaque cursor contract: raw integer and cross-endpoint cursors are rejected.
	if _, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId: roleID,
		After:  "1",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for raw integer cursor, got %v", err)
	}
	if _, err := cli.ListRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolesRequest{
		After: rolePermsViewPage1.GetNextCursor(),
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for cross-endpoint cursor, got %v", err)
	}
	roleCatalog, err := cli.ListAvailablePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListAvailablePermissionsRequest{
		ResourceType: "role",
	})
	if err != nil || len(roleCatalog.GetResourceTypes()) != 1 {
		t.Fatalf("expected manageable role in ListAvailablePermissions, got %+v err=%v", roleCatalog, err)
	}
	for _, perm := range roleCatalog.GetResourceTypes()[0].GetPermissionTypes() {
		if perm == "assignee" {
			t.Fatal("role#assignee must not be exposed in ListAvailablePermissions")
		}
	}
	rolePermsExact, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId:         roleID,
		ResourceType:   "generic-asset",
		PermissionType: "can_view",
		Exact:          true,
	})
	if err != nil || len(rolePermsExact.GetPermissions()) != 1 || rolePermsExact.GetPermissions()[0].GetPermissionType() != "can_view" {
		t.Fatalf("expected only exact can_view, got %+v err=%v", rolePermsExact, err)
	}

	// RevokeRolePermissions removes the can_edit grant from OpenFGA and the projection.
	if _, err := cli.RevokeRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RevokeRolePermissionsRequest{
		RoleId: roleID,
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_edit"},
		},
	}); err != nil {
		t.Fatalf("RevokeRolePermissions: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process role revoke: %v", err)
	}
	rolePermsAfterRevoke, err := cli.ListRolePermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRolePermissionsRequest{
		RoleId:         roleID,
		PermissionType: "can_edit",
	})
	if err != nil || len(rolePermsAfterRevoke.GetPermissions()) != 0 {
		t.Fatalf("expected revoked role grant to be absent, got %+v err=%v", rolePermsAfterRevoke, err)
	}

	// ListGroupPermissions (member allowed, non-member denied) and cross-user ListUserPermissions.
	grpPermEnv, err := proto.Marshal(&messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "tenant-service",
		MessageId:      "msg-group-direct",
		IdempotencyKey: "acme:group-direct",
		Tenant:         new("acme"),
		Operations: []*messagesv1.PermissionOperation{{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
			Subject:  "group:" + groupOps + "#member",
			Relation: "can_view",
			Object:   "tenant:acme",
		}},
	})
	if err != nil {
		t.Fatalf("marshal group direct envelope: %v", err)
	}
	if _, err := workRepo.InsertReturningID(ctx, permissions.WorkRow{
		Service: "tenant-service", MessageID: "msg-group-direct", IdempotencyKey: "acme:group-direct",
		Version: "1", IngestionTime: time.Now().UTC(), Payload: grpPermEnv, Partition: -1, Offset: -1,
	}); err != nil {
		t.Fatalf("insert group direct work row: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process group direct work row: %v", err)
	}
	grpPerms, err := cli.ListGroupPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-member")), &messagesv1.ListGroupPermissionsRequest{
		GroupId: groupOps,
	})
	if err != nil || len(grpPerms.GetPermissions()) != 1 || grpPerms.GetPermissions()[0].GetResourceId() != "acme" {
		t.Fatalf("expected direct group permission on tenant:acme, got %+v err=%v", grpPerms, err)
	}
	if _, err := cli.ListGroupPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListGroupPermissionsRequest{
		GroupId: groupOps,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-member ListGroupPermissions, got %v", err)
	}
	if _, err := cli.ListUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserPermissionsRequest{
		UserId: "u-alice",
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for non-admin cross-user ListUserPermissions, got %v", err)
	}
	if _, err := cli.ListUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListUserPermissionsRequest{
		UserId: "u-bob",
	}); err != nil {
		t.Fatalf("expected admin cross-user ListUserPermissions to succeed, got %v", err)
	}

	// Global scope (tenant="") via role:admin succeeds end-to-end.
	globalRoleID := "00000000-0000-7000-8000-0000000000c1"
	globalUp, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-global-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: globalRoleID,
		Name:   "global-readers",
	})
	if err != nil || globalUp.GetRole().GetTenant() != "" {
		t.Fatalf("expected global UpsertRole to succeed, got %+v err=%v", globalUp, err)
	}
	if _, err := cli.DeleteRole(metadata.NewOutgoingContext(ctx, bearer("tok-global-admin")), &messagesv1.DeleteRoleRequest{
		RoleId: globalRoleID,
	}); err != nil {
		t.Fatalf("global DeleteRole: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process global role cleanup: %v", err)
	}
	// Positive OpenFGA controls before deletion prove cleanup actually deletes them.
	for _, tc := range []struct {
		name, user, rel, obj string
	}{
		{"user assignment", "user:u-bob", "assignee", "role:" + roleID},
		{"group assignment", "group:" + groupOps + "#member", "assignee", "role:" + roleID},
		{"role grant", "role:" + roleID + "#assignee", "can_view", "generic-asset:doc-1"},
	} {
		resp, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
			User:     tc.user,
			Relation: tc.rel,
			Object:   tc.obj,
		}).Execute()
		if err != nil {
			t.Fatalf("pre-cleanup check %s: %v", tc.name, err)
		}
		if !resp.GetAllowed() {
			t.Fatalf("expected %s to be allowed in OpenFGA before cleanup", tc.name)
		}
	}
	countRoleRows := func() (ur, gr, at int) {
		t.Helper()
		if err := pgPool.QueryRow(ctx, `SELECT count(*) FROM user_roles WHERE role_id = $1`, roleID).Scan(&ur); err != nil {
			t.Fatalf("count user_roles: %v", err)
		}
		if err := pgPool.QueryRow(ctx, `SELECT count(*) FROM group_roles WHERE role_id = $1`, roleID).Scan(&gr); err != nil {
			t.Fatalf("count group_roles: %v", err)
		}
		if err := pgPool.QueryRow(ctx, `SELECT count(*) FROM authorization_tuples WHERE object = $1 OR subject LIKE $2`, "role:"+roleID, "role:"+roleID+"%").Scan(&at); err != nil {
			t.Fatalf("count authorization_tuples: %v", err)
		}
		return ur, gr, at
	}
	if ur, gr, at := countRoleRows(); ur == 0 || gr == 0 || at == 0 {
		t.Fatalf("expected non-zero projection rows before DeleteRole, got user_roles=%d group_roles=%d tuples=%d", ur, gr, at)
	}

	// ── Soft-delete role: cleanup enqueued ────────────────────────────────
	delResp, err := cli.DeleteRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.DeleteRoleRequest{
		RoleId: roleID,
	})
	if err != nil {
		t.Fatalf("DeleteRole: %v", err)
	}
	if delResp.GetOperationId() == "" {
		t.Fatalf("expected cleanup operation id, got %+v", delResp)
	}

	// Role now soft-deleted: GetRole returns NotFound.
	if _, err := cli.GetRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GetRoleRequest{RoleId: roleID}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound after soft-delete, got %v", err)
	}

	// The cleanup row removes user/group assignments and role grants from OpenFGA and mirrors.
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process role cleanup: %v", err)
	}
	delOp, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GetOperationRequest{
		OperationId: delResp.GetOperationId(),
	})
	if err != nil {
		t.Fatalf("GetOperation for cleanup: %v", err)
	}
	if delOp.GetStatus() != "completed" || delOp.GetError() != "" {
		t.Fatalf("expected completed cleanup without error, got %+v", delOp)
	}
	for _, tc := range []struct {
		name, user, rel, obj string
	}{
		{"user assignment", "user:u-bob", "assignee", "role:" + roleID},
		{"group assignment", "group:" + groupOps + "#member", "assignee", "role:" + roleID},
		{"role grant", "role:" + roleID + "#assignee", "can_view", "generic-asset:doc-1"},
	} {
		resp, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
			User:     tc.user,
			Relation: tc.rel,
			Object:   tc.obj,
		}).Execute()
		if err != nil {
			t.Fatalf("post-cleanup check %s: %v", tc.name, err)
		}
		if resp.GetAllowed() {
			t.Fatalf("expected %s tuple to be deleted from OpenFGA", tc.name)
		}
	}
	rolesResp, err = cli.ListUserRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListUserRolesRequest{
		UserId: "u-bob",
	})
	if err != nil {
		t.Fatalf("ListUserRoles after cleanup: %v", err)
	}
	if len(rolesResp.GetRoles()) != 0 {
		t.Fatalf("expected role links to be removed, got %+v", rolesResp.GetRoles())
	}
	groupRolesResp, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-member")), &messagesv1.ListGroupRolesRequest{
		GroupId: groupOps,
	})
	if err != nil {
		t.Fatalf("ListGroupRoles after cleanup: %v", err)
	}
	if len(groupRolesResp.GetRoles()) != 0 {
		t.Fatalf("expected group role links to be removed, got %+v", groupRolesResp.GetRoles())
	}
	if ur, gr, at := countRoleRows(); ur != 0 || gr != 0 || at != 0 {
		t.Fatalf("expected 0 projection rows after cleanup, got user_roles=%d group_roles=%d tuples=%d", ur, gr, at)
	}

	// Late queued write for the soft-deleted role is converted to a compensating delete.
	lateEnv := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "authorization-service",
		MessageId:      "msg-late-deleted-role",
		IdempotencyKey: "acme:late-deleted-role",
		Tenant:         new("acme"),
		Operations: []*messagesv1.PermissionOperation{{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
			Subject:  "user:u-bob",
			Relation: "assignee",
			Object:   "role:" + roleID,
		}},
	}
	latePayload, err := proto.Marshal(lateEnv)
	if err != nil {
		t.Fatalf("marshal late envelope: %v", err)
	}
	if _, err := workRepo.InsertReturningID(ctx, permissions.WorkRow{
		Service:        "authorization-service",
		MessageID:      lateEnv.GetMessageId(),
		IdempotencyKey: lateEnv.GetIdempotencyKey(),
		Version:        "1",
		IngestionTime:  time.Now().UTC(),
		Payload:        latePayload,
		Partition:      -1,
		Offset:         -1,
	}); err != nil {
		t.Fatalf("insert late work row: %v", err)
	}
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process late write compensation: %v", err)
	}
	lateCheck, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
		User:     "user:u-bob",
		Relation: "assignee",
		Object:   "role:" + roleID,
	}).Execute()
	if err != nil {
		t.Fatalf("check late write compensation: %v", err)
	}
	if lateCheck.GetAllowed() {
		t.Fatal("late write must not resurrect access for a soft-deleted role")
	}

	// Deleted roles cannot be used for new assignments or removals.
	if _, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: roleID,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for deleted role assignment, got %v", err)
	}
	if _, err := cli.ListRoleUsers(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListRoleUsersRequest{
		RoleId: roleID,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for deleted role assignees, got %v", err)
	}
	if _, err := cli.ListRoleGroups(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListRoleGroupsRequest{
		RoleId: roleID,
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for deleted role group assignees, got %v", err)
	}
	if _, err := cli.RemoveUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RemoveRoleAssignmentRequest{
		UserId: "u-bob",
		RoleId: roleID,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for deleted role, got %v", err)
	}
	if _, err := cli.RemoveGroupRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RemoveGroupRoleAssignmentRequest{
		GroupId: groupOps,
		RoleId:  roleID,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for deleted role RemoveGroupRole, got %v", err)
	}
	if _, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: "not-a-uuid",
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for malformed role id, got %v", err)
	}
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "*",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for wildcard user id, got %v", err)
	}

	// ── Role-types catalog & system-role protection ──────────────────────
	// Seed a federated service and role_type_mappings to verify filtering on real PostgreSQL.
	const catalogSvcID = "00000000-0000-7000-8000-0000000000d1"
	if _, err := pgClient.Exec(ctx, `
		INSERT INTO federated_service (id, slug, description, tenant)
		VALUES ($1, 'catalog-svc', 'Catalog test service', 'acme')
		ON CONFLICT (slug) DO NOTHING
	`, catalogSvcID); err != nil {
		t.Fatalf("seed federated_service for role-types catalog: %v", err)
	}
	if _, err := pgClient.Exec(ctx, `
		INSERT INTO role_type_mappings (id, service_id, revision, object_resource_type, role_type_id, relation)
		SELECT '00000000-0000-7000-8000-0000000000d2', $1, '1.0', 'generic-asset', rt.id, 'can_delete'
		FROM role_types rt WHERE rt.slug = 'admin'
		ON CONFLICT DO NOTHING
	`, catalogSvcID); err != nil {
		t.Fatalf("seed role_type_mappings for role-types catalog: %v", err)
	}

	allRT, err := cli.ListRoleTypes(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRoleTypesRequest{})
	if err != nil {
		t.Fatalf("ListRoleTypes (unfiltered): %v", err)
	}
	if len(allRT.GetRoleTypes()) < 3 {
		t.Fatalf("expected at least 3 built-in role types, got %d", len(allRT.GetRoleTypes()))
	}

	filteredBySvc, err := cli.ListRoleTypes(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRoleTypesRequest{
		Service: "catalog-svc",
	})
	if err != nil {
		t.Fatalf("ListRoleTypes (service filter): %v", err)
	}
	if len(filteredBySvc.GetRoleTypes()) != 1 || filteredBySvc.GetRoleTypes()[0].GetSlug() != "admin" {
		t.Fatalf("unexpected service-filtered role types: %+v", filteredBySvc.GetRoleTypes())
	}

	filteredByType, err := cli.ListRoleTypes(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListRoleTypesRequest{
		ResourceType: "generic-asset",
	})
	if err != nil {
		t.Fatalf("ListRoleTypes (resource_type filter): %v", err)
	}
	if len(filteredByType.GetRoleTypes()) != 1 || len(filteredByType.GetRoleTypes()[0].GetRules()) != 1 {
		t.Fatalf("unexpected resource_type-filtered role types: %+v", filteredByType.GetRoleTypes())
	}

	gotAdminRT, err := cli.GetRoleType(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GetRoleTypeRequest{
		Slug: "admin",
	})
	if err != nil {
		t.Fatalf("GetRoleType(admin): %v", err)
	}
	if !gotAdminRT.GetRoleType().GetIsBuiltin() || len(gotAdminRT.GetRoleType().GetRules()) == 0 {
		t.Fatalf("unexpected GetRoleType(admin): %+v", gotAdminRT.GetRoleType())
	}

	if _, err := cli.GetRoleType(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GetRoleTypeRequest{
		Slug: "does-not-exist",
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for missing role type, got %v", err)
	}

	// Custom roles cannot claim reserved built-in system role names.
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: "00000000-0000-7000-8000-0000000000d9",
		Name:   "admin",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition for custom role using reserved name, got %v", err)
	}

	// Provisioned system roles (created by worker CREATED processing) are exposed by ListRoles
	// with is_system=true and cannot be renamed or deleted.
	if err := mgmtRepo.EnsureSystemRoles(ctx, "acme"); err != nil {
		t.Fatalf("EnsureSystemRoles acme: %v", err)
	}
	listedRoles, err := cli.ListRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListRolesRequest{})
	if err != nil {
		t.Fatalf("ListRoles for system roles: %v", err)
	}
	var sysAdminID string
	for _, r := range listedRoles.GetRoles() {
		if r.GetIsSystem() && r.GetName() == "admin" {
			sysAdminID = r.GetRoleId()
			break
		}
	}
	if sysAdminID == "" {
		t.Fatal("expected ListRoles to expose provisioned built-in system admin role")
	}
	if _, err := cli.UpsertRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.UpsertRoleRequest{
		RoleId: sysAdminID,
		Name:   "renamed-admin",
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition renaming system role, got %v", err)
	}
	if _, err := cli.DeleteRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.DeleteRoleRequest{
		RoleId: sysAdminID,
	}); status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("expected FailedPrecondition deleting system role, got %v", err)
	}

	// Verify management and worker metrics were recorded.
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	recorded := map[string]bool{}
	for _, f := range families {
		recorded[f.GetName()] = true
	}
	for _, name := range []string{
		"authz_management_operations_total",
		"authz_management_operation_duration_seconds",
		"authz_management_payload_inspection_duration_seconds",
		"authz_worker_cleanup_batches_total",
		"authz_worker_compensating_deletes_total",
	} {
		if !recorded[name] {
			t.Errorf("expected Prometheus metric %q to be recorded", name)
		}
	}
}

// fgaChecker adapts the OpenFGA SDK client to the management openfgaChecker
// surface (BatchCheck fluent request).
type fgaChecker struct {
	client *fgaclient.OpenFgaClient
}

func (f *fgaChecker) BatchCheck(ctx context.Context) fgaclient.SdkClientBatchCheckRequestInterface {
	return f.client.BatchCheck(ctx)
}

// Silence unused import warning for the openfga root package alias.
var _ = openfga.PtrString
