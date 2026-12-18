// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/authz/model"
	modelrules "github.com/canonical/authorization-service/internal/model/rules"
)

func baseValidModelFS() fstest.MapFS {
	return fstest.MapFS{
		"fga.mod": &fstest.MapFile{
			Data: []byte("schema: \"1.2\"\ncontents:\n  - core/core.fga\n  - services/support/support.fga\n"),
		},
		"core/core.fga": &fstest.MapFile{
			Data: []byte("module core\n\ntype user\n\ntype role\n  relations\n    define assignee: [user]\n"),
		},
		"services/support/support.fga": &fstest.MapFile{
			Data: []byte("module support\n\ntype support/feature\n  relations\n    define can_access: [user]\n"),
		},
		"services/support/rules.yaml": &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "2026.11.01.1"
rules:
  - method: GET
    match: /support/api
    priority: 100
    tuples:
      - user_resource_type: user
        permission: can_access
        object_resource_type: support/feature
        object_resource_id: kb
`),
		},
	}
}

func TestValidateModelAndRulesFS_EmbeddedModelFS(t *testing.T) {
	err := ValidateModelAndRulesFS(model.ModelFS, nil)
	assert.NoError(t, err)
}

func TestValidateModelAndRulesFS_ValidMapFS(t *testing.T) {
	err := ValidateModelAndRulesFS(baseValidModelFS(), nil)
	assert.NoError(t, err)
}

func TestValidateModelAndRulesFS_InvalidFGAMod(t *testing.T) {
	fsys := baseValidModelFS()
	fsys["fga.mod"] = &fstest.MapFile{Data: []byte("not valid mod yaml: [")}

	err := ValidateModelAndRulesFS(fsys, nil)
	assert.ErrorContains(t, err, "failed to parse fga.mod")
}

func TestValidateModelAndRulesFS_BrokenFGASyntax(t *testing.T) {
	fsys := baseValidModelFS()
	fsys["services/support/support.fga"] = &fstest.MapFile{Data: []byte("module support\nthis is not valid fga syntax")}

	err := ValidateModelAndRulesFS(fsys, nil)
	assert.ErrorContains(t, err, "failed to compile modular files to model")
}

func TestValidateModelAndRulesFS_OrphanFGAFile(t *testing.T) {
	fsys := baseValidModelFS()
	fsys["services/orphan/orphan.fga"] = &fstest.MapFile{Data: []byte("module orphan\n\ntype orphan/item\n")}

	err := ValidateModelAndRulesFS(fsys, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, `orphan .fga module file "services/orphan/orphan.fga" is not listed in fga.mod`)
}

func TestValidateModelAndRulesFS_CrossCheckErrors(t *testing.T) {
	t.Run("unknown objectResourceType", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: user
        permission: can_access
        object_resource_type: support/nonexistent
        object_resource_id: kb
`),
		}

		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `objectResourceType "support/nonexistent" is not defined in the OpenFGA model`)
	})

	t.Run("unknown userResourceType", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: ghost
        permission: can_access
        object_resource_type: support/feature
        object_resource_id: kb
`),
		}

		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `userResourceType "ghost" is not defined in the OpenFGA model`)
	})

	t.Run("unknown permission on valid objectResourceType", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: user
        permission: can_fly
        object_resource_type: support/feature
        object_resource_id: kb
`),
		}

		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `permission "can_fly" is not defined on type "support/feature"`)
	})

	t.Run("3-segment multitenant objectResourceType is rejected after multitenancy removal", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: user
        permission: can_access
        object_resource_type: tenantX/support/feature
        object_resource_id: kb
`),
		}

		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "is not defined in the OpenFGA model")
	})

	t.Run("disallowed userResourceType for permission is rejected by model metadata", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["core/core.fga"] = &fstest.MapFile{
			Data: []byte("module core\n\ntype user\n\ntype group\n  relations\n    define member: [user]\n\ntype role\n  relations\n    define assignee: [user, group#member]\n"),
		}
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/feature\n  relations\n    define can_access: [user, role#assignee]\n"),
		}
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/api
    tuples:
      - user_resource_type: group
        permission: can_access
        object_resource_type: support/feature
        object_resource_id: kb
`),
		}

		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `userResourceType "group" is not an allowed subject type for permission "can_access" on type "support/feature"`)
	})

	t.Run("leading-slash 3-segment type does not falsely resolve via fallback", func(t *testing.T) {
		fsys := baseValidModelFS()
		authModel, _, err := CompileModularModelFromFS(fsys)
		require.NoError(t, err)

		err = CrossValidateRulesWithModel(authModel, []modelrules.SeedFile{
			{
				Service:  "support",
				FilePath: "services/support/rules.yaml",
				Rules: []modelrules.SeedRule{
					{
						Method: "GET",
						Match:  "/support/api",
						Tuples: []modelrules.SeedTuple{
							{
								UserResourceType:   "user",
								Permission:         "can_access",
								ObjectResourceType: "/support/feature",
								ObjectResourceId:   "kb",
							},
						},
					},
				},
			},
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, `objectResourceType "/support/feature" is not defined in the OpenFGA model`)
	})
}

func TestFindOrphanFGAFiles_NilModFile(t *testing.T) {
	orphans, err := FindOrphanFGAFiles(baseValidModelFS(), nil)
	assert.Nil(t, orphans)
	assert.ErrorContains(t, err, "modFile cannot be nil")
}

func TestValidateModelAndRulesFS_PreservesOrphanErrorOnInvalidYAML(t *testing.T) {
	fsys := baseValidModelFS()
	fsys["services/orphan/orphan.fga"] = &fstest.MapFile{Data: []byte("module orphan\n\ntype orphan/item\n")}
	fsys["services/support/rules.yaml"] = &fstest.MapFile{Data: []byte("version: [broken yaml")}

	err := ValidateModelAndRulesFS(fsys, nil)
	require.Error(t, err)
	assert.ErrorContains(t, err, `orphan .fga module file "services/orphan/orphan.fga" is not listed in fga.mod`)
	assert.ErrorContains(t, err, "failed to parse YAML")
}

func TestValidateModelAndRulesFS_BackfillCrossCheck(t *testing.T) {
	baseBackfillFS := func() fstest.MapFS {
		return fstest.MapFS{
			"fga.mod": &fstest.MapFile{
				Data: []byte("schema: \"1.2\"\ncontents:\n  - core/core.fga\n  - services/support/support.fga\n"),
			},
			"core/core.fga": &fstest.MapFile{
				Data: []byte("module core\n\ntype user\n\ntype role\n  relations\n    define assignee: [user]\n"),
			},
			"services/support/support.fga": &fstest.MapFile{
				Data: []byte(`module support

type support/ticket
  relations
    define can_delete: [user, role#assignee]
    define can_edit: [user, role#assignee] or can_delete
    define can_view: [user] or can_edit
    define can_grant: can_delete
    define bare_role: [role]
`),
			},
			"services/support/rules.yaml": &fstest.MapFile{
				Data: []byte(`version: "1"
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
`),
			},
		}
	}

	t.Run("valid backfill with role#assignee relations passes", func(t *testing.T) {
		assert.NoError(t, ValidateModelAndRulesFS(baseBackfillFS(), nil))
	})

	t.Run("missing backfill objectResourceType fails", func(t *testing.T) {
		fsys := baseBackfillFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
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
  - object_resource_type: support/missing
    role_types:
      admin:
        - can_delete
`),
		}
		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `objectResourceType "support/missing" is not defined in the OpenFGA model`)
	})

	t.Run("nonexistent relation in backfill fails", func(t *testing.T) {
		fsys := baseBackfillFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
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
        - can_fly
`),
		}
		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `relation "can_fly" is not defined on type "support/ticket"`)
	})

	t.Run("relation without role#assignee fails (user-only, computed-only, bare role)", func(t *testing.T) {
		for _, rel := range []string{"can_view", "can_grant", "bare_role"} {
			fsys := baseBackfillFS()
			fsys["services/support/rules.yaml"] = &fstest.MapFile{
				Data: []byte(`version: "1"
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
      viewer:
        - ` + rel + `
`),
			}
			err := ValidateModelAndRulesFS(fsys, nil)
			require.Error(t, err, "expected relation %q to fail role#assignee check", rel)
			assert.ErrorContains(t, err, `does not accept role#assignee`)
		}
	})

	t.Run("3-segment backfill objectResourceType is rejected", func(t *testing.T) {
		fsys := baseBackfillFS()
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte(`version: "1"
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
  - object_resource_type: tenantX/support/ticket
    role_types:
      admin:
        - can_delete
`),
		}
		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "tenantX/support/ticket")
	})

	t.Run("duplicate backfill ownership across two services fails", func(t *testing.T) {
		fsys := fstest.MapFS{
			"fga.mod": &fstest.MapFile{
				Data: []byte("schema: \"1.2\"\ncontents:\n  - core/core.fga\n  - services/asset-service/asset-service.fga\n  - services/support/support.fga\n"),
			},
			"core/core.fga": &fstest.MapFile{
				Data: []byte("module core\n\ntype user\n\ntype role\n  relations\n    define assignee: [user]\n"),
			},
			"services/asset-service/asset-service.fga": &fstest.MapFile{
				Data: []byte(`module asset-service

type generic-asset
  relations
    define can_delete: [user, role#assignee]
    define can_view: [user, role#assignee] or can_delete
`),
			},
			"services/support/support.fga": &fstest.MapFile{
				Data: []byte(`module support

type support/ticket
  relations
    define can_view: [user, role#assignee]
`),
			},
			"services/asset-service/rules.yaml": &fstest.MapFile{
				Data: []byte(`version: "1"
service: asset-service
revision: "1.0"
rules:
  - method: GET
    match: /assets/{id}
    tuples:
      - user_resource_type: user
        permission: can_view
        object_resource_type: generic-asset
        object_resource_id: "{id}"
backfill:
  - object_resource_type: generic-asset
    role_types:
      viewer:
        - can_view
`),
			},
			"services/support/rules.yaml": &fstest.MapFile{
				Data: []byte(`version: "1"
service: support
revision: "1.0"
rules:
  - method: GET
    match: /support/tickets/{id}
    tuples:
      - user_resource_type: user
        permission: can_view
        object_resource_type: support/ticket
        object_resource_id: "{id}"
backfill:
  - object_resource_type: generic-asset
    role_types:
      admin:
        - can_delete
`),
			},
		}
		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `"generic-asset"`)
		assert.ErrorContains(t, err, `"support"`)
		assert.ErrorContains(t, err, `"asset-service"`)
	})

	t.Run("accepts hook-service extending core group type with backfill mapping", func(t *testing.T) {
		fsys := fstest.MapFS{
			"fga.mod": &fstest.MapFile{
				Data: []byte("schema: \"1.2\"\ncontents:\n  - core/core.fga\n  - services/hook-service/hook-service.fga\n"),
			},
			"core/core.fga": &fstest.MapFile{
				Data: []byte("module core\n\ntype user\n\ntype group\n  relations\n    define member: [user]\n\ntype role\n  relations\n    define assignee: [user, group#member]\n"),
			},
			"services/hook-service/hook-service.fga": &fstest.MapFile{
				Data: []byte("module hook-service\n\nextend type group\n  relations\n    define can_delete: [user, role#assignee]\n    define can_edit: [user, role#assignee] or can_delete\n    define can_view: [user, role#assignee] or can_edit or member\n"),
			},
			"services/hook-service/rules.yaml": &fstest.MapFile{
				Data: []byte(`version: "1"
service: hook-service
revision: "1.0"
rules:
  - method: GET
    match: /api/v0/authz/groups/{groupId}
    tuples:
      - user_resource_type: user
        permission: can_view
        object_resource_type: group
        object_resource_id: "{groupId}"
backfill:
  - object_resource_type: group
    role_types:
      admin:
        - can_delete
      editor:
        - can_edit
      viewer:
        - can_view
`),
			},
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))
	})
}

func TestValidateModelAndRulesFS_ModelDrivenSubjectTypes(t *testing.T) {
	t.Run("accepts user through per-app userset alone", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/group\n  relations\n    define member: [user]\n\ntype support/feature\n  relations\n    define can_access: [support/group#member]\n"),
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))
	})

	t.Run("accepts user through mixed direct and computed relation", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/group\n  relations\n    define member: [user]\n\ntype support/feature\n  relations\n    define can_administer: [user]\n    define can_access: [support/group#member] or can_administer\n"),
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))
	})

	t.Run("follows purely computed relation and rejects disallowed subject", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["core/core.fga"] = &fstest.MapFile{
			Data: []byte("module core\n\ntype user\n\ntype group\n  relations\n    define member: [user]\n"),
		}
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/feature\n  relations\n    define can_administer: [user]\n    define can_access: can_administer\n"),
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))

		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte("version: \"1\"\nservice: support\nrevision: \"1.0\"\nrules:\n  - method: GET\n    match: /support/api\n    tuples:\n      - user_resource_type: group\n        permission: can_access\n        object_resource_type: support/feature\n        object_resource_id: kb\n"),
		}
		err := ValidateModelAndRulesFS(fsys, nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, `userResourceType "group" is not an allowed subject type for permission "can_access" on type "support/feature"`)
	})

	t.Run("accepts wildcard-only and conditioned direct types", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["core/core.fga"] = &fstest.MapFile{
			Data: []byte("module core\n\ntype user\n\ncondition valid_grant(ok: bool) {\n  ok == true\n}\n"),
		}
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/feature\n  relations\n    define public_access: [user:*]\n    define can_access: [user with valid_grant]\n"),
		}
		fsys["services/support/rules.yaml"] = &fstest.MapFile{
			Data: []byte("version: \"1\"\nservice: support\nrevision: \"1.0\"\nrules:\n  - method: GET\n    match: /support/public\n    tuples:\n      - user_resource_type: user\n        permission: public_access\n        object_resource_type: support/feature\n        object_resource_id: kb\n  - method: GET\n    match: /support/cond\n    tuples:\n      - user_resource_type: user\n        permission: can_access\n        object_resource_type: support/feature\n        object_resource_id: kb\n"),
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))
	})

	t.Run("resolves tuple-to-userset and terminates on cyclic usersets", func(t *testing.T) {
		fsys := baseValidModelFS()
		fsys["services/support/support.fga"] = &fstest.MapFile{
			Data: []byte("module support\n\ntype support/group\n  relations\n    define member: [user, support/group#member]\n\ntype support/parent\n  relations\n    define can_view: [support/group#member]\n\ntype support/feature\n  relations\n    define parent: [support/parent]\n    define can_access: can_view from parent\n"),
		}
		assert.NoError(t, ValidateModelAndRulesFS(fsys, nil))
	})
}
