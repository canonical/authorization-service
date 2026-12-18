// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAuthorizationServiceRules_URIScopedCoverageAndBackfill(t *testing.T) {
	files, err := LoadSeedFiles(filepath.Join("..", "..", "..", "authz", "model", "services"))
	require.NoError(t, err)
	require.NoError(t, ValidateCrossFileBackfillOwnership(files))

	var matched int
	for _, sf := range files {
		require.NoError(t, ValidateSeedFile(sf), "seed file %s must validate", sf.FilePath)
		if sf.Service != "authorization-service" {
			continue
		}
		matched++

		expected := map[string]struct {
			objType string
			objID   string
			perm    string
		}{
			"GET /api/v1/roles/{role_id}":                        {objType: "role", objID: "{role_id}", perm: "can_view"},
			"GET /api/v1/roles/{role_id}/users":                  {objType: "role", objID: "{role_id}", perm: "can_view"},
			"GET /api/v1/roles/{role_id}/groups":                 {objType: "role", objID: "{role_id}", perm: "can_view"},
			"GET /api/v1/roles/{role_id}/permissions":            {objType: "role", objID: "{role_id}", perm: "can_view"},
			"POST /api/v1/roles/{role_id}/permissions":           {objType: "role", objID: "{role_id}", perm: "can_edit"},
			"DELETE /api/v1/roles/{role_id}/permissions":         {objType: "role", objID: "{role_id}", perm: "can_edit"},
			"DELETE /api/v1/roles/{role_id}":                     {objType: "role", objID: "{role_id}", perm: "can_delete"},
			"DELETE /api/v1/users/{user_id}/roles/{role_id}":     {objType: "role", objID: "{role_id}", perm: "can_edit"},
			"GET /api/v1/groups/{group_id}/permissions":          {objType: "group", objID: "{group_id}", perm: "can_view"},
			"GET /api/v1/groups/{group_id}/roles":                {objType: "group", objID: "{group_id}", perm: "can_view"},
			"POST /api/v1/groups/{group_id}/roles":               {objType: "group", objID: "{group_id}", perm: "can_edit"},
			"DELETE /api/v1/groups/{group_id}/roles/{role_id}":   {objType: "group", objID: "{group_id}", perm: "can_edit"},
		}

		require.Len(t, sf.Rules, len(expected))
		seen := make(map[string]bool, len(expected))
		for _, r := range sf.Rules {
			key := r.Method + " " + r.Match
			want, ok := expected[key]
			require.True(t, ok, "unexpected route in authorization-service/rules.yaml: %s", key)
			seen[key] = true
			require.Len(t, r.Tuples, 1)
			assert.Equal(t, "user", r.Tuples[0].UserResourceType)
			assert.Equal(t, want.objType, r.Tuples[0].ObjectResourceType)
			assert.Equal(t, want.objID, r.Tuples[0].ObjectResourceId)
			assert.Equal(t, want.perm, r.Tuples[0].Permission)
			// Explicitly guard against service:portal and static role:admin regressions.
			assert.NotEqual(t, "service", r.Tuples[0].ObjectResourceType)
			assert.NotEqual(t, "admin", r.Tuples[0].ObjectResourceId)
		}
		assert.Len(t, seen, len(expected))

		// Verify excluded non-public routes (#193) are absent.
		assert.False(t, seen["PUT /api/v1/roles/{role_id}"])
		assert.False(t, seen["GET /api/v1/operations/{operation_id}"])

		// Verify role backfill block.
		require.Len(t, sf.Backfill, 1)
		assert.Equal(t, "role", sf.Backfill[0].ObjectResourceType)
		assert.Equal(t, map[string][]string{
			"admin":  {"can_delete"},
			"editor": {"can_edit"},
			"viewer": {"can_view"},
		}, sf.Backfill[0].RoleTypes)
	}
	assert.Equal(t, 1, matched, "expected authorization-service/rules.yaml to be embedded")
}
