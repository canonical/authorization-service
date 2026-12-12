// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"context"
	"log/slog"
	"testing"
	"time"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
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
	roleUsers      map[string][]string
	roleUsersNext  int64
	lastPermFilter repository.PermissionFilter
	getRoleCalls   int
}

func (m *handlerMgmtRepo) GetRole(ctx context.Context, tenant, id string) (*permissions.Role, error) {
	m.getRoleCalls++
	return m.mgmtRepo.GetRole(ctx, tenant, id)
}

func (m *handlerMgmtRepo) ListRoleUsers(_ context.Context, tenant, roleID string, _ int64, _ int) ([]string, int64, error) {
	return m.roleUsers[tenant+":"+roleID], m.roleUsersNext, nil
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
    define can_grant: can_delete

type generic-asset
  relations
    define viewer: [user, role#assignee] or editor
    define editor: [user, role#assignee]
    define can_grant: editor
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
		// Target user u-offboarded has lost tenant membership; caller u-admin holds admin/can_grant.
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
			{ResourceType: "generic-asset", ResourceId: "doc-1", PermissionType: "viewer"},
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
	}, func(client.ClientBatchCheckItem) bool { return false })

	_, err := srv.ListRolePermissions(incomingBearer("tok"), &messagesv1.ListRolePermissionsRequest{
		Tenant: &otherTenant,
		RoleId: roleID,
	})
	assert.Equal(t, codes.PermissionDenied, status.Code(err))
	assert.Equal(t, 0, mr.getRoleCalls, "role lookup must not run before authorization")

	// Authorized tenant reader (same token tenant, even without admin) can read active role permissions.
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
	}, func(client.ClientBatchCheckItem) bool { return false })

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
		assert.Equal(t, "42", resp.GetNextCursor())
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

func TestGRPCServer_ListPermissions_CrossTypeExpansion(t *testing.T) {
	srv, mr, _, _ := newHandlerTestServer(t, map[string]any{
		"sub":       "u-self",
		"tenant_id": "t1",
	}, func(client.ClientBatchCheckItem) bool { return true })

	_, err := srv.ListUserPermissions(incomingBearer("tok"), &messagesv1.ListUserPermissionsRequest{
		UserId:         "u-self",
		PermissionType: "can_grant",
	})
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"can_delete", "editor"}, mr.lastPermFilter.Relations)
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
