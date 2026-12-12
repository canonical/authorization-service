// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"testing"

	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testModel mirrors the relevant parts of the compiled core + service models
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

type generic-asset
  relations
    define viewer: [user, role#assignee] or editor
    define editor: [user, role#assignee]
    define can_grant: editor

type tenant
  relations
    define can_delete: [user, group#member, role#assignee]
    define can_edit: [user, group#member, role#assignee] or can_delete
    define can_view: [user, group#member, role#assignee] or can_edit
    define can_grant: can_delete

type support/group
  relations
    define member: [user]

type support/feature
  relations
    define can_administer: [user, role#assignee, support/group#member]
    define can_access: [user, support/group#member] or can_administer
    define can_grant: can_administer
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

	// generic-asset: viewer/editor are directly assignable; can_grant is computed-only.
	catalog := insp.AssignableCatalog("generic-asset")
	require.Contains(t, catalog, "generic-asset")
	assert.ElementsMatch(t, []string{"editor", "viewer"}, catalog["generic-asset"])
	assert.NotContains(t, catalog["generic-asset"], "can_grant")

	// tenant: can_delete/can_edit/can_view are assignable; can_grant is computed-only.
	catalog = insp.AssignableCatalog("tenant")
	require.Contains(t, catalog, "tenant")
	assert.ElementsMatch(t, []string{"can_delete", "can_edit", "can_view"}, catalog["tenant"])
	assert.NotContains(t, catalog["tenant"], "can_grant")

	// Unfiltered catalog includes multiple types.
	all := insp.AssignableCatalog("")
	assert.Contains(t, all, "generic-asset")
	assert.Contains(t, all, "tenant")
}

func TestModelInspector_CanGrantExpansion(t *testing.T) {
	insp := compileTestModel(t)

	// can_grant on generic-asset expands to editor.
	expanded, err := insp.ExpandPermissionType("generic-asset", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"editor"}, expanded)

	// can_grant on tenant expands to can_delete.
	expanded, err = insp.ExpandPermissionType("tenant", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete"}, expanded)

	// can_grant on support/feature expands to can_administer.
	expanded, err = insp.ExpandPermissionType("support/feature", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_administer"}, expanded)
}

func TestModelInspector_ConcentricExpansion(t *testing.T) {
	insp := compileTestModel(t)

	// can_view expands across the concentric chain can_view/can_edit/can_delete.
	expanded, err := insp.ExpandPermissionType("tenant", "can_view", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_delete", "can_edit", "can_view"}, expanded)

	// exact=true returns the literal relation only.
	exact, err := insp.ExpandPermissionType("tenant", "can_view", true)
	require.NoError(t, err)
	assert.Equal(t, []string{"can_view"}, exact)
}

func TestModelInspector_Validation(t *testing.T) {
	insp := compileTestModel(t)

	assert.True(t, insp.IsAssignable("generic-asset", "editor"))
	assert.True(t, insp.IsAssignable("tenant", "can_edit"))
	assert.False(t, insp.IsAssignable("generic-asset", "can_grant"), "computed-only alias is not assignable")
	assert.False(t, insp.IsAssignable("unknown-type", "editor"))
	assert.False(t, insp.IsAssignable("tenant", "unknown-rel"))

	_, err := insp.ExpandPermissionType("unknown-type", "editor", false)
	assert.Error(t, err)

	_, err = insp.ExpandPermissionType("tenant", "unknown-rel", false)
	assert.Error(t, err)
}

func TestModelInspector_SubjectKindAssignability(t *testing.T) {
	insp := compileTestModel(t)

	// can_access accepts a direct user but not role:assignee.
	assert.True(t, insp.IsAssignable("support/feature", "can_access", "user"))
	assert.False(t, insp.IsAssignable("support/feature", "can_access", "role"))

	// Types without can_grant are not grantable and are excluded from catalog.
	assert.False(t, insp.IsAssignable("role", "assignee", "user"))
	catalog := insp.AssignableCatalog("")
	assert.NotContains(t, catalog, "role")
	assert.NotContains(t, catalog, "group")
	assert.NotContains(t, catalog, "support/group")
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
    define viewer: [user]

type document
  relations
    define parent: [folder]
    define viewer: [user]
    define inherited: viewer from parent
    define can_grant: viewer
`)

	// The unrelated "from" relation must not prevent construction or affect
	// relations that do not use it.
	catalog := insp.AssignableCatalog("document")
	require.Contains(t, catalog, "document")
	assert.Equal(t, []string{"viewer"}, catalog["document"])

	expanded, err := insp.ExpandPermissionType("document", "viewer", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"viewer"}, expanded)

	expanded, err = insp.ExpandPermissionType("document", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"viewer"}, expanded)

	// Resolving the relation that actually uses tupleToUserset fails.
	_, err = insp.ExpandPermissionType("document", "inherited", false)
	assert.ErrorContains(t, err, "tupleToUserset")

	expanded, err = insp.ExpandPermissionTypeAll("viewer")
	require.NoError(t, err)
	assert.Equal(t, []string{"viewer"}, expanded)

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
    define viewer: [user, role#assignee] or editor
    define editor: [group#member]
    define can_grant: viewer
`)

	// editor is stored through group#member, so concentric expansion includes
	// it even though it cannot be assigned directly to a user or role.
	expanded, err := insp.ExpandPermissionType("document", "viewer", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"editor", "viewer"}, expanded)

	expanded, err = insp.ExpandPermissionType("document", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"editor", "viewer"}, expanded)

	// The catalog only exposes relations assignable to a user or role.
	catalog := insp.AssignableCatalog("document")
	require.Contains(t, catalog, "document")
	assert.Equal(t, []string{"viewer"}, catalog["document"])
	assert.False(t, insp.IsAssignable("document", "editor"))
	assert.False(t, insp.IsAssignable("document", "editor", "user"))
	assert.False(t, insp.IsAssignable("document", "editor", "role"))

	expanded, err = insp.ExpandPermissionTypeAll("viewer")
	require.NoError(t, err)
	assert.Equal(t, []string{"editor", "viewer"}, expanded)
}

func TestModelInspector_IntersectionRejectedForManagedExpansion(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type document
  relations
    define viewer: [user]
    define editor: [user]
    define both: viewer and editor
    define can_grant: viewer
`)

	_, err := insp.ExpandPermissionType("document", "both", false)
	assert.ErrorContains(t, err, "intersection")

	_, err = insp.ExpandPermissionTypeAll("both")
	assert.ErrorContains(t, err, "intersection")

	// An unrelated intersection does not affect supported relations.
	expanded, err := insp.ExpandPermissionType("document", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"viewer"}, expanded)
}

func TestModelInspector_DifferenceRejectedForManagedExpansion(t *testing.T) {
	insp := compileModel(t, `
model
  schema 1.1

type user

type document
  relations
    define viewer: [user]
    define blocked: [user]
    define visible: viewer but not blocked
    define can_grant: viewer
`)

	_, err := insp.ExpandPermissionType("document", "visible", false)
	assert.ErrorContains(t, err, "difference")

	_, err = insp.ExpandPermissionTypeAll("visible")
	assert.ErrorContains(t, err, "difference")

	// An unrelated difference does not affect supported relations.
	expanded, err := insp.ExpandPermissionType("document", "can_grant", false)
	require.NoError(t, err)
	assert.Equal(t, []string{"viewer"}, expanded)
}

func TestModelInspector_ExpandPermissionTypeAll(t *testing.T) {
	insp := compileTestModel(t)

	tests := []struct {
		name           string
		permissionType string
		want           []string
		wantErr        bool
	}{
		{
			name:           "can_grant across resource types",
			permissionType: "can_grant",
			want:           []string{"can_administer", "can_delete", "editor"},
		},
		{
			name:           "concentric relation across resource types",
			permissionType: "can_view",
			want:           []string{"can_delete", "can_edit", "can_view"},
		},
		{
			name:           "relation on type without can_grant",
			permissionType: "assignee",
			want:           []string{"assignee"},
		},
		{
			name:           "group member relations across types",
			permissionType: "member",
			want:           []string{"member"},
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
