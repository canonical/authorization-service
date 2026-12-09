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
    define assignee: [user with tenant_match, group#member with tenant_match]

type generic-asset
  relations
    define viewer: [user with tenant_match, role#assignee] or editor
    define editor: [user with tenant_match, role#assignee]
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

condition tenant_match(tenant_enabled: bool, tenant: string, user_tenant: string) {
  !tenant_enabled || tenant == "" || tenant == user_tenant
}
`

func compileTestModel(t *testing.T) *ModelInspector {
	t.Helper()
	parsed, err := transformer.TransformDSLToProto(testModelFGA)
	require.NoError(t, err, "failed to compile test authorization model")
	insp, err := NewModelInspector(parsed)
	require.NoError(t, err, "failed to build ModelInspector from test model")
	return insp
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

func TestModelInspector_TenantMatchDetection(t *testing.T) {
	insp := compileTestModel(t)

	// role#assignee declares tenant_match on user and group#member.
	assert.True(t, insp.RequiresTenantMatch("role", "assignee"))

	// generic-asset direct user relations declare tenant_match.
	assert.True(t, insp.RequiresTenantMatch("generic-asset", "viewer"))
	assert.True(t, insp.RequiresTenantMatch("generic-asset", "editor"))

	// group#member is unconditioned.
	assert.False(t, insp.RequiresTenantMatch("group", "member"))

	// tenant relations are unconditioned.
	assert.False(t, insp.RequiresTenantMatch("tenant", "can_view"))

	// Unknown types/relations return false.
	assert.False(t, insp.RequiresTenantMatch("unknown-type", "assignee"))
	assert.False(t, insp.RequiresTenantMatch("role", "unknown-rel"))
}
