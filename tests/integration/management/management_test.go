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

	messagesv1 "github.com/canonical/authorization-service/api/v1"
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
// role:admin, plus a generic-asset resource with can_grant.
const testModel = `
model
  schema 1.1

type user

type group
  relations
    define member: [user]

type role
  relations
    define assignee: [user, group#member]

type tenant
  relations
    define can_delete: [user, group#member, role#assignee]
    define can_edit: [user, group#member, role#assignee] or can_delete
    define can_view: [user, group#member, role#assignee] or can_edit
    define can_grant: can_delete

type generic-asset
  relations
    define viewer: [user, role#assignee] or editor
    define editor: [user, role#assignee]
    define can_grant: editor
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
	pgClient, _ := suite.NewTestPostgres(t, pgDSN, pgCfg)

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

	// Seed OpenFGA: a tenant admin group assigned role:admin equivalent via
	// tenant:acme can_delete (can_grant), and a direct asset grant.
	// group:g-admins#member can_delete tenant:acme  (grants can_grant via concentric)
	if _, err := fga.Write(ctx).Body(fgaclient.ClientWriteRequest{
		Writes: []fgaclient.ClientTupleKey{
			{User: "group:g-admins#member", Relation: "can_delete", Object: "tenant:acme"},
			{User: "user:u-admin", Relation: "editor", Object: "generic-asset:doc-1"},
			{User: "user:u-bob", Relation: "can_view", Object: "tenant:acme"},
		},
	}).Execute(); err != nil {
		t.Fatalf("seed openfga tuples: %v", err)
	}

	insp, err := permissions.NewModelInspector(parsed)
	if err != nil {
		t.Fatalf("build inspector: %v", err)
	}
	mgmtRepo := repository.NewPostgresManagementRepository(pgClient, nil)
	workRepo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)

	verifier := &stubVerifier{tokens: map[string]map[string]any{
		"tok-group-admin":  {"sub": "u-alice", "tenant_id": "acme", "groups": []any{"g-admins"}},
		"tok-plain":        {"sub": "u-bob", "tenant_id": "acme"},
		"tok-no-tenant":    {"sub": "u-carol"},
		"tok-other-tenant": {"sub": "u-dave", "tenant_id": "other"},
	}}

	svc := mgmt.NewService(
		mgmt.NewOIDCVerifierAdapter(func(ctx context.Context, token string) (mgmt.TokenClaimsCarrier, error) {
			return verifier.Verify(ctx, token)
		}),
		&fgaChecker{client: fga},
		mgmtRepo,
		workRepo,
		insp,
		nil,
		suite.TestLogger,
	)

	processor := worker.NewProcessor(
		workRepo,
		worker.NewOpenFGAApplier(fga, modelID),
		listen.NewDecoder(),
		5,
		nil,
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

	// Serve gRPC on an in-process listener.
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	grpcServer := grpc.NewServer()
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
	var sawGenericAsset bool
	for _, rt := range catResp.GetResourceTypes() {
		if rt.GetResourceType() == "generic-asset" {
			sawGenericAsset = true
			for _, p := range rt.GetPermissionTypes() {
				if p == "can_grant" {
					t.Fatalf("can_grant must be excluded from assignable catalog")
				}
			}
		}
	}
	if !sawGenericAsset {
		t.Fatalf("expected generic-asset in permission catalog")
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

	// ── User role assignment (group-backed admin) ─────────────────────────
	assignResp, err := cli.AssignUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.AssignUserRoleRequest{
		UserId: "u-bob",
		RoleId: roleID,
	})
	if err != nil {
		t.Fatalf("AssignUserRole: %v", err)
	}
	if assignResp.GetOperationId() == "" || assignResp.GetStatus() != "received" {
		t.Fatalf("expected 202-style operation, got %+v", assignResp)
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

	// A caller whose token tenant differs cannot read the operation even when it
	// names the operation's tenant explicitly.
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-other-tenant")), &messagesv1.GetOperationRequest{
		Tenant:      new("acme"),
		OperationId: assignResp.GetOperationId(),
	}); status.Code(err) != codes.NotFound {
		t.Fatalf("expected NotFound for explicit cross-tenant read, got %v", err)
	}
	if _, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-other-tenant")), &messagesv1.GetOperationRequest{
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
	// u-alice is a contextual member of g-admins.
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.ListGroupRolesRequest{
		GroupId: "g-admins",
	}); err != nil {
		t.Fatalf("ListGroupRoles by member: %v", err)
	}
	// u-bob is not a member of g-admins and not an admin → denied.
	if _, err := cli.ListGroupRoles(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.ListGroupRolesRequest{
		GroupId: "g-admins",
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

	// ── Payload inspection denial (no can_grant on target) ────────────────
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-plain")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "viewer"},
		},
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied when caller lacks can_grant, got %v", err)
	}

	// ── Invalid payload (non-assignable permission type) → InvalidArgument ──
	if _, err := cli.GrantUserPermissions(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GrantUserPermissionsRequest{
		UserId: "u-bob",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_grant"},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for computed-only permission_type, got %v", err)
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

	// The cleanup row removes the assignment from OpenFGA and the mirror.
	if err := processor.ProcessRow(ctx, claimOne()); err != nil {
		t.Fatalf("process role cleanup: %v", err)
	}
	delOp, err := cli.GetOperation(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.GetOperationRequest{
		OperationId: delResp.GetOperationId(),
	})
	if err != nil {
		t.Fatalf("GetOperation for cleanup: %v", err)
	}
	if delOp.GetStatus() != "completed" {
		t.Fatalf("expected completed cleanup, got %q", delOp.GetStatus())
	}
	checkResp, err := fga.Check(ctx).Body(fgaclient.ClientCheckRequest{
		User:     "user:u-bob",
		Relation: "assignee",
		Object:   "role:" + roleID,
	}).Execute()
	if err != nil {
		t.Fatalf("check assignment after cleanup: %v", err)
	}
	if checkResp.GetAllowed() {
		t.Fatal("expected role assignment tuple to be deleted from OpenFGA")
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

	// Deleted roles cannot be used for new assignments or removals.
	if _, err := cli.RemoveUserRole(metadata.NewOutgoingContext(ctx, bearer("tok-group-admin")), &messagesv1.RemoveRoleAssignmentRequest{
		UserId: "u-bob",
		RoleId: roleID,
	}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("expected PermissionDenied for deleted role, got %v", err)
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
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "viewer"},
		},
	}); status.Code(err) != codes.InvalidArgument {
		t.Fatalf("expected InvalidArgument for wildcard user id, got %v", err)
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
