// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"testing"

	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testModelFGA mirrors the relevant parts of the compiled core + service models
// (core.fga, tenant-service.fga, support.fga) so the inspector can be tested
// without importing internal/service/authz (which would create an import cycle).
const testModelFGA = `
model
  schema 1.1

type user

type group
  relations
    define member: [user]

type role
  relations
    define assignee: [user, group#member]

type service
  relations
    define can_access: [user:*, user, role#assignee]

type generic-asset
  relations
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit

type tenant
  relations
    define can_delete: [user, group#member, role#assignee]
    define can_edit: [user, group#member, role#assignee] or can_delete
    define can_view: [user, group#member, role#assignee] or can_edit

type support/group
  relations
    define member: [user]

type support/feature
  relations
    define can_administer: [user, role#assignee, support/group#member]
    define can_access: [user, support/group#member] or can_administer
`

func compileModel(t *testing.T, dsl string) *ModelInspector {
	t.Helper()
	parsed, err := transformer.TransformDSLToProto(dsl)
	require.NoError(t, err, "failed to compile test authorization model")
	insp, err := NewModelInspector(parsed)
	require.NoError(t, err, "failed to build ModelInspector from test model")
	return insp
}

func compileTestModel(t *testing.T) *ModelInspector {
	t.Helper()
	return compileModel(t, testModelFGA)
}

func TestModelInspector_CatalogExtraction(t *testing.T) {
	insp := compileTestModel(t)

	// generic-asset: standardized on can_delete/can_edit/can_view.
	catalog := insp.AssignableCatalog("generic-asset")
	require.Contains(t, catalog, "generic-asset")
	assert.ElementsMatch(t, []string{"can_delete", "can_edit", "can_view"}, catalog["generic-asset"])

	// tenant: can_delete/can_edit/can_view are assignable.
	catalog = insp.AssignableCatalog("tenant")
	require.Contains(t, catalog, "tenant")
	assert.ElementsMatch(t, []string{"can_delete", "can_edit", "can_view"}, catalog["tenant"])

	// Temporary */group exception is included, while core primitives and
	// non-standardized types lacking can_edit are excluded.
	all := insp.AssignableCatalog("")
	assert.Contains(t, all, "generic-asset")
	assert.Contains(t, all, "tenant")
	assert.Contains(t, all, "support/group")
	assert.Equal(t, []string{"member"}, all["support/group"])
	assert.NotContains(t, all, "user")
	assert.NotContains(t, all, "group")
	assert.NotContains(t, all, "role")
	assert.NotContains(t, all, "service")
	assert.NotContains(t, all, "support/feature")
}

func TestModelInspector_RequiredGrantChecks(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type group
  relations
    define member: [user]
    define can_edit: [user]

type role
  relations
    define assignee: [user, group#member]

type service
  relations
    define can_edit: [user]

type generic-asset
  relations
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit

type report
  relations
    define can_export: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_export
    define can_comment: [user, role#assignee] or can_edit
    define can_audit: [user, role#assignee]

type support/group
  relations
    define member: [user]
`)

	// Below or equal to can_edit collapses to the can_edit baseline check.
	checks, err := insp.RequiredGrantChecks("generic-asset", "can_view")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)

	checks, err = insp.RequiredGrantChecks("generic-asset", "can_edit")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)

	// Above can_edit (implies can_edit) checks the higher relation directly.
	checks, err = insp.RequiredGrantChecks("generic-asset", "can_delete")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete"}, checks)

	// Case-by-case priority layering: higher-priority can_export vs lower
	// can_comment vs independent side relation can_audit.
	checks, err = insp.RequiredGrantChecks("report", "can_export")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_export"}, checks)

	checks, err = insp.RequiredGrantChecks("report", "can_comment")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)

	checks, err = insp.RequiredGrantChecks("report", "can_audit")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit", "can_audit"}, checks)

	// Temporary */group checks its relation directly as-is.
	checks, err = insp.RequiredGrantChecks("support/group", "member")
	require.NoError(t, err)
	assert.Equal(t, []string{"member"}, checks)

	// Core primitives remain excluded; group is now a manageable resource type.
	assert.True(t, insp.IsAssignable("group", "can_edit"))
	assert.False(t, insp.IsAssignable("service", "can_edit"))
	checks, err = insp.RequiredGrantChecks("group", "can_edit")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)
	_, err = insp.RequiredGrantChecks("service", "can_edit")
	assert.Error(t, err)
}

func TestModelInspector_ConcentricExpansion(t *testing.T) {
	insp := compileTestModel(t)

	// can_view expands across the concentric chain can_view/can_edit/can_delete.
	expanded, err := insp.ExpandPermissionType("tenant", "can_view", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, expanded)

	// can_edit expands to can_edit and higher relations (can_delete).
	expanded, err = insp.ExpandPermissionType("tenant", "can_edit", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete", "can_edit"}, expanded)

	// exact=true returns the literal relation only.
	exact, err := insp.ExpandPermissionType("tenant", "can_view", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_view"}, exact)
}

func TestModelInspector_Validation(t *testing.T) {
	insp := compileTestModel(t)

	assert.True(t, insp.IsAssignable("generic-asset", "can_edit"))
	assert.True(t, insp.IsAssignable("tenant", "can_edit"))
	assert.False(t, insp.IsAssignable("unknown-type", "can_edit"))
	assert.False(t, insp.IsAssignable("tenant", "unknown-rel"))
	assert.False(t, insp.IsAssignable("support/feature", "can_access"))

	_, err := insp.ExpandPermissionType("unknown-type", "can_edit", false)
	assert.Error(t, err)

	_, err = insp.ExpandPermissionType("tenant", "unknown-rel", false)
	assert.Error(t, err)
}

func TestModelInspector_SubjectKindAssignability(t *testing.T) {
	insp := compileTestModel(t)

	// Temporary support/group accepts direct users, not role#assignee.
	assert.True(t, insp.IsAssignable("support/group", "member", "user"))
	assert.False(t, insp.IsAssignable("support/group", "member", "role"))

	// Core primitives and non-standardized types are excluded.
	assert.False(t, insp.IsAssignable("role", "assignee", "user"))
	assert.False(t, insp.IsAssignable("group", "member", "user"))
	assert.False(t, insp.IsAssignable("service", "can_access", "user"))
	assert.False(t, insp.IsAssignable("support/feature", "can_access", "user"))

	catalog := insp.AssignableCatalog("")
	assert.NotContains(t, catalog, "role")
	assert.NotContains(t, catalog, "group")
	assert.NotContains(t, catalog, "service")
	assert.NotContains(t, catalog, "support/feature")
	assert.Contains(t, catalog, "support/group")
}

func TestModelInspector_UnrelatedTupleToUsersetIsLazy(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type group
  relations
    define member: [user]

type role
  relations
    define assignee: [user, group#member]

type folder
  relations
    define can_edit: [user]

type document
  relations
    define parent: [folder]
    define can_edit: [user]
    define inherited: can_edit from parent
`)

	// The unrelated "from" relation must not prevent construction or affect
	// relations that do not use it.
	catalog := insp.AssignableCatalog("document")
	require.Contains(t, catalog, "document")
	assert.Equal(t, []string{"can_edit"}, catalog["document"])

	expanded, err := insp.ExpandPermissionType("document", "can_edit", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, expanded)

	// Resolving the relation that actually uses tupleToUserset fails.
	_, err = insp.ExpandPermissionType("document", "inherited", false)
	assert.ErrorContains(t, err, "tupleToUserset")

	expandedAll, err := insp.ExpandPermissionTypeAll("can_edit")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{
		{ResourceType: "document", Relations: []string{"can_edit"}},
		{ResourceType: "folder", Relations: []string{"can_edit"}},
	}, expandedAll)

	_, err = insp.ExpandPermissionTypeAll("inherited")
	assert.ErrorContains(t, err, "tupleToUserset")
}

func TestModelInspector_GroupOnlyStoredRelationInConcentricExpansion(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type group
  relations
    define member: [user]

type role
  relations
    define assignee: [user, group#member]

type document
  relations
    define can_edit: [user, role#assignee] or admin_group
    define admin_group: [group#member]
`)

	// admin_group is stored through group#member, so concentric expansion
	// includes it even though it cannot be assigned directly to a user or role.
	expanded, err := insp.ExpandPermissionType("document", "can_edit", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"admin_group", "can_edit"}, expanded)

	// The catalog only exposes relations assignable to a user or role.
	catalog := insp.AssignableCatalog("document")
	require.Contains(t, catalog, "document")
	assert.Equal(t, []string{"can_edit"}, catalog["document"])
	assert.False(t, insp.IsAssignable("document", "admin_group"))
	assert.False(t, insp.IsAssignable("document", "admin_group", "user"))
	assert.False(t, insp.IsAssignable("document", "admin_group", "role"))

	expandedAll, err := insp.ExpandPermissionTypeAll("can_edit")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{{ResourceType: "document", Relations: []string{"admin_group", "can_edit"}}}, expandedAll)
}

func TestModelInspector_IntersectionRejectedForManagedExpansion(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type document
  relations
    define can_view: [user]
    define can_edit: [user]
    define both: can_view and can_edit
`)

	_, err := insp.ExpandPermissionType("document", "both", false)
	assert.ErrorContains(t, err, "intersection")

	_, err = insp.ExpandPermissionTypeAll("both")
	assert.ErrorContains(t, err, "intersection")

	// An unrelated intersection does not affect supported relations.
	expanded, err := insp.ExpandPermissionType("document", "can_edit", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, expanded)
}

func TestModelInspector_DifferenceRejectedForManagedExpansion(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type document
  relations
    define can_edit: [user]
    define blocked: [user]
    define visible: can_edit but not blocked
`)

	_, err := insp.ExpandPermissionType("document", "visible", false)
	assert.ErrorContains(t, err, "difference")

	_, err = insp.ExpandPermissionTypeAll("visible")
	assert.ErrorContains(t, err, "difference")

	// An unrelated difference does not affect supported relations.
	expanded, err := insp.ExpandPermissionType("document", "can_edit", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, expanded)
}

func TestModelInspector_ExpandPermissionTypeAll(t *testing.T) {
	insp := compileTestModel(t)

	tests := []struct {
		name           string
		permissionType string
		want           []TypeRelations
		wantErr        bool
	}{
		{
			name:           "can_edit across manageable resource types",
			permissionType: "can_edit",
			want: []TypeRelations{
				{ResourceType: "generic-asset", Relations: []string{"can_delete", "can_edit"}},
				{ResourceType: "tenant", Relations: []string{"can_delete", "can_edit"}},
			},
		},
		{
			name:           "concentric can_view across manageable resource types",
			permissionType: "can_view",
			want: []TypeRelations{
				{ResourceType: "generic-asset", Relations: []string{"can_delete", "can_edit", "can_view"}},
				{ResourceType: "tenant", Relations: []string{"can_delete", "can_edit", "can_view"}},
			},
		},
		{
			name:           "excludes non-manageable core role type",
			permissionType: "assignee",
			wantErr:        true,
		},
		{
			name:           "scoped */group member relation excludes non-manageable core group",
			permissionType: "member",
			want: []TypeRelations{
				{ResourceType: "support/group", Relations: []string{"member"}},
			},
		},
		{
			name:           "unknown relation",
			permissionType: "missing",
			wantErr:        true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := insp.ExpandPermissionTypeAll(tt.permissionType)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestModelInspector_ExpandPermissionTypeAll_IsolatesTypesAndSkipsNonManageable(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type unstandardized
  relations
    define parent: [doc-a]
    define can_view: can_view from parent

type doc-a
  relations
    define approve: [user]
    define can_edit: [user] or approve
    define can_view: [user] or can_edit

type doc-b
  relations
    define approve: [user]
    define can_edit: [user]
    define can_view: [user] or can_edit
`)
	got, err := insp.ExpandPermissionTypeAll("can_edit")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{
		{ResourceType: "doc-a", Relations: []string{"approve", "can_edit"}},
		{ResourceType: "doc-b", Relations: []string{"can_edit"}},
	}, got)

	// Non-manageable unstandardized type with tupleToUserset can_view does not break manageable expansion.
	gotView, err := insp.ExpandPermissionTypeAll("can_view")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{
		{ResourceType: "doc-a", Relations: []string{"approve", "can_edit", "can_view"}},
		{ResourceType: "doc-b", Relations: []string{"can_edit", "can_view"}},
	}, gotView)
}

func TestModelInspector_ExcludesWildcardAndConditionedDirectTypes(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type role
  relations
    define assignee: [user]

type doc
  relations
    define can_edit: [user, role#assignee]
    define can_view_public: [user:*]
    define can_temp: [user with non_expired_grant]
    define can_cond_role: [role#assignee with non_expired_grant]
    define can_direct: [user, user:*]

condition non_expired_grant(current_time: timestamp) {
  current_time > timestamp("2020-01-01T00:00:00Z")
}
`)
	catalog := insp.AssignableCatalog("doc")
	assert.Equal(t, []string{"can_direct", "can_edit"}, catalog["doc"])
	assert.False(t, insp.IsAssignable("doc", "can_view_public"))
	assert.False(t, insp.IsAssignable("doc", "can_temp"))
	assert.False(t, insp.IsAssignable("doc", "can_cond_role"))
	assert.True(t, insp.IsAssignable("doc", "can_direct"))
}

func TestModelInspector_ManageableCoreGroupCatalogAndExpansion(t *testing.T) {
	insp := compileModel(t, `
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
`)

	catalog := insp.AssignableCatalog("group")
	require.Contains(t, catalog, "group")
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, catalog["group"])
	assert.False(t, insp.IsAssignable("group", "member"))
	assert.False(t, insp.IsAssignable("group", "member", "user"))
	assert.True(t, insp.IsAssignable("group", "can_view", "role"))

	checks, err := insp.RequiredGrantChecks("group", "can_view")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)
	_, err = insp.RequiredGrantChecks("group", "member")
	require.Error(t, err)

	expanded, err := insp.ExpandPermissionType("group", "can_view", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, expanded)
	exact, err := insp.ExpandPermissionType("group", "can_view", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_view"}, exact)

	expandedAll, err := insp.ExpandPermissionTypeAll("can_view")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{{ResourceType: "group", Relations: []string{"can_delete", "can_edit", "can_view"}}}, expandedAll)
}

func TestModelInspector_ManageableRoleExcludesAssignee(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type group
  relations
    define member: [user]

type role
  relations
    define assignee: [user, group#member]
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user, role#assignee] or can_edit or assignee
`)

	catalog := insp.AssignableCatalog("role")
	require.Contains(t, catalog, "role")
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, catalog["role"])
	assert.False(t, insp.IsAssignable("role", "assignee"))
	assert.False(t, insp.IsAssignable("role", "assignee", "user"))
	assert.True(t, insp.IsAssignable("role", "can_view", "role"))
	assert.True(t, insp.IsAssignable("role", "can_edit", "user"))

	checks, err := insp.RequiredGrantChecks("role", "can_view")
	require.NoError(t, err)
	assert.Equal(t, []string{"can_edit"}, checks)
	_, err = insp.RequiredGrantChecks("role", "assignee")
	require.Error(t, err)

	expanded, err := insp.ExpandPermissionType("role", "can_view", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, expanded)
	exact, err := insp.ExpandPermissionType("role", "can_view", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_view"}, exact)

	expandedAll, err := insp.ExpandPermissionTypeAll("can_view")
	require.NoError(t, err)
	assert.Equal(t, []TypeRelations{{ResourceType: "role", Relations: []string{"can_delete", "can_edit", "can_view"}}}, expandedAll)
}
