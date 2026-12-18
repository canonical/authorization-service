// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"context"
	"errors"
	"regexp"
	"testing"
	"testing/fstest"

	sq "github.com/Masterminds/squirrel"
	"github.com/jackc/pgx/v5"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

type mockDBClient struct {
	pgxmock.PgxPoolIface
}

func (m *mockDBClient) Builder() sq.StatementBuilderType {
	return sq.StatementBuilder.PlaceholderFormat(sq.Dollar)
}

func (m *mockDBClient) Ping(ctx context.Context) error {
	return m.PgxPoolIface.Ping(ctx)
}

func (m *mockDBClient) Close() {
	m.PgxPoolIface.Close()
}

func TestCompareRevision(t *testing.T) {
	testCases := []struct {
		a, b     string
		expected int // 1 if a > b, -1 if a < b, 0 if a == b
	}{
		{"2026.06.11.10", "2026.06.11.9", 1},
		{"2026.06.11.9", "2026.06.11.10", -1},
		{"2026-06-11-001", "2026.06.11.1", 0},
		{"rc2", "rc10", -1},
		{"RC-01", "rc.1", 0},
		{"1.0", "1", 0},
		{"1.0.0", "1", 0},
		{"1.0.1", "1", 1},
		{"1.0.0", "1.0.0-1", -1},
		{"1.0.0-1", "1.0.0-alpha", 1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"release-2026-rc2", "release-2026-rc1", 1},
		{"release_2026", "release-2025", 1},
		{"v1", "v2", -1},
		{"v1.12", "v1.3", 1},
	}

	for _, tc := range testCases {
		t.Run(tc.a+" vs "+tc.b, func(t *testing.T) {
			res := CompareRevision(tc.a, tc.b)
			assert.Equal(t, tc.expected, res)
		})
	}
}

func TestCompileMatch(t *testing.T) {
	testCases := []struct {
		match        string
		expectedSeg  int
		expectedPref string
		expectedReg  string
	}{
		{
			"/api/v1/groups/{groupId}",
			4,
			"/api/v1/groups/",
			`^/api/v1/groups/(?P<groupId>[^/]+)$`,
		},
		{
			"/api/v1/groups/{groupId}/members",
			5,
			"/api/v1/groups/",
			`^/api/v1/groups/(?P<groupId>[^/]+)/members$`,
		},
		{
			"/api/v1/groups/{groupId}/members/{memberId}",
			6,
			"/api/v1/groups/",
			`^/api/v1/groups/(?P<groupId>[^/]+)/members/(?P<memberId>[^/]+)$`,
		},
		{
			"/api/v1/admin/**",
			4,
			"/api/v1/admin/",
			`^/api/v1/admin/.*$`,
		},
		{
			"/api/v1/admin/reports",
			4,
			"/api/v1/admin/reports",
			`^/api/v1/admin/reports$`,
		},
		{
			"/{id}",
			1,
			"/",
			`^/(?P<id>[^/]+)$`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.match, func(t *testing.T) {
			cp, err := CompileMatch(tc.match)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedSeg, cp.SegmentCount)
			assert.Equal(t, tc.expectedPref, cp.StaticPrefix)
			assert.Equal(t, tc.expectedReg, cp.PathRegex)

			// verify it compiles to valid regexp
			_, err = regexp.Compile(cp.PathRegex)
			assert.NoError(t, err)
		})
	}
}

func TestValidateSeedFile(t *testing.T) {
	t.Run("valid file", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:     "1",
			Service:     "dummy",
			Revision:    "2026.07.24.1",
			Description: "Example rules",
			Rules: []rules.SeedRule{
				{
					Method:   "GET",
					Match:    "/api/v1/dummy/{dummy_id}",
					Priority: 100,
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "user",
							Permission:         "viewer",
							ObjectResourceType: "domainAdmin",
							ObjectResourceId:   "{dummy_id}",
						},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.NoError(t, err)
	})

	t.Run("missing revision fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version: "1",
			Service: "dummy",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "revision cannot be empty")
	})

	t.Run("invalid version fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "2",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "invalid version")
	})

	t.Run("invalid placeholder name fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v1/items/{item_id}",
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "user",
							Permission:         "view",
							ObjectResourceType: "item",
							ObjectResourceId:   "{wrong_id}", // does not exist in path
						},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "tuple objectResourceId \"{wrong_id}\" is invalid for match \"/api/v1/items/{item_id}\": no such capture group")
	})

	t.Run("duplicate rule fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
				{
					Method: "GET",
					Match:  "/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u2", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "duplicate rule GET:/api")
	})

	t.Run("duplicate tuple fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "duplicate tuple")
	})

	t.Run("wildcard not at the end fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v1/admin/**/reports", // wildcard not at the end
					Tuples: []rules.SeedTuple{
						{UserResourceType: "u", Permission: "p", ObjectResourceType: "o", ObjectResourceId: "id"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, "rule match \"/api/v1/admin/**/reports\" is invalid: wildcard '**' must be terminal")
	})

	t.Run("wildcard only with non-static objectResourceId fails", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v1/admin/**",
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "u",
							Permission:         "p",
							ObjectResourceType: "o",
							ObjectResourceId:   "{some_id}", // non-static, but no identifiers exist in path
						},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		require.Error(t, err)
		var ve *ValidationErrors
		require.ErrorAs(t, err, &ve)
		assert.Len(t, ve.Errors, 1)
		assert.ErrorContains(t, err, "tuple objectResourceId \"{some_id}\" is invalid for match \"/api/v1/admin/**\": dynamic objectResourceId requires at least one named placeholder in the path")
	})

	t.Run("wildcard only with static objectResourceId passes", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "dummy",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v1/admin/**",
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "u",
							Permission:         "p",
							ObjectResourceType: "o",
							ObjectResourceId:   "id", // static, perfectly valid
						},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.NoError(t, err)
	})

	t.Run("whitespace in match path fails", func(t *testing.T) {
		for _, badMatch := range []string{"/api/v1/my path", "/api/v1/my\tpath", "/api/v1/trailing "} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "dummy",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  badMatch,
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "viewer", ObjectResourceType: "domainAdmin", ObjectResourceId: "id"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			assert.ErrorContains(t, err, "whitespace is not allowed")
		}
	})

	t.Run("scoped 2-segment resource type matching service passes", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "support",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/support/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
					},
				},
			},
		}
		assert.NoError(t, ValidateSeedFile(sf))
	})

	t.Run("scoped 3-segment multitenant resource type is rejected after multitenancy removal", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "support",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/support/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "tenantX/support/feature", ObjectResourceId: "kb"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		assert.ErrorContains(t, err, `must be <type> or <service>/<type>`)
	})

	t.Run("cross-service scoped resource types fail", func(t *testing.T) {
		for _, badType := range []string{"billing/invoice"} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "support",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  "/support/api",
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "can_access", ObjectResourceType: badType, ObjectResourceId: "kb"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			assert.ErrorContains(t, err, `scoped namespace "billing" does not match service "support"`)
		}
	})

	t.Run("malformed scoped resource types fail", func(t *testing.T) {
		for _, badType := range []string{"/feature", "support/", "a//b", "a/b/c/d"} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "support",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  "/support/api",
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "can_access", ObjectResourceType: badType, ObjectResourceId: "kb"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			assert.ErrorContains(t, err, "malformed scoped resource type")
		}
	})

	t.Run("collects multiple validation errors in a single pass", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "2",
			Service:  "support",
			Revision: "",
			Rules: []rules.SeedRule{
				{
					Method: "BOGUS",
					Match:  "/support/bad path",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "billing/invoice", ObjectResourceId: "kb"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		require.Error(t, err)
		var ve *ValidationErrors
		require.ErrorAs(t, err, &ve)
		assert.GreaterOrEqual(t, len(ve.Errors), 5)
		assert.ErrorContains(t, err, "invalid version")
		assert.ErrorContains(t, err, "revision cannot be empty")
		assert.ErrorContains(t, err, "invalid HTTP method")
		assert.ErrorContains(t, err, "whitespace is not allowed")
		assert.ErrorContains(t, err, `scoped namespace "billing" does not match service "support"`)
	})

	t.Run("newline and vertical whitespace in match path fails", func(t *testing.T) {
		for _, badMatch := range []string{"/api/v1/my\npath", "/api/v1/my\rpath", "/api/v1/my\vpath", "/api/v1/my\fpath"} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "dummy",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  badMatch,
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "viewer", ObjectResourceType: "domainAdmin", ObjectResourceId: "id"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			assert.ErrorContains(t, err, "whitespace is not allowed")
		}
	})

	t.Run("resource type segments with whitespace or OpenFGA delimiters fail", func(t *testing.T) {
		for _, badType := range []string{" /support/feature", "tenant X/support/feature", "tenant:bad/support/feature", "support/feature#rel", "user:bad"} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "support",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  "/support/api",
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "can_access", ObjectResourceType: badType, ObjectResourceId: "kb"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			assert.ErrorContains(t, err, "malformed scoped resource type")
		}
	})

	t.Run("scoped userResourceType is validated", func(t *testing.T) {
		validSF := rules.SeedFile{
			Version:  "1",
			Service:  "support",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/support/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "support/group", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
					},
				},
			},
		}
		assert.NoError(t, ValidateSeedFile(validSF))

		invalidSF := rules.SeedFile{
			Version:  "1",
			Service:  "support",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/support/api",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "billing/group", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
					},
				},
			},
		}
		err := ValidateSeedFile(invalidSF)
		assert.ErrorContains(t, err, `scoped namespace "billing" does not match service "support"`)
	})

	t.Run("ValidationErrors Unwrap supports errors.Is", func(t *testing.T) {
		sentinel := errors.New("sentinel error")
		ve := &ValidationErrors{Errors: []error{errors.New("other"), sentinel}}
		assert.True(t, errors.Is(ve, sentinel))
	})

	t.Run("valid backfill section passes", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "svc-x",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/svc-x/contracts/{id}",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "svc-x/contract", ObjectResourceId: "{id}"},
					},
				},
			},
			Backfill: []rules.SeedBackfill{
				{
					ObjectResourceType: "svc-x/contract",
					RoleTypes: map[string][]string{
						"admin":  {"can_delete"},
						"editor": {"can_edit"},
						"viewer": {"can_view"},
					},
				},
			},
		}
		assert.NoError(t, ValidateSeedFile(sf))
	})

	t.Run("backfill validation rejects unknown role_types, empty lists, duplicates, and cross-service types in single pass", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "svc-x",
			Revision: "1.0",
			FilePath: "services/svc-x/rules.yaml",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/svc-x/contracts/{id}",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "svc-x/contract", ObjectResourceId: "{id}"},
					},
				},
			},
			Backfill: []rules.SeedBackfill{
				{
					ObjectResourceType: "billing/invoice",
					RoleTypes: map[string][]string{
						"reader": {"can_view"},
						"admin":  {},
					},
				},
				{
					ObjectResourceType: "billing/invoice",
					RoleTypes: map[string][]string{
						"viewer": {"can_view", "can_view", ""},
					},
				},
				{
					ObjectResourceType: "",
					RoleTypes:          map[string][]string{},
				},
			},
		}
		err := ValidateSeedFile(sf)
		require.Error(t, err)
		var ve *ValidationErrors
		require.ErrorAs(t, err, &ve)
		assert.ErrorContains(t, err, `scoped namespace "billing" does not match service "svc-x"`)
		assert.ErrorContains(t, err, `invalid role_type "reader"`)
		assert.ErrorContains(t, err, `role_type "admin" at backfill[0]`)
		assert.ErrorContains(t, err, `duplicate backfill objectResourceType "billing/invoice"`)
		assert.ErrorContains(t, err, `duplicate relation "can_view"`)
		assert.ErrorContains(t, err, `cannot be empty`)
		assert.ErrorContains(t, err, `objectResourceType cannot be empty at backfill[2]`)
		assert.ErrorContains(t, err, `must define at least one role_types entry`)
	})

	t.Run("backfill validation rejects reserved container and core types", func(t *testing.T) {
		for _, reserved := range []string{"tenant", "user", "service"} {
			sf := rules.SeedFile{
				Version:  "1",
				Service:  "svc-x",
				Revision: "1.0",
				Rules: []rules.SeedRule{
					{
						Method: "GET",
						Match:  "/svc-x/items/{id}",
						Tuples: []rules.SeedTuple{
							{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "svc-x/item", ObjectResourceId: "{id}"},
						},
					},
				},
				Backfill: []rules.SeedBackfill{
					{
						ObjectResourceType: reserved,
						RoleTypes: map[string][]string{
							"admin": {"can_delete"},
						},
					},
				},
			}
			err := ValidateSeedFile(sf)
			require.Error(t, err, "expected reserved type %q to be rejected", reserved)
			assert.ErrorContains(t, err, "reserved container or core type and cannot be backfilled")
		}
	})

	t.Run("backfill validation allows manageable core role type and rejects role#assignee", func(t *testing.T) {
		valid := rules.SeedFile{
			Version:  "1",
			Service:  "authorization-service",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v1/roles/{role_id}",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "role", ObjectResourceId: "{role_id}"},
					},
				},
			},
			Backfill: []rules.SeedBackfill{
				{
					ObjectResourceType: "role",
					RoleTypes: map[string][]string{
						"admin":  {"can_delete"},
						"editor": {"can_edit"},
						"viewer": {"can_view"},
					},
				},
			},
		}
		require.NoError(t, ValidateSeedFile(valid))

		invalid := valid
		invalid.Backfill = []rules.SeedBackfill{
			{
				ObjectResourceType: "role",
				RoleTypes: map[string][]string{
					"viewer": {"assignee"},
				},
			},
		}
		err := ValidateSeedFile(invalid)
		require.Error(t, err)
		assert.ErrorContains(t, err, "reserved membership relation and cannot be backfilled")
	})

	t.Run("backfill validation allows manageable core group type", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "hook-service",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v0/authz/groups",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "group", ObjectResourceId: "global"},
					},
				},
			},
			Backfill: []rules.SeedBackfill{
				{
					ObjectResourceType: "group",
					RoleTypes: map[string][]string{
						"admin":  {"can_delete"},
						"editor": {"can_edit"},
						"viewer": {"can_view"},
					},
				},
			},
		}
		require.NoError(t, ValidateSeedFile(sf))
	})

	t.Run("backfill validation rejects contextual-only group member relation", func(t *testing.T) {
		sf := rules.SeedFile{
			Version:  "1",
			Service:  "hook-service",
			Revision: "1.0",
			Rules: []rules.SeedRule{
				{
					Method: "GET",
					Match:  "/api/v0/authz/groups",
					Tuples: []rules.SeedTuple{
						{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "group", ObjectResourceId: "global"},
					},
				},
			},
			Backfill: []rules.SeedBackfill{
				{
					ObjectResourceType: "group",
					RoleTypes: map[string][]string{
						"viewer": {"member"},
					},
				},
			},
		}
		err := ValidateSeedFile(sf)
		require.Error(t, err)
		assert.ErrorContains(t, err, "contextual-only and cannot be backfilled")
	})
}

type fakeRuleSeedRepo struct {
	serviceID         string
	currentRevision   string
	hasRevision       bool
	backfillRevision  string
	hasBackfill       bool
	upsertErr         error
	getRevErr         error
	getBackfillRevErr error
	replaceRulesErr   error
	replaceBackfillEr error

	replacedRulesCalls       int
	replacedRulesRevision    string
	replacedRules            []rules.CompiledRuleWithTuples
	replacedBackfillCalls    int
	replacedBackfillRevision string
	replacedBackfill         []rules.CompiledBackfillMapping

	serviceIDs       map[string]string
	currentRevs      map[string]string
	backfillRevs     map[string]string
	callOrder        []string
	prunedKeepIDs    []string
	deletedBackfill  int
	deleteBackfillEr error
	pruneErr         error
	verifyOwnerErr   error
}

func (f *fakeRuleSeedRepo) UpsertFederatedService(_ context.Context, _ pgx.Tx, slug, _ string) (string, error) {
	if f.upsertErr != nil {
		return "", f.upsertErr
	}
	if id, ok := f.serviceIDs[slug]; ok {
		return id, nil
	}
	return f.serviceID, nil
}

func (f *fakeRuleSeedRepo) GetCurrentRevision(_ context.Context, _ pgx.Tx, serviceID string) (string, bool, error) {
	if f.getRevErr != nil {
		return "", false, f.getRevErr
	}
	if rev, ok := f.currentRevs[serviceID]; ok {
		return rev, true, nil
	}
	return f.currentRevision, f.hasRevision, nil
}

func (f *fakeRuleSeedRepo) GetCurrentBackfillRevision(_ context.Context, _ pgx.Tx, serviceID string) (string, bool, error) {
	if f.getBackfillRevErr != nil {
		return "", false, f.getBackfillRevErr
	}
	if rev, ok := f.backfillRevs[serviceID]; ok {
		return rev, true, nil
	}
	return f.backfillRevision, f.hasBackfill, nil
}

func (f *fakeRuleSeedRepo) ReplaceServiceRules(_ context.Context, _ pgx.Tx, _ string, revision string, compiledRules []rules.CompiledRuleWithTuples) error {
	f.replacedRulesCalls++
	if f.replaceRulesErr != nil {
		return f.replaceRulesErr
	}
	f.replacedRulesRevision = revision
	f.replacedRules = compiledRules
	return nil
}

func (f *fakeRuleSeedRepo) DeleteBackfillMappings(_ context.Context, _ pgx.Tx, serviceID string) error {
	f.callOrder = append(f.callOrder, "delete:"+serviceID)
	f.deletedBackfill++
	return f.deleteBackfillEr
}

func (f *fakeRuleSeedRepo) InsertBackfillMappings(_ context.Context, _ pgx.Tx, serviceID, revision string, mappings []rules.CompiledBackfillMapping) error {
	f.callOrder = append(f.callOrder, "insert:"+serviceID)
	f.replacedBackfillCalls++
	if f.replaceBackfillEr != nil {
		return f.replaceBackfillEr
	}
	f.replacedBackfillRevision = revision
	f.replacedBackfill = append(f.replacedBackfill, mappings...)
	return nil
}

func (f *fakeRuleSeedRepo) PruneBackfillMappingsExcept(_ context.Context, _ pgx.Tx, keepServiceIDs []string) error {
	f.callOrder = append(f.callOrder, "prune")
	f.prunedKeepIDs = append([]string(nil), keepServiceIDs...)
	return f.pruneErr
}

func (f *fakeRuleSeedRepo) VerifyBackfillOwnership(_ context.Context, _ pgx.Tx) error {
	f.callOrder = append(f.callOrder, "verify")
	return f.verifyOwnerErr
}

func TestValidateCrossFileBackfillOwnership(t *testing.T) {
	t.Run("distinct types across services pass", func(t *testing.T) {
		err := ValidateCrossFileBackfillOwnership([]rules.SeedFile{
			{
				Service:  "asset-service",
				FilePath: "services/asset-service/rules.yaml",
				Backfill: []rules.SeedBackfill{{ObjectResourceType: "generic-asset", RoleTypes: map[string][]string{"viewer": {"can_view"}}}},
			},
			{
				Service:  "support",
				FilePath: "services/support/rules.yaml",
				Backfill: []rules.SeedBackfill{{ObjectResourceType: "support/ticket", RoleTypes: map[string][]string{"viewer": {"can_view"}}}},
			},
		})
		assert.NoError(t, err)
	})

	t.Run("duplicate object_resource_type across two services fails", func(t *testing.T) {
		err := ValidateCrossFileBackfillOwnership([]rules.SeedFile{
			{
				Service:  "asset-service",
				FilePath: "services/asset-service/rules.yaml",
				Backfill: []rules.SeedBackfill{{ObjectResourceType: "generic-asset", RoleTypes: map[string][]string{"viewer": {"can_view"}}}},
			},
			{
				Service:  "support",
				FilePath: "services/support/rules.yaml",
				Backfill: []rules.SeedBackfill{{ObjectResourceType: "generic-asset", RoleTypes: map[string][]string{"admin": {"can_delete"}}}},
			},
		})
		require.Error(t, err)
		assert.ErrorContains(t, err, `"generic-asset"`)
		assert.ErrorContains(t, err, `"asset-service"`)
		assert.ErrorContains(t, err, `"support"`)
	})
}

func TestSeedAll_RevisionGatesAndRollback(t *testing.T) {
	ctx := context.Background()

	baseSF := rules.SeedFile{
		Version:     "1",
		Service:     "dummy",
		Revision:    "2026.07.24.1",
		Description: "Dummy Service Protection Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v1/dummy/{dummy_id}",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "viewer",
						ObjectResourceType: "domainAdmin",
						ObjectResourceId:   "{dummy_id}",
					},
				},
			},
		},
	}

	t.Run("db empty -> successful insert skips empty backfill write", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{serviceID: "service-uuid-1111"}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.NoError(t, err)
		assert.Equal(t, SeedAllResult{Succeeded: 1, Skipped: 0}, res)

		require.Len(t, repo.replacedRules, 1)
		assert.Equal(t, baseSF.Revision, repo.replacedRulesRevision)
		assert.Equal(t, 0, repo.deletedBackfill)
		assert.Equal(t, 0, repo.replacedBackfillCalls)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("newer revision without backfill clears prior role_type_mappings", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:        "service-uuid-1111",
			hasRevision:      true,
			currentRevision:  "2026.07.24.0",
			hasBackfill:      true,
			backfillRevision: "2026.07.24.0",
		}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.NoError(t, err)
		assert.Equal(t, SeedAllResult{Succeeded: 1, Skipped: 0}, res)
		assert.Equal(t, 1, repo.replacedRulesCalls)
		assert.Equal(t, 1, repo.deletedBackfill)
		assert.Equal(t, 0, repo.replacedBackfillCalls)
		assert.Empty(t, repo.replacedBackfill)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("rules newer than file, backfill older -> updates backfill without clobbering rules", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:        "service-uuid-1111",
			hasRevision:      true,
			currentRevision:  "2026.09.01.1",
			hasBackfill:      true,
			backfillRevision: "2026.07.24.0",
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{ObjectResourceType: "dummy/item", RoleTypes: map[string][]string{"viewer": {"can_view"}}},
		}

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.NoError(t, err)
		assert.Equal(t, SeedAllResult{Succeeded: 1, Skipped: 0}, res)
		assert.Equal(t, 0, repo.replacedRulesCalls)
		assert.Equal(t, 1, repo.deletedBackfill)
		assert.Equal(t, 1, repo.replacedBackfillCalls)
		assert.Equal(t, sf.Revision, repo.replacedBackfillRevision)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("rules equal to file, backfill absent -> populates initial backfill without rewriting rules", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:       "service-uuid-1111",
			hasRevision:     true,
			currentRevision: baseSF.Revision,
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{ObjectResourceType: "dummy/item", RoleTypes: map[string][]string{"admin": {"can_delete"}}},
		}

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.NoError(t, err)
		assert.Equal(t, SeedAllResult{Succeeded: 1, Skipped: 0}, res)
		assert.Equal(t, 0, repo.replacedRulesCalls)
		assert.Equal(t, 1, repo.replacedBackfillCalls)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("rules newer than file, backfill absent -> skips instead of resurrecting cleared backfill", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:       "service-uuid-1111",
			hasRevision:     true,
			currentRevision: "2026.09.01.1",
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{ObjectResourceType: "dummy/item", RoleTypes: map[string][]string{"admin": {"can_delete"}}},
		}

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.NoError(t, err)
		assert.Equal(t, 0, res.Succeeded)
		assert.Equal(t, 1, res.Skipped)
		assert.Equal(t, 0, repo.replacedRulesCalls)
		assert.Equal(t, 0, repo.replacedBackfillCalls)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("db has equal or newer revision -> skip", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:       "service-uuid-1111",
			hasRevision:     true,
			currentRevision: "2026.07.24.1",
		}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.NoError(t, err)
		assert.Equal(t, 0, res.Succeeded)
		assert.Equal(t, 1, res.Skipped)
		assert.Equal(t, 0, repo.replacedBackfillCalls)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("db has older revision -> replaces rules and compiles sorted backfill mappings", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:       "service-uuid-1111",
			hasRevision:     true,
			currentRevision: "2026.07.24.0",
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{
				ObjectResourceType: "dummy/item",
				RoleTypes: map[string][]string{
					"viewer": {"can_view"},
					"admin":  {"can_delete", "can_manage"},
					"editor": {"can_edit"},
				},
			},
		}

		pool.ExpectBegin()
		pool.ExpectCommit()

		res, err := seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.NoError(t, err)
		assert.Equal(t, SeedAllResult{Succeeded: 1, Skipped: 0}, res)

		assert.Equal(t, 1, repo.replacedBackfillCalls)
		assert.Equal(t, []rules.CompiledBackfillMapping{
			{ObjectResourceType: "dummy/item", RoleTypeSlug: "admin", Relation: "can_delete"},
			{ObjectResourceType: "dummy/item", RoleTypeSlug: "admin", Relation: "can_manage"},
			{ObjectResourceType: "dummy/item", RoleTypeSlug: "editor", Relation: "can_edit"},
			{ObjectResourceType: "dummy/item", RoleTypeSlug: "viewer", Relation: "can_view"},
		}, repo.replacedBackfill)
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("validation error opens no transaction", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{serviceID: "service-uuid-1111"}
		seeder := NewRuleSeeder(db, repo)

		invalid := baseSF
		invalid.Service = ""

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{invalid})
		require.ErrorContains(t, err, "validation failed")
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("upsert error rolls back tx", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID: "service-uuid-1111",
			upsertErr: errors.New("upsert failed"),
		}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectRollback()

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.ErrorContains(t, err, "failed to upsert service")
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("revision read error rolls back tx", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:         "service-uuid-1111",
			getBackfillRevErr: errors.New("read backfill rev failed"),
		}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectRollback()

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.ErrorContains(t, err, "failed to get current backfill revision")
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("pass 2 insert error rolls back tx", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:         "service-uuid-1111",
			replaceBackfillEr: errors.New("unique constraint violation"),
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{ObjectResourceType: "dummy/item", RoleTypes: map[string][]string{"admin": {"can_delete"}}},
		}

		pool.ExpectBegin()
		pool.ExpectRollback()

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.ErrorContains(t, err, "failed to insert backfill mappings")
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("prune error rolls back tx", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID: "service-uuid-1111",
			pruneErr:  errors.New("prune failed"),
		}
		seeder := NewRuleSeeder(db, repo)

		pool.ExpectBegin()
		pool.ExpectRollback()

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{baseSF})
		require.ErrorContains(t, err, "failed to prune removed services' backfill mappings")
		assert.NoError(t, pool.ExpectationsWereMet())
	})

	t.Run("pass 3 ownership violation rolls back tx", func(t *testing.T) {
		pool, err := pgxmock.NewPool()
		require.NoError(t, err)
		defer pool.Close()

		db := &mockDBClient{pool}
		repo := &fakeRuleSeedRepo{
			serviceID:      "service-uuid-1111",
			verifyOwnerErr: errors.New(`backfill objectResourceType "generic-asset" is claimed by multiple services`),
		}
		seeder := NewRuleSeeder(db, repo)

		sf := baseSF
		sf.Backfill = []rules.SeedBackfill{
			{ObjectResourceType: "generic-asset", RoleTypes: map[string][]string{"admin": {"can_delete"}}},
		}

		pool.ExpectBegin()
		pool.ExpectRollback()

		_, err = seeder.SeedAll(ctx, []rules.SeedFile{sf})
		require.ErrorContains(t, err, "claimed by multiple services")
		assert.NoError(t, pool.ExpectationsWereMet())
	})
}

func TestLoadSeedFilesFromFS(t *testing.T) {
	// GIVEN an in-memory MapFS with valid and invalid files, and subfolders
	fsys := fstest.MapFS{
		"services/service-a/rules.yaml": &fstest.MapFile{
			Data: []byte(`version: "1"
service: "service-a"
revision: "2026.07.28.1"
description: "Service A rules"
rules:
  - method: "GET"
    match: "/api/a"
    tuples:
      - userResourceType: "user"
        permission: "viewer"
        objectResourceType: "a"
        objectResourceId: "static-id"
`),
		},
		"services/service-b/rules.yaml": &fstest.MapFile{
			Data: []byte(`version: "1"
service: "service-b"
revision: "1.0.0"
rules:
  - method: "POST"
    match: "/api/b"
    tuples:
      - userResourceType: "user"
        permission: "editor"
        objectResourceType: "b"
        objectResourceId: "static-id"
`),
		},
		"services/service-c/not-rules.txt": &fstest.MapFile{
			Data: []byte(`some random text`),
		},
	}

	// WHEN scanning services/ directory
	files, err := LoadSeedFilesFromFS(fsys, "services")

	// THEN scanning succeeds and finds exactly two rules.yaml files
	require.NoError(t, err)
	require.Len(t, files, 2)

	// AND the files contain correct unmarshaled data
	var foundA, foundB bool
	for _, f := range files {
		if f.Service == "service-a" {
			foundA = true
			assert.Equal(t, "2026.07.28.1", f.Revision)
			assert.Equal(t, "services/service-a/rules.yaml", f.FilePath)
		} else if f.Service == "service-b" {
			foundB = true
			assert.Equal(t, "1.0.0", f.Revision)
			assert.Equal(t, "services/service-b/rules.yaml", f.FilePath)
		}
	}
	assert.True(t, foundA)
	assert.True(t, foundB)
}

func TestLoadSeedFilesFromFS_RejectsUnknownTopLevelField(t *testing.T) {
	fsys := fstest.MapFS{
		"services/service-a/rules.yaml": &fstest.MapFile{
			Data: []byte(`version: "1"
service: "service-a"
revision: "1.0.0"
rules: []
backfil:
  - object_resource_type: service-a/doc
    role_types:
      admin: [can_delete]
`),
		},
	}

	_, err := LoadSeedFilesFromFS(fsys, "services")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "backfil")
}

func TestSeedAll_TwoPassOrderAndPrune(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxmock.NewPool()
	require.NoError(t, err)
	defer pool.Close()

	db := &mockDBClient{pool}
	repo := &fakeRuleSeedRepo{
		serviceIDs:   map[string]string{"svc-a": "id-a", "svc-b": "id-b"},
		currentRevs:  map[string]string{"id-a": "1.0.0", "id-b": "1.0.0"},
		backfillRevs: map[string]string{"id-b": "1.0.0"},
	}
	seeder := NewRuleSeeder(db, repo)

	mkFile := func(svc, rev string, bf []rules.SeedBackfill) rules.SeedFile {
		return rules.SeedFile{
			Version:  "1",
			Service:  svc,
			Revision: rev,
			Rules: []rules.SeedRule{{
				Method: "GET", Match: "/api/" + svc, Priority: 100,
				Tuples: []rules.SeedTuple{{
					UserResourceType: "user", Permission: "can_view",
					ObjectResourceType: "generic-asset", ObjectResourceId: "1",
				}},
			}},
			Backfill: bf,
		}
	}

	// Move generic-asset from svc-b -> svc-a in one SeedAll run.
	files := []rules.SeedFile{
		mkFile("svc-b", "2.0.0", nil),
		mkFile("svc-a", "2.0.0", []rules.SeedBackfill{{
			ObjectResourceType: "generic-asset",
			RoleTypes:          map[string][]string{"admin": {"can_delete"}},
		}}),
	}

	pool.ExpectBegin()
	pool.ExpectCommit()

	res, err := seeder.SeedAll(ctx, files)
	require.NoError(t, err)
	assert.Equal(t, 2, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)
	// Deletes and prune MUST execute before any inserts, followed by one global verify.
	assert.Equal(t, []string{"delete:id-a", "delete:id-b", "prune", "insert:id-a", "verify"}, repo.callOrder)
	assert.Equal(t, []string{"id-a", "id-b"}, repo.prunedKeepIDs)
	assert.NoError(t, pool.ExpectationsWereMet())
}
