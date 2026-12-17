// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func TestSeedFile_UnmarshalBackfill(t *testing.T) {
	t.Run("snake_case backfill keys", func(t *testing.T) {
		raw := `
version: "1"
service: support
revision: "2026.12.01.1"
rules:
  - method: GET
    match: /support/tickets/{id}
    tuples:
      - user_resource_type: user
        permission: can_view
        object_resource_type: support/ticket
        object_resource_id: "{id}"
backfill:
  - object_resource_type: support/ticket
    role_types:
      admin:
        - can_delete
      editor:
        - can_edit
      viewer:
        - can_view
`
		var sf SeedFile
		require.NoError(t, yaml.Unmarshal([]byte(raw), &sf))
		require.Len(t, sf.Backfill, 1)
		assert.Equal(t, "support/ticket", sf.Backfill[0].ObjectResourceType)
		assert.Equal(t, map[string][]string{
			"admin":  {"can_delete"},
			"editor": {"can_edit"},
			"viewer": {"can_view"},
		}, sf.Backfill[0].RoleTypes)
	})

	t.Run("camelCase backfill keys", func(t *testing.T) {
		raw := `
version: "1"
service: support
revision: "2026.12.01.1"
rules:
  - method: GET
    match: /support/tickets/{id}
    tuples:
      - userResourceType: user
        permission: can_view
        objectResourceType: support/ticket
        objectResourceId: "{id}"
backfill:
  - objectResourceType: support/ticket
    roleTypes:
      admin:
        - can_delete
        - can_grant
      viewer:
        - can_view
`
		var sf SeedFile
		require.NoError(t, yaml.Unmarshal([]byte(raw), &sf))
		require.Len(t, sf.Backfill, 1)
		assert.Equal(t, "support/ticket", sf.Backfill[0].ObjectResourceType)
		assert.Equal(t, map[string][]string{
			"admin":  {"can_delete", "can_grant"},
			"viewer": {"can_view"},
		}, sf.Backfill[0].RoleTypes)
	})

	t.Run("omitted backfill leaves slice nil", func(t *testing.T) {
		raw := `
version: "1"
service: support
revision: "2026.12.01.1"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: user
        permission: can_access
        object_resource_type: support/feature
        object_resource_id: kb
`
		var sf SeedFile
		require.NoError(t, yaml.Unmarshal([]byte(raw), &sf))
		assert.Nil(t, sf.Backfill)
	})

	t.Run("camelCase takes precedence over snake_case when both provided", func(t *testing.T) {
		raw := `
objectResourceType: support/camel
object_resource_type: support/snake
roleTypes:
  viewer:
    - can_view
role_types:
  admin:
    - can_delete
`
		var b SeedBackfill
		require.NoError(t, yaml.Unmarshal([]byte(raw), &b))
		assert.Equal(t, "support/camel", b.ObjectResourceType)
		assert.Equal(t, map[string][]string{"viewer": {"can_view"}}, b.RoleTypes)
	})

	t.Run("invalid backfill YAML returns error", func(t *testing.T) {
		raw := `
backfill:
  - object_resource_type: support/ticket
    role_types: "not-a-map"
`
		var sf SeedFile
		err := yaml.Unmarshal([]byte(raw), &sf)
		assert.Error(t, err)
	})
}
