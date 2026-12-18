//go:build integration

// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules_ingest

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/openfga/go-sdk/client"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	rulesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/rules"
	"github.com/canonical/authorization-service/internal/testutil"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func startOpenFGA(ctx context.Context, t *testing.T) (*client.OpenFgaClient, func()) {
	t.Helper()

	req := testcontainers.ContainerRequest{
		Image:        "openfga/openfga:v1.14.1",
		ExposedPorts: []string{"8080/tcp"},
		Cmd:          []string{"run"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
	}
	ctr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	require.NoError(t, err)

	port, err := ctr.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	host, err := ctr.Host(ctx)
	require.NoError(t, err)

	addr := "http://" + net.JoinHostPort(host, port.Port())
	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: addr})
	require.NoError(t, err)

	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "rules-ingest-test"}).Execute()
	require.NoError(t, err)
	fgaClient.SetStoreId(store.GetId())

	cfg := &config.Config{OpenFGA: &config.OpenFGAConfig{Address: addr, Timeout: 10 * time.Second}}
	require.NoError(t, cmdauthz.WriteAuthorizationModel(ctx, store.GetId(), cfg, suite.TestLogger))

	return fgaClient, func() { _ = testutil.StopContainer(ctx, ctr) }
}

func supportRule(match, permission string) *rulesv1.RouteRule {
	return &rulesv1.RouteRule{
		Method:   "GET",
		Match:    match,
		Priority: 100,
		Tuples: []*rulesv1.RuleTuple{
			{
				UserResourceType:   "user",
				Permission:         permission,
				ObjectResourceType: "support/feature",
				ObjectResourceId:   "kb",
			},
		},
	}
}

func supportRequest(revision string) *rulesv1.IngestServiceRulesRequest {
	return &rulesv1.IngestServiceRulesRequest{
		Version:     "1",
		Service:     "support",
		Revision:    revision,
		Description: "Support rules",
		Rules:       []*rulesv1.RouteRule{supportRule("/support/api/{id}", "can_access")},
	}
}

func TestRuleIngestion_Integration(t *testing.T) {
	ctx := context.Background()

	pgCtr, dsn, pgCfg, err := suite.StartPostgres(ctx)
	require.NoError(t, err)
	defer func() { _ = testutil.StopContainer(ctx, pgCtr) }()
	require.NoError(t, suite.RunMigrations(ctx, dsn))

	pgClient, _ := suite.NewTestPostgres(t, dsn, pgCfg)
	repo := repository.NewPostgresRuleRepository(pgClient, nil)

	fgaClient, stopFGA := startOpenFGA(ctx, t)
	defer stopFGA()

	reg := prometheus.NewRegistry()
	recorder := metrics.NewRuleIngestRecorder(reg)
	srv := rules.NewRuleIngestionServer(fgaClient, "", pgClient, repo, recorder, suite.TestLogger)

	t.Run("credential-free ingestion and enforcement", func(t *testing.T) {
		req := supportRequest("1.0.0")

		type result struct {
			status rulesv1.RuleIngestStatus
			err    error
		}
		results := make(chan result, 4)
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				resp, err := srv.IngestServiceRules(ctx, req)
				if err != nil {
					results <- result{err: err}
					return
				}
				results <- result{status: resp.GetStatus()}
			}()
		}
		wg.Wait()
		close(results)

		var applied, skipped int
		for res := range results {
			require.NoError(t, res.err)
			switch res.status {
			case rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED:
				applied++
			case rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED:
				skipped++
			}
		}
		assert.Equal(t, 1, applied)
		assert.Equal(t, 3, skipped)

		mapper := rules.NewResourceMapper(repo, rules.NewRuleMatcher(), rules.NewTupleResolver())
		items, _, err := mapper.Map(ctx, "alice", "GET", "/support/api/kb")
		require.NoError(t, err)
		require.Len(t, items, 1)
		assert.Equal(t, "support/feature:kb", items[0].Object)

		got, err := srv.GetServiceRules(ctx, &rulesv1.GetServiceRulesRequest{Service: "support"})
		require.NoError(t, err)
		assert.Equal(t, "1.0.0", got.GetRevision())
		require.Len(t, got.GetRules(), 1)
		assert.Equal(t, "/support/api/{id}", got.GetRules()[0].GetMatch())
	})

	t.Run("any service slug and overlap warnings", func(t *testing.T) {
		hookReq := &rulesv1.IngestServiceRulesRequest{
			Version:  "1",
			Service:  "hook-service",
			Revision: "1.0.0",
			Rules: []*rulesv1.RouteRule{
				{
					Method:   "GET",
					Match:    "/api/v0/authz/policies",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "service", ObjectResourceId: "portal"},
					},
				},
			},
		}
		_, err := srv.IngestServiceRules(ctx, hookReq)
		require.NoError(t, err)

		supportReq := supportRequest("2.0.0")
		supportReq.Rules = []*rulesv1.RouteRule{
			{
				Method:   "GET",
				Match:    "/api/v0/authz/policies",
				Priority: 100,
				Tuples: []*rulesv1.RuleTuple{
					{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
				},
			},
		}
		resp, err := srv.IngestServiceRules(ctx, supportReq)
		require.NoError(t, err)
		require.NotEmpty(t, resp.GetWarnings())
		assert.Contains(t, resp.GetWarnings()[0], "hook-service")
	})

	t.Run("forced overwrite and validation", func(t *testing.T) {
		_, err := srv.IngestServiceRules(ctx, supportRequest("3.0.0"))
		require.NoError(t, err)

		forceReq := supportRequest("1.0.0")
		forceReq.Force = true
		resp, err := srv.IngestServiceRules(ctx, forceReq)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Contains(t, resp.GetWarnings(), "forced overwrite: replaced active revision 3.0.0")

		invalidForce := supportRequest("0.5.0")
		invalidForce.Force = true
		invalidForce.Rules[0].Tuples[0].Permission = "missing"
		_, err = srv.IngestServiceRules(ctx, invalidForce)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))

		got, err := srv.GetServiceRules(ctx, &rulesv1.GetServiceRulesRequest{Service: "support"})
		require.NoError(t, err)
		assert.Equal(t, "1.0.0", got.GetRevision())
	})

	t.Run("dry run does not mutate", func(t *testing.T) {
		dryReq := supportRequest("9.0.0")
		dryReq.DryRun = true
		resp, err := srv.IngestServiceRules(ctx, dryReq)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_VALIDATED, resp.GetStatus())

		got, err := srv.GetServiceRules(ctx, &rulesv1.GetServiceRulesRequest{Service: "support"})
		require.NoError(t, err)
		assert.Equal(t, "1.0.0", got.GetRevision())
	})

	t.Run("all violations are returned", func(t *testing.T) {
		req := supportRequest("1.0.0")
		req.Rules = []*rulesv1.RouteRule{
			{Method: "GET", Match: "/a", Priority: 40000, Tuples: supportRule("/a", "can_access").GetTuples()},
			{Method: "BREW", Match: "/b", Priority: 1, Tuples: supportRule("/b", "can_access").GetTuples()},
		}
		_, err := srv.IngestServiceRules(ctx, req)
		st := status.Convert(err)
		assert.Equal(t, codes.InvalidArgument, st.Code())
		require.NotEmpty(t, st.Details())
		br, ok := st.Details()[0].(*errdetails.BadRequest)
		require.True(t, ok)
		assert.GreaterOrEqual(t, len(br.GetFieldViolations()), 2)
	})

	t.Run("legacy empty match returns FailedPrecondition", func(t *testing.T) {
		_, err := pgClient.Exec(ctx, `
			INSERT INTO federated_service (id, slug, description, tenant)
			VALUES ('00000000-0000-0000-0000-0000000000aa', 'legacy', '', NULL)
		`)
		require.NoError(t, err)
		_, err = pgClient.Exec(ctx, `
			INSERT INTO authorization_rule (id, revision, service_id, method, match, segment_count, static_prefix, path_regex, priority)
			VALUES ('00000000-0000-0000-0000-0000000000bb', '1.0.0', '00000000-0000-0000-0000-0000000000aa', 'GET', '', 0, '', '^$', 100)
		`)
		require.NoError(t, err)
		_, err = pgClient.Exec(ctx, `
			INSERT INTO authorization_rule_tuple (id, rule_id, user_resource_type, permission, object_resource_type, object_resource_id)
			VALUES ('00000000-0000-0000-0000-0000000000cc', '00000000-0000-0000-0000-0000000000bb', 'user', 'can_access', 'support/feature', 'kb')
		`)
		require.NoError(t, err)

		_, err = srv.GetServiceRules(ctx, &rulesv1.GetServiceRulesRequest{Service: "legacy"})
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	})

	t.Run("same revision with different content returns FailedPrecondition", func(t *testing.T) {
		diffReq := supportRequest("1.0.0")
		diffReq.Rules = []*rulesv1.RouteRule{supportRule("/support/different/{id}", "can_access")}
		resp, err := srv.IngestServiceRules(ctx, diffReq)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Nil(t, resp)
	})

	t.Run("unknown service returns NotFound", func(t *testing.T) {
		_, err := srv.GetServiceRules(ctx, &rulesv1.GetServiceRulesRequest{Service: "does-not-exist"})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("deterministic candidate tie-breaking across re-applies", func(t *testing.T) {
		// Exact collision at equal (method, match, priority): s.slug ASC must pick hook-service over support
		// across repeated force re-applies that regenerate random rule UUIDs.
		hookCollision := &rulesv1.IngestServiceRulesRequest{
			Version:  "1",
			Service:  "hook-service",
			Revision: "10.0.0",
			Force:    true,
			Rules: []*rulesv1.RouteRule{
				{
					Method:   "GET",
					Match:    "/api/v0/tiebreak/exact",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "service", ObjectResourceId: "portal"},
					},
				},
			},
		}
		supportCollision := &rulesv1.IngestServiceRulesRequest{
			Version:  "1",
			Service:  "support",
			Revision: "10.0.0",
			Force:    true,
			Rules: []*rulesv1.RouteRule{
				{
					Method:   "GET",
					Match:    "/api/v0/tiebreak/exact",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
					},
				},
				{
					Method:   "GET",
					Match:    "/api/v0/tiebreak/special",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "special"},
					},
				},
				{
					Method:   "GET",
					Match:    "/api/v0/tiebreak/{item_id}",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "{item_id}"},
					},
				},
				{
					Method:   "GET",
					Match:    "/api/v0/tiebreak/**",
					Priority: 100,
					Tuples: []*rulesv1.RuleTuple{
						{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "catchall"},
					},
				},
			},
		}

		mapper := rules.NewResourceMapper(repo, rules.NewRuleMatcher(), rules.NewTupleResolver())
		for range 5 {
			_, err := srv.IngestServiceRules(ctx, hookCollision)
			require.NoError(t, err)
			_, err = srv.IngestServiceRules(ctx, supportCollision)
			require.NoError(t, err)

			items, _, err := mapper.Map(ctx, "alice", "GET", "/api/v0/tiebreak/exact")
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "service:portal", items[0].Object, "hook-service should consistently win s.slug ASC tie-break")

			items, _, err = mapper.Map(ctx, "alice", "GET", "/api/v0/tiebreak/special")
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "support/feature:special", items[0].Object, "literal path should consistently beat placeholder via length(static_prefix) DESC")

			items, _, err = mapper.Map(ctx, "alice", "GET", "/api/v0/tiebreak/42")
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "support/feature:42", items[0].Object, "parameterized path should consistently beat terminal '**' catch-all")
		}
	})

	t.Run("metrics record bounded result labels", func(t *testing.T) {
		mfs, err := reg.Gather()
		require.NoError(t, err)

		counts := make(map[string]float64)
		for _, mf := range mfs {
			if mf.GetName() != "authz_rule_ingest_total" {
				continue
			}
			for _, m := range mf.GetMetric() {
				require.Len(t, m.GetLabel(), 1)
				assert.Equal(t, "result", m.GetLabel()[0].GetName())
				counts[m.GetLabel()[0].GetValue()] = m.GetCounter().GetValue()
			}
		}
		assert.Greater(t, counts["applied"], 0.0)
		assert.Greater(t, counts["skipped"], 0.0)
		assert.Greater(t, counts["validated"], 0.0)
		assert.Greater(t, counts["invalid"], 0.0)
	})
}
