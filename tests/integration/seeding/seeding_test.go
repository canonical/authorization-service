//go:build integration

package seeding

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/repository"
	ruleservice "github.com/canonical/authorization-service/internal/service/rules"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

// newTestPostgres is a package-level helper that redirects to the suite helper.
func newTestPostgres(t *testing.T) (*postgres.Client, *pgxpool.Pool) {
	return suite.NewTestPostgres(t, pgDSN, pgConfig)
}

// cleanRulesTables removes all rows from seeding-related tables to ensure test isolation.
func cleanRulesTables(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	_, err := pool.Exec(ctx, "DELETE FROM authorization_rule_tuple; DELETE FROM authorization_rule; DELETE FROM federated_service")
	require.NoError(t, err)
}

func TestSeeding_Integration_EmptyDatabase(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	sf := rules.SeedFile{
		Version:     "1",
		Service:     "service-empty-test",
		Revision:    "2026.07.29.1",
		Description: "Integration Test Service Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v1/resource/{id}",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "viewer",
						ObjectResourceType: "resource",
						ObjectResourceId:   "{id}",
					},
				},
			},
		},
	}

	res, err := seeder.SeedAll(ctx, []rules.SeedFile{sf})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	// Verify database rows
	var serviceID string
	var description string
	err = pool.QueryRow(ctx, "SELECT id, description FROM federated_service WHERE slug = $1", sf.Service).Scan(&serviceID, &description)
	require.NoError(t, err)
	assert.Equal(t, sf.Description, description)

	var ruleID, method, staticPrefix, pathRegex, revision string
	var segmentCount, priority int
	err = pool.QueryRow(ctx, `
		SELECT id, method, segment_count, static_prefix, path_regex, priority, revision 
		FROM authorization_rule 
		WHERE service_id = $1
	`, serviceID).Scan(&ruleID, &method, &segmentCount, &staticPrefix, &pathRegex, &priority, &revision)
	require.NoError(t, err)
	assert.Equal(t, "GET", method)
	assert.Equal(t, 4, segmentCount)
	assert.Equal(t, "/api/v1/resource/", staticPrefix)
	assert.Equal(t, `^/api/v1/resource/(?P<id>[^/]+)$`, pathRegex)
	assert.Equal(t, 100, priority)
	assert.Equal(t, sf.Revision, revision)

	var userResourceType, permission, objectResourceType, objectResourceId string
	err = pool.QueryRow(ctx, `
		SELECT user_resource_type, permission, object_resource_type, object_resource_id 
		FROM authorization_rule_tuple 
		WHERE rule_id = $1
	`, ruleID).Scan(&userResourceType, &permission, &objectResourceType, &objectResourceId)
	require.NoError(t, err)
	assert.Equal(t, "user", userResourceType)
	assert.Equal(t, "viewer", permission)
	assert.Equal(t, "resource", objectResourceType)
	assert.Equal(t, "{id}", objectResourceId)
}

func TestSeeding_Integration_SkipOnOlderOrEqualRevision(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	sfOriginal := rules.SeedFile{
		Version:     "1",
		Service:     "service-skip-test",
		Revision:    "2026.07.29.2",
		Description: "Original Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v1/items",
				Priority: 50,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "reader",
						ObjectResourceType: "catalog",
						ObjectResourceId:   "global",
					},
				},
			},
		},
	}

	// 1. First seed successfully
	res, err := seeder.SeedAll(ctx, []rules.SeedFile{sfOriginal})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	// 2. Try seeding with equal revision (should skip)
	sfEqual := sfOriginal
	sfEqual.Description = "Modified Rules in Same Revision"
	sfEqual.Rules[0].Priority = 1000 // attempt to modify priority

	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfEqual})
	require.NoError(t, err)
	assert.Equal(t, 0, res.Succeeded)
	assert.Equal(t, 1, res.Skipped)

	// Verify equal revision skipped and rules/priority did NOT change
	var priority int
	err = pool.QueryRow(ctx, `
		SELECT priority FROM authorization_rule 
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
	`, sfOriginal.Service).Scan(&priority)
	require.NoError(t, err)
	assert.Equal(t, 50, priority) // Kept original priority

	// 3. Try seeding with older revision (should skip)
	sfOlder := sfOriginal
	sfOlder.Revision = "2026.07.29.1"
	sfOlder.Rules[0].Priority = 999

	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfOlder})
	require.NoError(t, err)
	assert.Equal(t, 0, res.Succeeded)
	assert.Equal(t, 1, res.Skipped)

	// Verify older revision skipped and rules/priority did NOT change
	err = pool.QueryRow(ctx, `
		SELECT priority FROM authorization_rule 
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
	`, sfOriginal.Service).Scan(&priority)
	require.NoError(t, err)
	assert.Equal(t, 50, priority) // Kept original priority
}

func TestSeeding_Integration_UpgradeOnNewerRevision(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	sfV1 := rules.SeedFile{
		Version:     "1",
		Service:     "service-upgrade-test",
		Revision:    "1.0.0",
		Description: "Version 1 Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/v1/users",
				Priority: 10,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "reader",
						ObjectResourceType: "tenant",
						ObjectResourceId:   "global",
					},
				},
			},
		},
	}

	// 1. Seed v1
	res, err := seeder.SeedAll(ctx, []rules.SeedFile{sfV1})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	// 2. Seed newer v2
	sfV2 := rules.SeedFile{
		Version:     "1",
		Service:     "service-upgrade-test",
		Revision:    "2.0.0",
		Description: "Version 2 Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "POST",
				Match:    "/v2/users",
				Priority: 20,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "admin",
						ObjectResourceType: "tenant",
						ObjectResourceId:   "global",
					},
				},
			},
		},
	}

	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfV2})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	// 3. Verify old rules and tuples are completely replaced
	var count int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM authorization_rule 
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
	`, sfV1.Service).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	var method, pathRegex string
	var priority int
	err = pool.QueryRow(ctx, `
		SELECT method, path_regex, priority FROM authorization_rule 
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
	`, sfV1.Service).Scan(&method, &pathRegex, &priority)
	require.NoError(t, err)
	assert.Equal(t, "POST", method)
	assert.Equal(t, "^/v2/users$", pathRegex)
	assert.Equal(t, 20, priority)
}

func TestSeeding_Integration_ValidationErrorRollback(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	sfValid := rules.SeedFile{
		Version:     "1",
		Service:     "service-rollback-test",
		Revision:    "1.0",
		Description: "Initial Rules",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v1/valid",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "viewer",
						ObjectResourceType: "scope",
						ObjectResourceId:   "global",
					},
				},
			},
		},
	}

	// 1. Seed valid file
	res, err := seeder.SeedAll(ctx, []rules.SeedFile{sfValid})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	// 2. Seed a newer revision but with validation failure (e.g. empty service name)
	sfInvalid := rules.SeedFile{
		Version:     "1",
		Service:     "", // Invalid slug
		Revision:    "2.0",
		Description: "Invalid Rules",
		Rules:       sfValid.Rules,
	}

	_, err = seeder.SeedAll(ctx, []rules.SeedFile{sfInvalid})
	assert.Error(t, err)

	// 3. Verify original database state remains unchanged
	var revision string
	err = pool.QueryRow(ctx, `
		SELECT revision FROM authorization_rule 
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
		LIMIT 1
	`, sfValid.Service).Scan(&revision)
	require.NoError(t, err)
	assert.Equal(t, "1.0", revision)
}

func TestSeeding_Integration_BackfillRoleTypeMappings_And_ClearOnOmit(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	sfV1 := rules.SeedFile{
		Version:     "1",
		Service:     "svc-backfill",
		Revision:    "1.0.0",
		Description: "Service with backfill mappings",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v1/contracts/{id}",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{
						UserResourceType:   "user",
						Permission:         "can_view",
						ObjectResourceType: "svc-backfill/contract",
						ObjectResourceId:   "{id}",
					},
				},
			},
		},
		Backfill: []rules.SeedBackfill{
			{
				ObjectResourceType: "svc-backfill/contract",
				RoleTypes: map[string][]string{
					"admin":  {"can_delete"},
					"editor": {"can_edit"},
					"viewer": {"can_view"},
				},
			},
		},
	}

	res, err := seeder.SeedAll(ctx, []rules.SeedFile{sfV1})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	rows, err := pool.Query(ctx, `
		SELECT rt.slug, rtm.object_resource_type, rtm.relation, rtm.revision
		FROM role_type_mappings rtm
		JOIN role_types rt ON rt.id = rtm.role_type_id
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = $1
		ORDER BY rt.slug, rtm.relation
	`, "svc-backfill")
	require.NoError(t, err)
	defer rows.Close()

	got := make(map[string]string)
	for rows.Next() {
		var slug, objType, rel, rev string
		require.NoError(t, rows.Scan(&slug, &objType, &rel, &rev))
		assert.Equal(t, "svc-backfill/contract", objType)
		assert.Equal(t, "1.0.0", rev)
		got[slug] = rel
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, map[string]string{
		"admin":  "can_delete",
		"editor": "can_edit",
		"viewer": "can_view",
	}, got)

	// Upgrade revision without backfill block clears prior role_type_mappings.
	sfV2 := sfV1
	sfV2.Revision = "2.0.0"
	sfV2.Backfill = nil

	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfV2})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	var remaining int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = $1
	`, "svc-backfill").Scan(&remaining)
	require.NoError(t, err)
	assert.Equal(t, 0, remaining)

	// Re-seed v3.0.0 with backfill, then simulate a dynamic route-only update
	// advancing authorization_rule to 5.0.0 while role_type_mappings remains at 3.0.0.
	sfV3 := sfV1
	sfV3.Revision = "3.0.0"
	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfV3})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	_, err = pool.Exec(ctx, `
		UPDATE authorization_rule
		SET revision = '5.0.0'
		WHERE service_id = (SELECT id FROM federated_service WHERE slug = $1)
	`, "svc-backfill")
	require.NoError(t, err)

	// Seeding v4.0.0 updates role_type_mappings to 4.0.0 without clobbering 5.0.0 rules.
	sfV4 := sfV1
	sfV4.Revision = "4.0.0"
	sfV4.Backfill = []rules.SeedBackfill{
		{
			ObjectResourceType: "svc-backfill/contract",
			RoleTypes: map[string][]string{
				"admin": {"can_delete"},
			},
		},
	}
	res, err = seeder.SeedAll(ctx, []rules.SeedFile{sfV4})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 0, res.Skipped)

	var ruleRev, backfillRev string
	err = pool.QueryRow(ctx, `
		SELECT ar.revision FROM authorization_rule ar
		JOIN federated_service fs ON fs.id = ar.service_id
		WHERE fs.slug = $1 LIMIT 1
	`, "svc-backfill").Scan(&ruleRev)
	require.NoError(t, err)
	assert.Equal(t, "5.0.0", ruleRev)

	err = pool.QueryRow(ctx, `
		SELECT rtm.revision FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = $1 LIMIT 1
	`, "svc-backfill").Scan(&backfillRev)
	require.NoError(t, err)
	assert.Equal(t, "4.0.0", backfillRev)
}

func TestSeeding_Integration_DuplicateBackfillOwnerRejected(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	mkSvc := func(slug, rev, match string, bf []rules.SeedBackfill) rules.SeedFile {
		return rules.SeedFile{
			Version:     "1",
			Service:     slug,
			Revision:    rev,
			Description: "Service " + slug,
			Rules: []rules.SeedRule{
				{
					Method:   "GET",
					Match:    match,
					Priority: 100,
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "user",
							Permission:         "can_view",
							ObjectResourceType: "generic-asset",
							ObjectResourceId:   "global",
						},
					},
				},
			},
			Backfill: bf,
		}
	}

	// Step 1: svc-a at 1.0.0 (no backfill) and svc-b at 2.0.0 (owns generic-asset).
	res, err := seeder.SeedAll(ctx, []rules.SeedFile{
		mkSvc("svc-a", "1.0.0", "/api/v1/a", nil),
		mkSvc("svc-b", "2.0.0", "/api/v1/b", []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes:          map[string][]string{"admin": {"can_delete"}},
			},
		}),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Succeeded)

	// Step 2: svc-b stays at an older/skipped revision (so DB keeps its
	// generic-asset mapping) while svc-a advances to 2.0.0 claiming generic-asset
	// with a disjoint triple. Pass 3 VerifyBackfillOwnership MUST fail and roll
	// back svc-a's updated rules as well.
	_, err = seeder.SeedAll(ctx, []rules.SeedFile{
		mkSvc("svc-a", "2.0.0", "/api/v2/a", []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes:          map[string][]string{"viewer": {"can_view"}},
			},
		}),
		mkSvc("svc-b", "1.0.0", "/api/v1/b", nil),
	})
	require.Error(t, err)
	assert.ErrorContains(t, err, "claimed by multiple services")

	// Verify svc-a rules stayed at 1.0.0 (/api/v1/a) and svc-b kept generic-asset.
	var svcARev, svcARegex string
	err = pool.QueryRow(ctx, `
		SELECT ar.revision, ar.path_regex
		FROM authorization_rule ar
		JOIN federated_service fs ON fs.id = ar.service_id
		WHERE fs.slug = 'svc-a'
	`).Scan(&svcARev, &svcARegex)
	require.NoError(t, err)
	assert.Equal(t, "1.0.0", svcARev)
	assert.Equal(t, "^/api/v1/a$", svcARegex)

	var ownerMappings int
	err = pool.QueryRow(ctx, `
		SELECT COUNT(*) FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE fs.slug = 'svc-b' AND rtm.object_resource_type = 'generic-asset'
	`).Scan(&ownerMappings)
	require.NoError(t, err)
	assert.Equal(t, 1, ownerMappings)
}

func TestSeeding_Integration_SeedAll_HandoverAndPrune(t *testing.T) {
	ctx := context.Background()
	client, pool := newTestPostgres(t)
	cleanRulesTables(t, pool)

	repo := repository.NewPostgresRuleRepository(client, nil)
	seeder := ruleservice.NewRuleSeeder(client, repo)

	mkService := func(slug, rev string, bf []rules.SeedBackfill) rules.SeedFile {
		return rules.SeedFile{
			Version:     "1",
			Service:     slug,
			Revision:    rev,
			Description: "Service " + slug,
			Rules: []rules.SeedRule{
				{
					Method:   "GET",
					Match:    "/api/v0/" + slug + "/{id}",
					Priority: 100,
					Tuples: []rules.SeedTuple{
						{
							UserResourceType:   "user",
							Permission:         "can_view",
							ObjectResourceType: "generic-asset",
							ObjectResourceId:   "{id}",
						},
					},
				},
			},
			Backfill: bf,
		}
	}

	// Step 1: svc-b initially owns generic-asset.
	res, err := seeder.SeedAll(ctx, []rules.SeedFile{
		mkService("svc-a", "1.0.0", nil),
		mkService("svc-b", "1.0.0", []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes:          map[string][]string{"admin": {"can_delete"}, "viewer": {"can_view"}},
			},
		}),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Succeeded)

	// Step 2: Hand over generic-asset from svc-b -> svc-a (alphabetically earlier!)
	// in a single atomic SeedAll transaction.
	res, err = seeder.SeedAll(ctx, []rules.SeedFile{
		mkService("svc-a", "2.0.0", []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes:          map[string][]string{"admin": {"can_delete"}, "viewer": {"can_view"}},
			},
		}),
		mkService("svc-b", "2.0.0", nil),
	})
	require.NoError(t, err)
	assert.Equal(t, 2, res.Succeeded)

	var ownerSlug string
	err = pool.QueryRow(ctx, `
		SELECT DISTINCT fs.slug
		FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE rtm.object_resource_type = 'generic-asset'
	`).Scan(&ownerSlug)
	require.NoError(t, err)
	assert.Equal(t, "svc-a", ownerSlug)

	// Step 3: Remove svc-a from the embedded catalog and let svc-c claim generic-asset.
	res, err = seeder.SeedAll(ctx, []rules.SeedFile{
		mkService("svc-b", "2.0.0", nil),
		mkService("svc-c", "1.0.0", []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes:          map[string][]string{"admin": {"can_delete"}},
			},
		}),
	})
	require.NoError(t, err)
	assert.Equal(t, 1, res.Succeeded)
	assert.Equal(t, 1, res.Skipped)

	err = pool.QueryRow(ctx, `
		SELECT DISTINCT fs.slug
		FROM role_type_mappings rtm
		JOIN federated_service fs ON fs.id = rtm.service_id
		WHERE rtm.object_resource_type = 'generic-asset'
	`).Scan(&ownerSlug)
	require.NoError(t, err)
	assert.Equal(t, "svc-c", ownerSlug)
}
