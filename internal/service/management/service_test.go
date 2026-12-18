// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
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
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

// ── Fakes ─────────────────────────────────────────────────────────────────

// fakeToken carries claims for tests.
type fakeToken struct {
	claims map[string]any
}

func (f *fakeToken) Claims(v interface{}) error {
	raw, err := json.Marshal(f.claims)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}

type fakeVerifier struct {
	claims map[string]any
	err    error
}

func (f *fakeVerifier) Verify(context.Context, string) (TokenClaimsCarrier, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &fakeToken{claims: f.claims}, nil
}

// fakeBatchCheckRequest satisfies client.SdkClientBatchCheckRequestInterface.
type fakeBatchCheckRequest struct {
	allowed  bool
	hasError bool
	err      error
	body     client.ClientBatchCheckRequest
	truncate bool
}

func (f *fakeBatchCheckRequest) Body(b client.ClientBatchCheckRequest) client.SdkClientBatchCheckRequestInterface {
	f.body = b
	return f
}
func (f *fakeBatchCheckRequest) Options(client.BatchCheckOptions) client.SdkClientBatchCheckRequestInterface {
	return f
}
func (f *fakeBatchCheckRequest) Execute() (*openfga.BatchCheckResponse, error) {
	if f.err != nil {
		return nil, f.err
	}
	results := make(map[string]openfga.BatchCheckSingleResult, len(f.body.Checks))
	if !f.truncate {
		for _, item := range f.body.Checks {
			result := openfga.BatchCheckSingleResult{}
			if f.hasError {
				checkErr := openfga.CheckError{Message: openfga.PtrString("boom")}
				result.Error = &checkErr
			} else {
				result.Allowed = new(f.allowed)
			}
			results[item.CorrelationId] = result
		}
	}
	resp := openfga.BatchCheckResponse{
		Result: &results,
	}
	return &resp, nil
}
func (f *fakeBatchCheckRequest) GetContext() context.Context              { return context.Background() }
func (f *fakeBatchCheckRequest) GetBody() *client.ClientBatchCheckRequest { return &f.body }
func (f *fakeBatchCheckRequest) GetOptions() *client.BatchCheckOptions    { return nil }

type fakeOpenFGA struct {
	req *fakeBatchCheckRequest
}

func (f *fakeOpenFGA) BatchCheck(context.Context) client.SdkClientBatchCheckRequestInterface {
	return f.req
}

// mgmtRepo is a minimal in-memory ManagementRepository.
type mgmtRepo struct {
	roles      map[string]*permissions.Role
	softDelete func(ctx context.Context, tenant, id string, buildWork func() (permissions.WorkRow, error)) (string, bool, error)
	roleTypes  []permissions.RoleType
	ensured    []string
}

func (m *mgmtRepo) UpsertRole(_ context.Context, r *permissions.Role) (bool, error) {
	if m.roles == nil {
		m.roles = map[string]*permissions.Role{}
	}
	existing := m.roles[r.Tenant+":"+r.ID]
	if existing != nil {
		if existing.IsSystem && existing.Name != r.Name {
			return false, nil
		}
		r.IsSystem = existing.IsSystem
		r.RoleTypes = existing.RoleTypes
	}
	r.CreatedAt = time.Now()
	r.UpdatedAt = time.Now()
	m.roles[r.Tenant+":"+r.ID] = r
	return true, nil
}
func (m *mgmtRepo) GetRole(_ context.Context, tenant, id string) (*permissions.Role, error) {
	return m.roles[tenant+":"+id], nil
}
func (m *mgmtRepo) ListRoles(context.Context, string, int64, int) ([]permissions.Role, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) SoftDeleteRole(ctx context.Context, tenant, id string, buildWork func() (permissions.WorkRow, error)) (string, bool, error) {
	if m.softDelete != nil {
		return m.softDelete(ctx, tenant, id, buildWork)
	}
	return "", false, nil
}
func (m *mgmtRepo) EnsureSystemRoles(_ context.Context, tenant string) error {
	m.ensured = append(m.ensured, tenant)
	return nil
}
func (m *mgmtRepo) ListRoleTypes(_ context.Context, service, resourceType string) ([]permissions.RoleType, error) {
	var out []permissions.RoleType
	for _, rt := range m.roleTypes {
		if service != "" && rt.Service != service {
			continue
		}
		if resourceType != "" {
			var matched []permissions.RoleTypeRule
			for _, r := range rt.Rules {
				if r.ObjectResourceType == resourceType {
					matched = append(matched, r)
				}
			}
			if len(matched) == 0 {
				continue
			}
			cp := rt
			cp.Rules = matched
			out = append(out, cp)
			continue
		}
		out = append(out, rt)
	}
	return out, nil
}
func (m *mgmtRepo) GetRoleType(_ context.Context, slug string) (*permissions.RoleType, error) {
	for i := range m.roleTypes {
		if m.roleTypes[i].Slug == slug {
			return &m.roleTypes[i], nil
		}
	}
	return nil, nil
}
func (m *mgmtRepo) ListUserRoles(context.Context, string, string, int64, int) ([]permissions.Role, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListRoleUsers(context.Context, string, string, int64, int) ([]string, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListRoleGroups(context.Context, string, string, int64, int) ([]string, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListGroupRoles(context.Context, string, string, int64, int) ([]permissions.Role, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListUserPermissions(context.Context, string, string, repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListRolePermissions(context.Context, string, string, repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	return nil, 0, nil
}
func (m *mgmtRepo) ListGroupPermissions(context.Context, string, string, repository.PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	return nil, 0, nil
}

// workRepo captures enqueued envelopes.
type workRepo struct {
	inserted  []permissions.WorkRow
	err       error
	byKey     map[string]string
	hashByKey map[string]*string
}

func (w *workRepo) Insert(context.Context, permissions.WorkRow) error { return w.err }
func (w *workRepo) InsertReturningID(_ context.Context, row permissions.WorkRow) (string, error) {
	if w.err != nil {
		return "", w.err
	}
	w.inserted = append(w.inserted, row)
	if w.byKey == nil {
		w.byKey = map[string]string{}
	}
	if w.hashByKey == nil {
		w.hashByKey = map[string]*string{}
	}
	w.byKey[row.IdempotencyKey] = "op-1"
	w.hashByKey[row.IdempotencyKey] = row.RequestHash
	return "op-1", nil
}
func (w *workRepo) GetIDByIdempotencyKey(_ context.Context, _, key string) (string, *string, error) {
	if w.byKey == nil {
		return "", nil, nil
	}
	return w.byKey[key], w.hashByKey[key], nil
}
func (w *workRepo) GetByID(context.Context, string) (*permissions.OperationRecord, error) {
	return nil, nil
}
func (w *workRepo) IsRoleDeleted(context.Context, string) (bool, error) { return false, nil }
func (w *workRepo) DeleteRoleProjection(context.Context, string) error  { return nil }
func (w *workRepo) ClaimBatch(context.Context, int, time.Duration) ([]permissions.ClaimedRow, error) {
	return nil, nil
}
func (w *workRepo) RecordProcessed(context.Context, string, string, []permissions.Tuple, []permissions.Tuple) error {
	return nil
}
func (w *workRepo) MarkFailed(context.Context, string, string, string) error      { return nil }
func (w *workRepo) MarkRetry(context.Context, string, string, string, bool) error { return nil }
func (w *workRepo) ReclaimStale(context.Context, time.Duration) (int64, error)    { return 0, nil }

type noopRecorder struct{}

func (noopRecorder) IncOperation(string, error)                     {}
func (noopRecorder) ObserveOperation(string, time.Duration)         {}
func (noopRecorder) ObservePayloadInspection(string, time.Duration) {}

// ── Helpers ───────────────────────────────────────────────────────────────

// buildTestInspector builds a ModelInspector from a minimal inline model.
func buildTestInspector(t *testing.T) *permissions.ModelInspector {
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
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit or member

type service
  relations
    define can_access: [user:*, user, role#assignee]

type tenant
  relations
    define can_delete: [user, group#member, role#assignee]
    define can_edit: [user, group#member, role#assignee] or can_delete
    define can_view: [user, group#member, role#assignee] or can_edit

type report
  relations
    define can_export: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_export
    define can_audit: [user, role#assignee]
    define can_view: [user, role#assignee] or can_edit

type support/group
  relations
    define member: [user]

type support/feature
  relations
    define can_administer: [user, role#assignee, support/group#member]
    define can_access: [user, support/group#member] or can_administer
`)
	require.NoError(t, err)
	insp, err := permissions.NewModelInspector(parsed)
	require.NoError(t, err)
	return insp
}

func newTestService(t *testing.T, claims map[string]any, allowed bool) (*Service, *workRepo) {
	t.Helper()
	insp := buildTestInspector(t)
	wr := &workRepo{}
	svc := NewService(
		&fakeVerifier{claims: claims},
		&fakeOpenFGA{req: &fakeBatchCheckRequest{allowed: allowed}},
		&mgmtRepo{},
		wr,
		insp,
		noopRecorder{},
		slog.Default(),
	)
	return svc, wr
}

// ── Tests ─────────────────────────────────────────────────────────────────

func TestAuthenticate_RequiresSub(t *testing.T) {
	svc, _ := newTestService(t, map[string]any{"tenant_id": "t1"}, true)
	_, err := svc.authenticate(context.Background(), "token", nil)
	require.ErrorIs(t, err, errUnauthenticated)
}

func TestAuthenticate_RejectsMalformedSub(t *testing.T) {
	for _, badSub := range []string{"u:1", "u#1", "*", "bad sub", strings.Repeat("a", 251)} {
		svc, _ := newTestService(t, map[string]any{"sub": badSub, "tenant_id": "t1"}, true)
		_, err := svc.authenticate(context.Background(), "token", nil)
		require.ErrorIs(t, err, errUnauthenticated, "sub=%q", badSub)
	}
}

func TestAuthenticate_ResolvesTenantAndContextualGroups(t *testing.T) {
	svc, _ := newTestService(t, map[string]any{
		"sub":       "u1",
		"tenant_id": "t1",
		"groups":    []any{"11111111-2222-4333-8444-555555555555", "11111111-2222-4333-8444-555555555555", "22222222-3333-4444-8555-666666666666"},
	}, true)
	c, err := svc.authenticate(context.Background(), "token", nil)
	require.NoError(t, err)
	assert.Equal(t, "u1", c.sub)
	assert.Equal(t, "t1", c.tenantID)
	// Deduplicated contextual tuples.
	assert.Len(t, c.contextual, 2)
	assert.Equal(t, "group:11111111-2222-4333-8444-555555555555", c.contextual[0].Object)
	assert.Equal(t, "group:22222222-3333-4444-8555-666666666666", c.contextual[1].Object)

	// Explicit tenant param overrides the token claim, including an explicitly
	// empty value selecting global scope.
	override := "t-override"
	cOverride, err := svc.authenticate(context.Background(), "token", &override)
	require.NoError(t, err)
	assert.Equal(t, "t-override", cOverride.tenantID)

	empty := ""
	cGlobal, err := svc.authenticate(context.Background(), "token", &empty)
	require.NoError(t, err)
	assert.Equal(t, "", cGlobal.tenantID)
}

func TestAuthenticate_RejectsInvalidGroupID(t *testing.T) {
	svc, _ := newTestService(t, map[string]any{
		"sub":    "u1",
		"groups": []any{"admins"},
	}, true)
	_, err := svc.authenticate(context.Background(), "token", nil)
	require.ErrorIs(t, err, errUnauthenticated)
}

func TestInspectGrantPayload(t *testing.T) {
	t.Run("rejects empty payload", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, nil, "user", "test")
		require.ErrorIs(t, err, errInvalidArgument)
	})

	t.Run("rejects core primitives and unstandardized types", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)
		for _, item := range []permissions.PermissionItem{
			{ResourceType: "role", ResourceID: "r1", PermissionType: "assignee"},
			{ResourceType: "group", ResourceID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", PermissionType: "member"},
			{ResourceType: "group", ResourceID: "g1", PermissionType: "can_view"},
			{ResourceType: "group", ResourceID: "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", PermissionType: "can_view"},
			{ResourceType: "service", ResourceID: "portal", PermissionType: "can_access"},
			{ResourceType: "support/feature", ResourceID: "admin", PermissionType: "can_access"},
			{ResourceType: "tenant", ResourceID: "1", PermissionType: "unknown"},
		} {
			err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{item}, "user", "test")
			require.ErrorIs(t, err, errInvalidArgument, "expected InvalidArgument for %+v", item)
		}
	})

	t.Run("allows manageable group permission with canonical UUID", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "group", ResourceID: "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", PermissionType: "can_view"},
		}, "user", "test")
		require.NoError(t, err)
	})

	t.Run("allows temporary */group for user subject only", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "support/group", ResourceID: "g1", PermissionType: "member"},
		}, "user", "test")
		require.NoError(t, err)

		err = svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "support/group", ResourceID: "g1", PermissionType: "member"},
		}, "role", "test")
		require.ErrorIs(t, err, errInvalidArgument)
	})

	t.Run("denies when caller fails check", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, false)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "tenant", ResourceID: "1", PermissionType: "can_edit"},
		}, "user", "test")
		require.ErrorIs(t, err, errPermissionDenied)
	})

	t.Run("allows when caller holds baseline and permission", func(t *testing.T) {
		svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "tenant", ResourceID: "1", PermissionType: "can_view"},
		}, "user", "test")
		require.NoError(t, err)
	})

	t.Run("chunks BatchCheck when independent relations exceed 50 checks", func(t *testing.T) {
		insp := buildTestInspector(t)
		req := &recordingBatchCheck{}
		svc := NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u1"}},
			&recordingOpenFGA{req: req},
			&mgmtRepo{},
			&workRepo{},
			insp,
			noopRecorder{},
			slog.Default(),
		)
		items := make([]permissions.PermissionItem, 50)
		for i := range items {
			items[i] = permissions.PermissionItem{
				ResourceType:   "report",
				ResourceID:     fmt.Sprintf("r-%d", i),
				PermissionType: "can_audit",
			}
		}
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, items, "user", "test")
		require.NoError(t, err)
		// 50 independent can_audit items require 50 can_edit + 50 can_audit = 100 checks,
		// executed across two 50-check batches.
		assert.Len(t, req.checks, 100)
		assert.Len(t, req.body.Checks, 50)
	})
	t.Run("fails closed when BatchCheck returns truncated results", func(t *testing.T) {
		insp := buildTestInspector(t)
		wr := &workRepo{}
		svc := NewService(
			&fakeVerifier{claims: map[string]any{"sub": "u1"}},
			&fakeOpenFGA{req: &fakeBatchCheckRequest{allowed: true, truncate: true}},
			&mgmtRepo{},
			wr,
			insp,
			noopRecorder{},
			slog.Default(),
		)
		err := svc.inspectGrantPayload(context.Background(), &caller{sub: "u1"}, []permissions.PermissionItem{
			{ResourceType: "tenant", ResourceID: "1", PermissionType: "can_edit"},
		}, "user", "test")
		require.Error(t, err)
		assert.NotErrorIs(t, err, errPermissionDenied)
	})
}

func TestEnqueue_NamespacesIdempotencyKeyAndSetsTenant(t *testing.T) {
	svc, wr := newTestService(t, map[string]any{"sub": "u1"}, true)
	opID, err := svc.enqueue(context.Background(), &caller{sub: "u1"}, "t1", "test", []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  "user:u2",
		Relation: "assignee",
		Object:   "role:r1",
	}}, "my-key", nil)
	require.NoError(t, err)
	assert.Equal(t, "op-1", opID)
	require.Len(t, wr.inserted, 1)
	row := wr.inserted[0]
	assert.Equal(t, "t1:u1:test:my-key", row.IdempotencyKey)
	assert.Equal(t, "authorization-service", row.Service)

	// Verify the envelope tenant is set in the marshalled payload.
	var env messagesv1.PermissionUpdateEnvelope
	require.NoError(t, proto.Unmarshal(row.Payload, &env))
	assert.Equal(t, "t1", env.GetTenant())
	assert.NotEmpty(t, row.Payload)
}

func TestEnqueue_ReplaysExistingOperationOnDuplicate(t *testing.T) {
	svc, wr := newTestService(t, map[string]any{"sub": "u1"}, true)
	wr.err = repository.ErrDuplicate
	wr.byKey = map[string]string{"t1:u1:test:my-key": "op-existing"}
	emptyHash := ""
	wr.hashByKey = map[string]*string{"t1:u1:test:my-key": &emptyHash}

	opID, err := svc.enqueue(context.Background(), &caller{sub: "u1"}, "t1", "test", []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  "user:u2",
		Relation: "assignee",
		Object:   "role:r1",
	}}, "my-key", nil)
	require.NoError(t, err)
	assert.Equal(t, "op-existing", opID)
}

func TestBuildContextualTuples_GroupLimit(t *testing.T) {
	groups := make([]string, 100)
	for i := range groups {
		groups[i] = fmt.Sprintf("%08d-0000-4000-8000-000000000000", i)
	}
	tuples, err := buildContextualTuples("u1", groups)
	require.NoError(t, err)
	assert.Len(t, tuples, 100)

	// Duplicates do not count towards the cap.
	withDuplicate := append(append([]string{}, groups...), "00000000-0000-4000-8000-000000000000")
	tuples, err = buildContextualTuples("u1", withDuplicate)
	require.NoError(t, err)
	assert.Len(t, tuples, 100)

	tooMany := append(append([]string{}, groups...), "00000100-0000-4000-8000-000000000000")
	_, err = buildContextualTuples("u1", tooMany)
	require.Error(t, err)
}

func TestBuildContextualTuples_NormalizesAndDedups(t *testing.T) {
	tuples, err := buildContextualTuples("u1", []string{
		"AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE",
		"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee",
	})
	require.NoError(t, err)
	require.Len(t, tuples, 1)
	assert.Equal(t, "group:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", tuples[0].Object)
}

func TestEnqueue_RejectsMismatchedReplay(t *testing.T) {
	svc, wr := newTestService(t, map[string]any{"sub": "u1"}, true)
	wr.err = repository.ErrDuplicate
	key := "t1:u1:test:my-key"
	wr.byKey = map[string]string{key: "op-existing"}
	differentHash := "different"
	wr.hashByKey = map[string]*string{key: &differentHash}

	_, err := svc.enqueue(context.Background(), &caller{sub: "u1"}, "t1", "test", []*messagesv1.PermissionOperation{{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  "user:u2",
		Relation: "assignee",
		Object:   "role:r1",
	}}, "my-key", nil)
	require.ErrorIs(t, err, errAlreadyExists)
}

func TestNormalizePageSize(t *testing.T) {
	cases := []struct {
		name    string
		input   int32
		want    int
		wantErr bool
	}{
		{name: "default", input: 0, want: 50},
		{name: "explicit", input: 25, want: 25},
		{name: "maximum", input: 100, want: 100},
		{name: "too large", input: 101, wantErr: true},
		{name: "negative", input: -1, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := normalizePageSize(tc.input)
			if tc.wantErr {
				require.ErrorIs(t, err, errInvalidArgument)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestParseRoleID_RejectsNonCanonicalUUIDs(t *testing.T) {
	canonical := "00000000-0000-7000-8000-0000000000a1"
	if _, err := parseRoleID(canonical); err != nil {
		t.Fatalf("canonical UUID rejected: %v", err)
	}
	for _, id := range []string{
		"00000000-0000-7000-8000-0000000000A1",
		"000000000000700080000000000000a1",
		"{00000000-0000-7000-8000-0000000000a1}",
		"urn:uuid:00000000-0000-7000-8000-0000000000a1",
	} {
		if _, err := parseRoleID(id); err == nil {
			t.Fatalf("expected non-canonical UUID %q to be rejected", id)
		}
	}
}

func TestIdentifyMutation_ValidatesIdempotencyKey(t *testing.T) {
	svc, _ := newTestService(t, map[string]any{"sub": "u1"}, true)

	_, err := svc.identifyMutation(&caller{sub: "u1"}, "t1", "assign_user_role", strings.Repeat("a", 256), nil)
	require.ErrorIs(t, err, errInvalidArgument)

	_, err = svc.identifyMutation(&caller{sub: "u1"}, "t1", "assign_user_role", "bad\nkey", nil)
	require.ErrorIs(t, err, errInvalidArgument)

	id, err := svc.identifyMutation(&caller{sub: "u1"}, "t1", "assign_user_role", strings.Repeat("a", 255), nil)
	require.NoError(t, err)
	assert.Contains(t, id.key, "t1:u1:assign_user_role:")
}

func TestAuthenticate_NormalizesRFC7519ClaimsAndValidatesTenant(t *testing.T) {
	svc, _ := newTestService(t, map[string]any{
		"sub": "u1",
		"aud": []string{"authz", "portal"},
		"iat": 1700000000.5,
		"exp": 1700003600.25,
	}, true)
	c, err := svc.authenticate(context.Background(), "tok", nil)
	require.NoError(t, err)
	assert.Equal(t, "u1", c.sub)

	badTenant := "acme:bad"
	_, err = svc.authenticate(context.Background(), "tok", &badTenant)
	require.ErrorIs(t, err, errInvalidArgument)

	starTenant := "*"
	_, err = svc.authenticate(context.Background(), "tok", &starTenant)
	require.ErrorIs(t, err, errInvalidArgument)

	svcBadClaim, _ := newTestService(t, map[string]any{
		"sub":       "u1",
		"tenant_id": "acme#bad",
	}, true)
	_, err = svcBadClaim.authenticate(context.Background(), "tok", nil)
	require.ErrorIs(t, err, errUnauthenticated)
}

func TestSoftDeleteRole_IdempotentReplayAndConflict(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	insp := buildTestInspector(t)
	mr := &mgmtRepo{roles: map[string]*permissions.Role{}}
	mr.softDelete = func(_ context.Context, tenant, id string, buildWork func() (permissions.WorkRow, error)) (string, bool, error) {
		if mr.roles[tenant+":"+id] == nil {
			return "", false, nil
		}
		if _, err := buildWork(); err != nil {
			return "", true, err
		}
		delete(mr.roles, tenant+":"+id)
		return "op-del-1", true, nil
	}
	wr := &workRepo{
		byKey:     map[string]string{},
		hashByKey: map[string]*string{},
	}
	svc := NewService(
		&fakeVerifier{claims: map[string]any{"sub": "u1", "tenant_id": "t1"}},
		&fakeOpenFGA{req: &fakeBatchCheckRequest{allowed: true}},
		mr,
		wr,
		insp,
		noopRecorder{},
		slog.Default(),
	)
	c := &caller{sub: "u1", tenantID: "t1"}
	req1 := &messagesv1.DeleteRoleRequest{RoleId: roleID}

	mr.roles["t1:"+roleID] = &permissions.Role{ID: roleID, Tenant: "t1", Name: "editors"}
	op1, err := svc.softDeleteRole(context.Background(), c, "t1", roleID, "del-key", req1)
	require.NoError(t, err)
	require.NotEmpty(t, op1)

	// Record the work row key/hash as SoftDeleteRole persisted it, then replay after soft-delete.
	id1, err := svc.identifyMutation(c, "t1", "delete_role", "del-key", req1)
	require.NoError(t, err)
	wr.byKey[id1.key] = op1
	wr.hashByKey[id1.key] = &id1.requestHash

	opReplay, err := svc.softDeleteRole(context.Background(), c, "t1", roleID, "del-key", req1)
	require.NoError(t, err)
	assert.Equal(t, op1, opReplay)

	// Reusing the same key for another role after deletion must return AlreadyExists.
	_, err = svc.softDeleteRole(context.Background(), c, "t1", "00000000-0000-7000-8000-0000000000a2", "del-key", &messagesv1.DeleteRoleRequest{
		RoleId: "00000000-0000-7000-8000-0000000000a2",
	})
	require.ErrorIs(t, err, errAlreadyExists)
}

func TestGRPCServer_RoleTypesAndSystemRoles(t *testing.T) {
	repo := &mgmtRepo{
		roles: map[string]*permissions.Role{
			"t1:00000000-0000-0000-0000-000000000001": {
				ID:        "00000000-0000-0000-0000-000000000001",
				Tenant:    "t1",
				Name:      "admin",
				IsSystem:  true,
				RoleTypes: []string{"admin"},
			},
		},
		roleTypes: []permissions.RoleType{
			{
				ID:        "rt-1",
				Slug:      "admin",
				IsBuiltin: true,
				Rules:     []permissions.RoleTypeRule{{ObjectResourceType: "svc-x/contract", Relations: []string{"can_delete"}}},
			},
		},
	}
	svc := NewService(
		&fakeVerifier{claims: map[string]any{"sub": "u1", "tenant_id": "t1"}},
		&fakeOpenFGA{req: &fakeBatchCheckRequest{allowed: true}},
		repo,
		&workRepo{},
		buildTestInspector(t),
		noopRecorder{},
		slog.Default(),
	)
	srv := NewGRPCServer(svc)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer tok"))

	listRT, err := srv.ListRoleTypes(ctx, &messagesv1.ListRoleTypesRequest{ResourceType: "svc-x/contract"})
	require.NoError(t, err)
	require.Len(t, listRT.GetRoleTypes(), 1)
	assert.Equal(t, "admin", listRT.GetRoleTypes()[0].GetSlug())

	gotRT, err := srv.GetRoleType(ctx, &messagesv1.GetRoleTypeRequest{Slug: "admin"})
	require.NoError(t, err)
	assert.True(t, gotRT.GetRoleType().GetIsBuiltin())

	_, err = srv.GetRoleType(ctx, &messagesv1.GetRoleTypeRequest{Slug: "missing"})
	assert.Equal(t, codes.NotFound, status.Code(err))

	_, err = srv.ListRoles(ctx, &messagesv1.ListRolesRequest{})
	require.NoError(t, err)
	assert.Empty(t, repo.ensured, "ListRoles must stay strictly read-only")

	_, err = srv.UpsertRole(ctx, &messagesv1.UpsertRoleRequest{
		RoleId: "00000000-0000-0000-0000-000000000001",
		Name:   "renamed-admin",
	})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))

	// Updating description on a system role while keeping its name succeeds.
	updated, err := srv.UpsertRole(ctx, &messagesv1.UpsertRoleRequest{
		RoleId:      "00000000-0000-0000-0000-000000000001",
		Name:        "admin",
		Description: "Updated built-in description",
	})
	require.NoError(t, err)
	assert.Equal(t, "Updated built-in description", updated.GetRole().GetDescription())

	// Custom roles cannot claim reserved built-in system role names.
	for _, reserved := range []string{"admin", "editor", "viewer", "ADMIN"} {
		_, err = srv.UpsertRole(ctx, &messagesv1.UpsertRoleRequest{
			RoleId: "00000000-0000-0000-0000-000000000099",
			Name:   reserved,
		})
		assert.Equal(t, codes.FailedPrecondition, status.Code(err), "reserved name %q must be rejected", reserved)
	}

	_, err = srv.DeleteRole(ctx, &messagesv1.DeleteRoleRequest{
		RoleId: "00000000-0000-0000-0000-000000000001",
	})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}
