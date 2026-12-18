// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

// recordingBatchCheck records every BatchCheck call and lets tests decide allow/deny per check.
type recordingBatchCheck struct {
	allowFn func(item client.ClientBatchCheckItem) bool
	checks  []client.ClientBatchCheckItem
	body    client.ClientBatchCheckRequest
}

func (r *recordingBatchCheck) Body(b client.ClientBatchCheckRequest) client.SdkClientBatchCheckRequestInterface {
	r.body = b
	r.checks = append(r.checks, b.Checks...)
	return r
}
func (r *recordingBatchCheck) Options(client.BatchCheckOptions) client.SdkClientBatchCheckRequestInterface {
	return r
}
func (r *recordingBatchCheck) Execute() (*openfga.BatchCheckResponse, error) {
	results := make(map[string]openfga.BatchCheckSingleResult, len(r.body.Checks))
	for _, item := range r.body.Checks {
		allowed := true
		if r.allowFn != nil {
			allowed = r.allowFn(item)
		}
		results[item.CorrelationId] = openfga.BatchCheckSingleResult{Allowed: new(allowed)}
	}
	return &openfga.BatchCheckResponse{Result: &results}, nil
}
func (r *recordingBatchCheck) GetContext() context.Context              { return context.Background() }
func (r *recordingBatchCheck) GetBody() *client.ClientBatchCheckRequest { return &r.body }
func (r *recordingBatchCheck) GetOptions() *client.BatchCheckOptions    { return nil }

type recordingOpenFGA struct {
	req *recordingBatchCheck
}

func (r *recordingOpenFGA) BatchCheck(context.Context) client.SdkClientBatchCheckRequestInterface {
	return r.req
}

type handlerMgmtRepo struct {
	mgmtRepo
	roleUsers          map[string][]string
	roleUsersNext      int64
	roleGroups         map[string][]string
	roleGroupsNext     int64
	roleGroupsErr      error
	lastPermFilter     repository.PermissionFilter
	getRoleCalls       int
	upsertWrittenFalse bool
	upsertErr          error
}

func (m *handlerMgmtRepo) UpsertRole(ctx context.Context, r *permissions.Role) (bool, error) {
	if m.upsertErr != nil {
		return false, m.upsertErr
	}
	if m.upsertWrittenFalse {
		return false, nil
	}
	return m.mgmtRepo.UpsertRole(ctx, r)
}
func (m *handlerMgmtRepo) GetRole(ctx context.Context, tenant, id string) (*permissions.Role, error) {
	m.getRoleCalls++
	return m.mgmtRepo.GetRole(ctx, tenant, id)
}

func (m *handlerMgmtRepo) ListRoleUsers(_ context.Context, tenant, roleID string, _ int64, _ int) ([]string, int64, error) {
	return m.roleUsers[tenant+":"+roleID], m.roleUsersNext, nil
}

func (m *handlerMgmtRepo) ListRoleGroups(_ context.Context, tenant, roleID string, _ int64, _ int) ([]string, int64, error) {
	if m.roleGroupsErr != nil {
		return nil, 0, m.roleGroupsErr
	}
	return m.roleGroups[tenant+":"+roleID], m.roleGroupsNext, nil
}

func (m *handlerMgmtRepo) ListUserPermissions(_ context.Context, _, _ string, f repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	m.lastPermFilter = f
	return nil, 0, nil
}

type handlerWorkRepo struct {
	workRepo
	byID map[string]*permissions.OperationRecord
}

func (w *handlerWorkRepo) GetByID(_ context.Context, id string) (*permissions.OperationRecord, error) {
	return w.byID[id], nil
}

func incomingBearer(token string, extra ...string) context.Context {
	pairs := append([]string{"authorization", "Bearer " + token}, extra...)
	return metadata.NewIncomingContext(context.Background(), metadata.Pairs(pairs...))
}

func buildHandlerTestInspector(t *testing.T) *permissions.ModelInspector {
	t.Helper()
	parsed, err := transformer.TransformDSLToProto(`
model
  schema 1.1

type user

type role
  relations
    define assignee: [user, group#member]

type group
  relations
    define member: [user]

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
`)
	require.NoError(t, err)
	insp, err := permissions.NewModelInspector(parsed)
	require.NoError(t, err)
	return insp
}

func newHandlerTestServer(t *testing.T, claims map[string]any, allowFn func(client.ClientBatchCheckItem) bool) (*GRPCServer, *handlerMgmtRepo, *handlerWorkRepo, *recordingBatchCheck) {
	t.Helper()
	insp := buildHandlerTestInspector(t)
	mr := &handlerMgmtRepo{
		mgmtRepo:  mgmtRepo{roles: map[string]*permissions.Role{}},
		roleUsers: map[string][]string{},
	}
	wr := &handlerWorkRepo{
		byID: map[string]*permissions.OperationRecord{},
	}
	fgaReq := &recordingBatchCheck{allowFn: allowFn}
	svc := NewService(
		&fakeVerifier{claims: claims},
		&recordingOpenFGA{req: fgaReq},
		mr,
		wr,
		insp,
		noopRecorder{},
		slog.Default(),
	)
	return NewGRPCServer(svc), mr, wr, fgaReq
}

func TestGRPCServer_RevocationDoesNotRequireTenantMembership(t *testing.T) {
	roleID := "00000000-0000-7000-8000-0000000000a1"
	srv, mr, _, fgaReq := newHandlerTestServer(t, map[string]any{
		"sub":       "u-admin",
		"tenant_id": "t1",
	}, func(item client.ClientBatchCheckItem) bool {
		// Target user u-offboarded has lost tenant membership; caller u-admin holds can_edit on asset.
		if item.User == "user:u-offboarded" && item.Relation == "can_view" && item.Object == "tenant:t1" {
			return false
		}
		return true
	})
	mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}

	// RevokeUserPermissions must succeed even though u-offboarded lacks tenant can_view.
	resp, err := srv.RevokeUserPermissions(incomingBearer("tok"), &messagesv1.RevokeUserPermissionsRequest{
		UserId: "u-offboarded",
		Items: []*messagesv1.PermissionItem{
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
		},
	})
	require.NoError(t, err)
	assert.NotEmpty(t, resp.GetOperationId())

	// RemoveUserRole must also succeed for an offboarded user.
	rmResp, err := srv.RemoveUserRole(incomingBearer("tok"), &messagesv1.RemoveRoleAssignmentRequest{
		UserId: "u-offboarded",
		RoleId: roleID,
	})
	require.NoError(t, err)
	assert.NotEmpty(t, rmResp.GetOperationId())

	for _, chk := range fgaReq.checks {
		if chk.User == "user:u-offboarded" && chk.Relation == "can_view" && chk.Object == "tenant:t1" {
			t.Fatalf("unexpected tenant membership check on revocation: %+v", chk)
		}
	}
}

func TestGRPCServer_ListRolePermissions_AuthorizesBeforeLookup(t *testing.T) {
	roleID := "00000000-0000-7000-8000-0000000000a1"
	otherTenant := "t2"

	// Unauthorized caller targeting another tenant must get PermissionDenied without role lookup.
	srv, mr, _, _ := newHandlerTestServer(t, map[string]any{
		"sub":       "u-plain",
		"tenant_id": "t1",
	}, func(item client.ClientBatchCheckItem) bool {
		return item.Relation == "can_view" && item.Object == "tenant:t1"
	})

	_, err := srv.ListRolePermissions(incomingBearer("tok"), &messagesv1.ListRolePermissionsRequest{
		Tenant: &otherTenant,
		RoleId: roleID,
	})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, 0, mr.getRoleCalls, "role lookup must not run before authorization")

	// Authorized tenant reader (holding can_view on tenant:t1, even without admin)
	// can read active role permissions.
	mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}
	_, err = srv.ListRolePermissions(incomingBearer("tok"), &messagesv1.ListRolePermissionsRequest{
		RoleId: roleID,
	})
	require.NoError(t, err)
}

func TestGRPCServer_ListRoleUsers(t *testing.T) {
	roleID := "00000000-0000-7000-8000-0000000000a1"
	srv, mr, _, _ := newHandlerTestServer(t, map[string]any{
		"sub":       "u-reader",
		"tenant_id": "t1",
	}, func(item client.ClientBatchCheckItem) bool {
		return item.Relation == "can_view" && item.Object == "tenant:t1"
	})

	t.Run("missing or deleted role returns NotFound", func(t *testing.T) {
		_, err := srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{RoleId: roleID})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("active role returns paginated assignees", func(t *testing.T) {
		mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}
		mr.roleUsers["t1:"+roleID] = []string{"u-1", "u-2"}
		mr.roleUsersNext = 42

		resp, err := srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{
			RoleId:   roleID,
			PageSize: 2,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"u-1", "u-2"}, resp.GetUserIds())
		assert.Equal(t, encodeCursor(cursorScopeRoleUsers, 42), resp.GetNextCursor())
	})

	t.Run("rejects raw integer and cross-endpoint cursor", func(t *testing.T) {
		_, err := srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{
			RoleId: roleID,
			After:  "42",
		})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{
			RoleId: roleID,
			After:  encodeCursor(cursorScopeRoles, 42),
		})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("rejects oversized page_size", func(t *testing.T) {
		_, err := srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{
			RoleId:   roleID,
			PageSize: 101,
		})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("denies cross-tenant reader without can_view", func(t *testing.T) {
		other := "t2"
		_, err := srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{
			Tenant: &other,
			RoleId: roleID,
		})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})
}

func TestGRPCServer_GrantUserPermissions_BaselineAndAttenuation(t *testing.T) {
	t.Run("viewer without can_edit cannot grant or revoke can_view", func(t *testing.T) {
		srv, _, _, fgaReq := newHandlerTestServer(t, map[string]any{
			"sub":       "u-viewer",
			"tenant_id": "t1",
		}, func(item client.ClientBatchCheckItem) bool {
			if item.User == "user:u-viewer" && item.Relation == "can_edit" {
				return false
			}
			return true
		})
		_, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
			UserId: "u-target",
			Items: []*messagesv1.PermissionItem{
				{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
			},
		})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		var sawCanEditCheck bool
		for _, chk := range fgaReq.checks {
			if chk.User == "user:u-viewer" && chk.Relation == "can_edit" && chk.Object == "generic-asset:doc-1" {
				sawCanEditCheck = true
			}
		}
		assert.True(t, sawCanEditCheck, "must check can_edit floor when granting can_view")
	})

	t.Run("editor grants can_view and can_edit but cannot escalate to can_delete", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{
			"sub":       "u-editor",
			"tenant_id": "t1",
		}, func(item client.ClientBatchCheckItem) bool {
			if item.User == "user:u-editor" && item.Relation == "can_delete" {
				return false
			}
			return true
		})

		for _, perm := range []string{"can_view", "can_edit"} {
			resp, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
				UserId: "u-target",
				Items: []*messagesv1.PermissionItem{
					{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: perm},
				},
			})
			require.NoError(t, err)
			assert.NotEmpty(t, resp.GetOperationId())
		}

		_, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
			UserId: "u-target",
			Items: []*messagesv1.PermissionItem{
				{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_delete"},
			},
		})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("rejects core primitives and accepts temporary */group", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{
			"sub":       "u-caller",
			"tenant_id": "t1",
		}, func(client.ClientBatchCheckItem) bool { return true })

		for _, rt := range []string{"role", "group", "service"} {
			_, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
				UserId: "u-target",
				Items: []*messagesv1.PermissionItem{
					{ResourceType: rt, ResourceId: "id-1", PermissionType: "member"},
				},
			})
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		}

		resp, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
			UserId: "u-target",
			Items: []*messagesv1.PermissionItem{
				{ResourceType: "support/group", ResourceId: "g-1", PermissionType: "member"},
			},
		})
		require.NoError(t, err)
		assert.NotEmpty(t, resp.GetOperationId())
	})
}

func TestGRPCServer_ListPermissions_CrossTypeExpansion(t *testing.T) {
	srv, mr, _, _ := newHandlerTestServer(t, map[string]any{
		"sub":       "u-self",
		"tenant_id": "t1",
	}, func(client.ClientBatchCheckItem) bool { return true })

	_, err := srv.ListUserPermissions(incomingBearer("tok"), &messagesv1.ListUserPermissionsRequest{
		UserId:         "u-self",
		PermissionType: "can_edit",
	})
	require.NoError(t, err)
	assert.Empty(t, mr.lastPermFilter.Relations)
	assert.Equal(t, []permissions.TypeRelations{
		{ResourceType: "generic-asset", Relations: []string{"can_delete", "can_edit"}},
		{ResourceType: "tenant", Relations: []string{"can_delete", "can_edit"}},
	}, mr.lastPermFilter.TypeRelations)
}
func TestGRPCServer_GetOperation_ErrorOnlyWhenFailed(t *testing.T) {
	opID := "00000000-0000-7000-8000-0000000000b1"
	srv, _, wr, _ := newHandlerTestServer(t, map[string]any{
		"sub":       "u-reader",
		"tenant_id": "t1",
	}, func(client.ClientBatchCheckItem) bool { return true })

	now := time.Now().UTC()
	staleCode := "openfga_write_failed"
	staleMsg := "transient timeout"

	// Completed operation with stale error columns must not expose error.
	wr.byID[opID] = &permissions.OperationRecord{
		ID:            opID,
		Service:       managementServiceSlug,
		Status:        permissions.StatusProcessed,
		Tenant:        "t1",
		CreatedAt:     now,
		UpdatedAt:     now,
		LastErrorCode: &staleCode,
		LastError:     &staleMsg,
	}
	resp, err := srv.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
	require.NoError(t, err)
	assert.Equal(t, "completed", resp.GetStatus())
	assert.Empty(t, resp.GetError())

	// Retrying (received) operation must also not expose error.
	wr.byID[opID].Status = permissions.StatusReceived
	resp, err = srv.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
	require.NoError(t, err)
	assert.Equal(t, "received", resp.GetStatus())
	assert.Empty(t, resp.GetError())

	// Failed operation exposes error code.
	wr.byID[opID].Status = permissions.StatusFailed
	resp, err = srv.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
	require.NoError(t, err)
	assert.Equal(t, "failed", resp.GetStatus())
	assert.Equal(t, staleCode, resp.GetError())
}

func TestEnqueue_IdempotencyScopedByCallerAndRPC(t *testing.T) {
	svc, wr := newTestService(t, map[string]any{"sub": "u1"}, true)
	ops := []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  "user:u2",
		Relation: "assignee",
		Object:   "role:00000000-0000-7000-8000-0000000000a1",
	}}
	req := &messagesv1.AssignUserRoleRequest{UserId: "u2", RoleId: "00000000-0000-7000-8000-0000000000a1"}

	_, err := svc.enqueue(context.Background(), &caller{sub: "u1"}, "t1", "assign_user_role", ops, "shared-key", req)
	require.NoError(t, err)
	// Same client key from a second caller uses a distinct namespaced key.
	_, err = svc.enqueue(context.Background(), &caller{sub: "u2"}, "t1", "assign_user_role", ops, "shared-key", req)
	require.NoError(t, err)
	// Same client key on a different RPC uses a distinct namespaced key.
	_, err = svc.enqueue(context.Background(), &caller{sub: "u1"}, "t1", "remove_user_role", ops, "shared-key", req)
	require.NoError(t, err)

	require.Len(t, wr.inserted, 3)
	assert.Equal(t, "t1:u1:assign_user_role:shared-key", wr.inserted[0].IdempotencyKey)
	assert.Equal(t, "t1:u2:assign_user_role:shared-key", wr.inserted[1].IdempotencyKey)
	assert.Equal(t, "t1:u1:remove_user_role:shared-key", wr.inserted[2].IdempotencyKey)
}

func TestGRPCServer_ReviewSecurityFixes(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	const opID = "00000000-0000-7000-8000-0000000000b2"

	t.Run("same-token-tenant read requires OpenFGA can_view", func(t *testing.T) {
		srv, mr, _, _ := newHandlerTestServer(t, map[string]any{
			"sub":       "u-revoked",
			"tenant_id": "t1",
		}, func(client.ClientBatchCheckItem) bool { return false })
		mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}

		_, err := srv.ListRoles(incomingBearer("tok"), &messagesv1.ListRolesRequest{})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.ListRoleUsers(incomingBearer("tok"), &messagesv1.ListRoleUsersRequest{RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("operation creator polls own operation without tenant read, and OpenFGA outage is not 404", func(t *testing.T) {
		insp := buildHandlerTestInspector(t)
		mr := &handlerMgmtRepo{mgmtRepo: mgmtRepo{roles: map[string]*permissions.Role{}}, roleUsers: map[string][]string{}}
		wr := &handlerWorkRepo{byID: map[string]*permissions.OperationRecord{
			opID: {
				ID:             opID,
				Service:        managementServiceSlug,
				IdempotencyKey: "t1:u-creator:grant_user_permissions:k1",
				Status:         permissions.StatusReceived,
				Tenant:         "t1",
			},
		}}

		// Creator succeeds even when OpenFGA denies tenant can_view.
		denyAll := &recordingBatchCheck{allowFn: func(client.ClientBatchCheckItem) bool { return false }}
		srvCreator := NewGRPCServer(NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u-creator", "tenant_id": "t1"}},
			&recordingOpenFGA{req: denyAll},
			mr, wr, insp, noopRecorder{}, slog.Default(),
		))
		resp, err := srvCreator.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
		require.NoError(t, err)
		assert.Equal(t, opID, resp.GetOperationId())

		// Non-creator returns NotFound on PermissionDenied, Internal on OpenFGA outage.
		srvOther := NewGRPCServer(NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u-other", "tenant_id": "t1"}},
			&recordingOpenFGA{req: denyAll},
			mr, wr, insp, noopRecorder{}, slog.Default(),
		))
		_, err = srvOther.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
		assert.Equal(t, codes.NotFound, status.Code(err))

		srvOutage := NewGRPCServer(NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u-other", "tenant_id": "t1"}},
			&fakeOpenFGA{req: &fakeBatchCheckRequest{err: errors.New("openfga down")}},
			mr, wr, insp, noopRecorder{}, slog.Default(),
		))
		_, err = srvOutage.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
		assert.Equal(t, codes.Internal, status.Code(err))
	})

	t.Run("ListUserRoles allows self at global scope without role:admin", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-self"}, func(client.ClientBatchCheckItem) bool { return false })
		resp, err := srv.ListUserRoles(incomingBearer("tok"), &messagesv1.ListUserRolesRequest{UserId: "u-self"})
		require.NoError(t, err)
		assert.Empty(t, resp.GetRoles())
	})

	t.Run("GrantUserPermissions rejects non-admin explicit global scope", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-editor", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Object != "role:admin"
		})
		empty := ""
		_, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
			Tenant: &empty,
			UserId: "u-target",
			Items:  []*messagesv1.PermissionItem{{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"}},
		})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("Location includes query tenant when different from token tenant", func(t *testing.T) {
		var hdr metadata.MD
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer tok"))
		stream := &testHeaderTransportStream{header: &hdr}
		ctx = grpc.NewContextWithServerTransportStream(ctx, stream)

		srv, mr, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-admin"}, func(client.ClientBatchCheckItem) bool { return true })
		targetTenant := "acme"
		mr.roles["acme:"+roleID] = &permissions.Role{ID: roleID, Tenant: "acme", Name: "editors"}
		_, err := srv.AssignUserRole(ctx, &messagesv1.AssignUserRoleRequest{
			Tenant: &targetTenant,
			UserId: "u-target",
			RoleId: roleID,
		})
		require.NoError(t, err)
		assert.Equal(t, []string{"/api/v1/operations/op-1?tenant=acme"}, hdr.Get("location"))
	})

	t.Run("UnaryInterceptor records snake_case operation labels", func(t *testing.T) {
		reg := metrics.NewRegistry()
		rec := metrics.NewManagementRecorder(reg)
		insp := buildHandlerTestInspector(t)
		svc := NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u1", "tenant_id": "t1"}},
			&recordingOpenFGA{req: &recordingBatchCheck{allowFn: func(client.ClientBatchCheckItem) bool { return true }}},
			&handlerMgmtRepo{mgmtRepo: mgmtRepo{roles: map[string]*permissions.Role{}}, roleUsers: map[string][]string{}},
			&handlerWorkRepo{byID: map[string]*permissions.OperationRecord{}},
			insp, rec, slog.Default(),
		)
		srv := NewGRPCServer(svc)
		_, err := srv.UnaryInterceptor()(incomingBearer("tok"), &messagesv1.ListRolesRequest{}, &grpc.UnaryServerInfo{
			FullMethod: "/authorization.service.api.v1.RebacManagementService/ListRoles",
		}, func(ctx context.Context, req any) (any, error) {
			return srv.ListRoles(ctx, req.(*messagesv1.ListRolesRequest))
		})
		require.NoError(t, err)
		families, err := reg.Gather()
		require.NoError(t, err)
		var sawSnake bool
		for _, f := range families {
			if f.GetName() == "authz_management_operations_total" {
				for _, m := range f.GetMetric() {
					for _, lp := range m.GetLabel() {
						if lp.GetName() == "operation" && lp.GetValue() == "list_roles" {
							sawSnake = true
						}
					}
				}
			}
		}
		assert.True(t, sawSnake, "expected snake_case operation label list_roles")
	})

	t.Run("rejects malformed tenant, resource_id, user_id, group_id, and negative cursor with InvalidArgument", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{
			"sub":       "u-admin",
			"tenant_id": "t1",
		}, func(client.ClientBatchCheckItem) bool { return true })

		for _, badTenant := range []string{"*", "t:1", "t#1", "bad tenant", strings.Repeat("a", 250)} {
			bt := badTenant
			_, err := srv.ListRoles(incomingBearer("tok"), &messagesv1.ListRolesRequest{Tenant: &bt})
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "tenant=%q", badTenant)
		}

		for _, badResID := range []string{"*", "d:1", "d#1", "bad id", strings.Repeat("a", 243)} {
			_, err := srv.GrantUserPermissions(incomingBearer("tok"), &messagesv1.GrantUserPermissionsRequest{
				UserId: "u-target",
				Items:  []*messagesv1.PermissionItem{{ResourceType: "generic-asset", ResourceId: badResID, PermissionType: "can_view"}},
			})
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "resource_id=%q", badResID)
		}

		_, err := srv.ListUserPermissions(incomingBearer("tok"), &messagesv1.ListUserPermissionsRequest{UserId: "alice@example.com"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: "*"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: "g:1"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		// Group IDs must be canonical lowercase UUIDs; non-UUID and non-canonical values are rejected.
		for _, badGroupID := range []string{
			"team@org",
			"AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE",
			"{11111111-2222-4333-8444-555555555555}",
			"urn:uuid:11111111-2222-4333-8444-555555555555",
			"11111111222243338444555555555555",
		} {
			_, err = srv.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: badGroupID})
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "group_id=%q", badGroupID)
		}

		_, err = srv.ListRoles(incomingBearer("tok"), &messagesv1.ListRolesRequest{After: "-1"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})
}

func TestGRPCServer_MixedCaseGroupReadGate(t *testing.T) {
	const groupID = "66666666-7777-8888-8999-aaaaaaaaaaaa"
	srvMember, _, _, fga := newHandlerTestServer(t, map[string]any{"sub": "u-member", "tenant_id": "t1", "groups": []any{"66666666-7777-8888-8999-AAAAAAAAAAAA"}}, func(item client.ClientBatchCheckItem) bool {
		return item.Relation == "can_view" && item.Object == "group:"+groupID
	})
	_, err := srvMember.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: groupID})
	require.NoError(t, err)
	_, err = srvMember.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: groupID})
	require.NoError(t, err)
	require.NotEmpty(t, fga.checks)
	require.NotEmpty(t, fga.checks[0].ContextualTuples)
	assert.Equal(t, client.ClientContextualTupleKey{
		User:     "user:u-member",
		Relation: "member",
		Object:   "group:" + groupID,
	}, fga.checks[0].ContextualTuples[0])
}

func TestGRPCServer_AdditionalHandlersAndAuthBranches(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	const opID = "00000000-0000-7000-8000-0000000000b3"

	t.Run("UpsertRole error branches and whitespace name", func(t *testing.T) {
		srv, mr, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-admin", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err := srv.UpsertRole(incomingBearer("tok"), &messagesv1.UpsertRoleRequest{RoleId: roleID, Name: "   "})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.UpsertRole(incomingBearer("tok"), &messagesv1.UpsertRoleRequest{RoleId: "not-a-uuid", Name: "editors"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}
		// Simulate cross-tenant or soft-deleted role collision (written=false -> PermissionDenied).
		mr.roles["t2:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t2", Name: "other"}
		other := "t2"
		mr.upsertWrittenFalse = true
		_, err = srv.UpsertRole(incomingBearer("tok"), &messagesv1.UpsertRoleRequest{Tenant: &other, RoleId: roleID, Name: "editors"})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		mr.upsertWrittenFalse = false

		mr.upsertErr = repository.ErrAlreadyExists
		_, err = srv.UpsertRole(incomingBearer("tok"), &messagesv1.UpsertRoleRequest{RoleId: roleID, Name: "editors"})
		assert.Equal(t, codes.AlreadyExists, status.Code(err))
	})

	t.Run("DeleteRole missing role returns NotFound", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-admin", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err := srv.DeleteRole(incomingBearer("tok"), &messagesv1.DeleteRoleRequest{RoleId: roleID})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("RevokeRolePermissions enforces admin, active role, and attenuation", func(t *testing.T) {
		srv, mr, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-admin", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Relation != "can_delete"
		})
		mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}

		resp, err := srv.RevokeRolePermissions(incomingBearer("tok"), &messagesv1.RevokeRolePermissionsRequest{
			RoleId: roleID,
			Items: []*messagesv1.PermissionItem{
				{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_view"},
			},
		})
		require.NoError(t, err)
		assert.NotEmpty(t, resp.GetOperationId())
		require.Len(t, wr.inserted, 1)

		_, err = srv.RevokeRolePermissions(incomingBearer("tok"), &messagesv1.RevokeRolePermissionsRequest{
			RoleId: roleID,
			Items: []*messagesv1.PermissionItem{
				{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "can_delete"},
			},
		})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})

	t.Run("cross-user ListUserPermissions/ListUserRoles and ListGroupPermissions auth", func(t *testing.T) {
		srvNonAdmin, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-caller", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return false })
		_, err := srvNonAdmin.ListUserPermissions(incomingBearer("tok"), &messagesv1.ListUserPermissionsRequest{UserId: "u-other"})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srvNonAdmin.ListUserRoles(incomingBearer("tok"), &messagesv1.ListUserRolesRequest{UserId: "u-other"})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srvNonAdmin.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: "33333333-4444-5555-8666-777777777777"})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))

		srvAdmin, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-admin", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err = srvAdmin.ListUserPermissions(incomingBearer("tok"), &messagesv1.ListUserPermissionsRequest{UserId: "u-other"})
		require.NoError(t, err)
		_, err = srvAdmin.ListUserRoles(incomingBearer("tok"), &messagesv1.ListUserRolesRequest{UserId: "u-other"})
		require.NoError(t, err)

		// Contextual group member with group read access can read ListGroupPermissions.
		srvMember, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-member", "tenant_id": "t1", "groups": []any{"66666666-7777-8888-8999-aaaaaaaaaaaa"}}, func(item client.ClientBatchCheckItem) bool {
			return item.Relation == "can_view" && item.Object == "group:66666666-7777-8888-8999-aaaaaaaaaaaa"
		})
		_, err = srvMember.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: "66666666-7777-8888-8999-aaaaaaaaaaaa"})
		require.NoError(t, err)
	})

	t.Run("GetOperation falls back to operation_failed when LastErrorCode is nil", func(t *testing.T) {
		srv, _, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-reader", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		msg := "internal detail"
		wr.byID[opID] = &permissions.OperationRecord{
			ID:        opID,
			Service:   managementServiceSlug,
			Status:    permissions.StatusFailed,
			Tenant:    "t1",
			LastError: &msg,
		}
		resp, err := srv.GetOperation(incomingBearer("tok"), &messagesv1.GetOperationRequest{OperationId: opID})
		require.NoError(t, err)
		assert.Equal(t, "failed", resp.GetStatus())
		assert.Equal(t, "operation_failed", resp.GetError())
	})

	t.Run("bearerToken rejects empty token after prefix", func(t *testing.T) {
		srv, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-reader"}, func(client.ClientBatchCheckItem) bool { return true })
		ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer   "))
		_, err := srv.ListAvailablePermissions(ctx, &messagesv1.ListAvailablePermissionsRequest{})
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
	})

	t.Run("ListRoleGroups enforces tenant read, 404, cursor pagination, and repo error mapping", func(t *testing.T) {
		const g1 = "11111111-1111-4111-8111-111111111111"
		srvNoRead, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-1", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return false })
		_, err := srvNoRead.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))

		srv, repo, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-1", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err = srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: "not-a-uuid"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID})
		assert.Equal(t, codes.NotFound, status.Code(err))

		repo.roles = map[string]*permissions.Role{"t1:" + roleID: {ID: roleID, Tenant: "t1", Name: "editors"}}
		repo.roleGroups = map[string][]string{"t1:" + roleID: {g1}}
		repo.roleGroupsNext = 42
		resp, err := srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID, PageSize: 1})
		require.NoError(t, err)
		assert.Equal(t, []string{g1}, resp.GetGroupIds())
		assert.Equal(t, encodeCursor(cursorScopeRoleGroups, 42), resp.GetNextCursor())

		_, err = srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID, After: "42"})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		_, err = srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID, After: encodeCursor(cursorScopeRoleUsers, 42)})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		repo.roleGroupsErr = errors.New("db unavailable")
		_, err = srv.ListRoleGroups(incomingBearer("tok"), &messagesv1.ListRoleGroupsRequest{RoleId: roleID})
		assert.Equal(t, codes.Internal, status.Code(err))
	})
}

type testHeaderTransportStream struct {
	header *metadata.MD
}

func (s *testHeaderTransportStream) Method() string { return "/test/Method" }
func (s *testHeaderTransportStream) SetHeader(md metadata.MD) error {
	*s.header = metadata.Join(*s.header, md)
	return nil
}
func (s *testHeaderTransportStream) SendHeader(md metadata.MD) error { return s.SetHeader(md) }
func (s *testHeaderTransportStream) SetTrailer(metadata.MD) error    { return nil }

func TestGRPCServer_GroupEndpoints_AuthorizationAndStrictTenant(t *testing.T) {
	const groupID = "66666666-7777-8888-8999-aaaaaaaaaaaa"
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	otherTenant := "t2"

	t.Run("rejects empty jwt.tenant_id across all four group endpoints", func(t *testing.T) {
		srv, _, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-editor"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err := srv.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: groupID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: groupID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.AssignGroupRole(incomingBearer("tok"), &messagesv1.AssignGroupRoleRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.RemoveGroupRole(incomingBearer("tok"), &messagesv1.RemoveGroupRoleAssignmentRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Empty(t, wr.inserted)
	})

	t.Run("rejects mismatched ?tenant= across all four group endpoints", func(t *testing.T) {
		srv, _, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-editor", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return true })
		_, err := srv.ListGroupPermissions(incomingBearer("tok"), &messagesv1.ListGroupPermissionsRequest{GroupId: groupID, Tenant: &otherTenant})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: groupID, Tenant: &otherTenant})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.AssignGroupRole(incomingBearer("tok"), &messagesv1.AssignGroupRoleRequest{GroupId: groupID, RoleId: roleID, Tenant: &otherTenant})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srv.RemoveGroupRole(incomingBearer("tok"), &messagesv1.RemoveGroupRoleAssignmentRequest{GroupId: groupID, RoleId: roleID, Tenant: &otherTenant})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Empty(t, wr.inserted)
	})

	t.Run("AssignGroupRole and RemoveGroupRole require can_edit on group without requireAdmin", func(t *testing.T) {
		// Group editor lacks tenant:t1 can_edit and role:admin, holds only group:{id} can_edit.
		srvEditor, mr, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-group-editor", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Relation == "can_edit" && item.Object == "group:"+groupID
		})
		mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}

		_, err := srvEditor.AssignGroupRole(incomingBearer("tok"), &messagesv1.AssignGroupRoleRequest{GroupId: groupID, RoleId: roleID})
		require.NoError(t, err)
		_, err = srvEditor.RemoveGroupRole(incomingBearer("tok"), &messagesv1.RemoveGroupRoleAssignmentRequest{GroupId: groupID, RoleId: roleID})
		require.NoError(t, err)
		require.Len(t, wr.inserted, 2)

		// Tenant admin without group:{id} can_edit is denied.
		srvTenantOnly, mr2, wr2, _ := newHandlerTestServer(t, map[string]any{"sub": "u-tenant-admin", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Object == "tenant:t1" || item.Object == "role:admin"
		})
		mr2.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}
		_, err = srvTenantOnly.AssignGroupRole(incomingBearer("tok"), &messagesv1.AssignGroupRoleRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srvTenantOnly.RemoveGroupRole(incomingBearer("tok"), &messagesv1.RemoveGroupRoleAssignmentRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Empty(t, wr2.inserted)
	})

	t.Run("AssignGroupRole and RemoveGroupRole reject missing role in jwt.tenant_id", func(t *testing.T) {
		srvEditor, mr, wr, _ := newHandlerTestServer(t, map[string]any{"sub": "u-group-editor", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Relation == "can_edit" && item.Object == "group:"+groupID
		})
		// Role exists only in another tenant, not in t1.
		mr.roles["t2:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t2", Name: "editors"}

		_, err := srvEditor.AssignGroupRole(incomingBearer("tok"), &messagesv1.AssignGroupRoleRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		_, err = srvEditor.RemoveGroupRole(incomingBearer("tok"), &messagesv1.RemoveGroupRoleAssignmentRequest{GroupId: groupID, RoleId: roleID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
		assert.Empty(t, wr.inserted)
	})

	t.Run("ListGroupRoles allows non-member with can_view and denies non-member without can_view", func(t *testing.T) {
		srvViewer, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-viewer", "tenant_id": "t1"}, func(item client.ClientBatchCheckItem) bool {
			return item.Relation == "can_view" && item.Object == "group:"+groupID
		})
		_, err := srvViewer.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: groupID})
		require.NoError(t, err)

		srvDenied, _, _, _ := newHandlerTestServer(t, map[string]any{"sub": "u-stranger", "tenant_id": "t1"}, func(client.ClientBatchCheckItem) bool { return false })
		_, err = srvDenied.ListGroupRoles(incomingBearer("tok"), &messagesv1.ListGroupRolesRequest{GroupId: groupID})
		assert.Equal(t, codes.PermissionDenied, status.Code(err))
	})
}
