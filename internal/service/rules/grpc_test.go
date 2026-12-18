// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	openfgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	rulesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/repository"
)

type fakeFGAWithWrapper struct {
	openfga.OpenFGAClientInterface
	typeDefs []openfgaSdk.TypeDefinition
}

func (f *fakeFGAWithWrapper) ReadAuthorizationModel(_ context.Context) client.SdkClientReadAuthorizationModelRequestInterface {
	return &fakeReadModelReq{parent: f}
}

func (f *fakeFGAWithWrapper) ReadLatestAuthorizationModel(_ context.Context) client.SdkClientReadLatestAuthorizationModelRequestInterface {
	return &fakeReadLatestModelReq{parent: f}
}

type fakeReadModelReq struct {
	client.SdkClientReadAuthorizationModelRequestInterface
	parent *fakeFGAWithWrapper
}

func (r *fakeReadModelReq) Execute() (*client.ClientReadAuthorizationModelResponse, error) {
	return &client.ClientReadAuthorizationModelResponse{
		AuthorizationModel: &openfgaSdk.AuthorizationModel{TypeDefinitions: r.parent.typeDefs},
	}, nil
}

type fakeReadLatestModelReq struct {
	client.SdkClientReadLatestAuthorizationModelRequestInterface
	parent *fakeFGAWithWrapper
}

func (r *fakeReadLatestModelReq) Execute() (*client.ClientReadAuthorizationModelResponse, error) {
	return &client.ClientReadAuthorizationModelResponse{
		AuthorizationModel: &openfgaSdk.AuthorizationModel{TypeDefinitions: r.parent.typeDefs},
	}, nil
}

type fakeDB struct {
	postgres.DBClientInterface
}

func (f *fakeDB) Begin(context.Context) (pgx.Tx, error) { return &fakeTx{}, nil }

type fakeTx struct{}

func (f *fakeTx) Begin(context.Context) (pgx.Tx, error) { return f, nil }
func (f *fakeTx) Commit(context.Context) error          { return nil }
func (f *fakeTx) Rollback(context.Context) error        { return nil }
func (f *fakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	return 0, nil
}
func (f *fakeTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults { return nil }
func (f *fakeTx) LargeObjects() pgx.LargeObjects                         { return pgx.LargeObjects{} }
func (f *fakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	return nil, nil
}
func (f *fakeTx) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (f *fakeTx) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, nil }
func (f *fakeTx) QueryRow(context.Context, string, ...any) pgx.Row        { return nil }
func (f *fakeTx) Conn() *pgx.Conn                                         { return nil }

type fakeRuleRepo struct {
	activeRev   string
	stored      *rules.StoredServiceRules
	replaced    int
	metadata    []rules.RuleMetadata
	metadataErr error
}

func (r *fakeRuleRepo) UpsertFederatedService(_ context.Context, _ pgx.Tx, _, _ string) (string, error) {
	return "svc-id", nil
}

func (r *fakeRuleRepo) LockFederatedService(context.Context, pgx.Tx, string) error { return nil }

func (r *fakeRuleRepo) GetCurrentRevision(context.Context, pgx.Tx, string) (string, bool, error) {
	if r.activeRev == "" {
		return "", false, nil
	}
	return r.activeRev, true, nil
}

func (r *fakeRuleRepo) GetCurrentRules(context.Context, pgx.Tx, string) (*rules.StoredServiceRules, error) {
	if r.stored == nil {
		return nil, repository.ErrServiceRulesNotFound
	}
	return r.stored, nil
}

func (r *fakeRuleRepo) ReplaceServiceRules(_ context.Context, _ pgx.Tx, _, rev string, compiled []rules.CompiledRuleWithTuples) error {
	r.activeRev = rev
	r.replaced++
	stored := &rules.StoredServiceRules{Service: "support", Revision: rev}
	for _, cr := range compiled {
		rule := rules.SeedRule{Method: cr.Method, Match: cr.Match, Priority: cr.Priority}
		for _, ct := range cr.Tuples {
			rule.Tuples = append(rule.Tuples, rules.SeedTuple(ct))
		}
		stored.Rules = append(stored.Rules, rule)
	}
	r.stored = stored
	return nil
}

func (r *fakeRuleRepo) GetServiceRulesBySlug(_ context.Context, _ string) (*rules.StoredServiceRules, error) {
	if r.stored == nil {
		return nil, repository.ErrServiceRulesNotFound
	}
	return r.stored, nil
}

func (r *fakeRuleRepo) GetActiveRuleMetadata(_ context.Context, _ string) ([]rules.RuleMetadata, error) {
	if r.metadataErr != nil {
		return nil, r.metadataErr
	}
	return r.metadata, nil
}

func validIngestReq(rev string, dryRun bool) *rulesv1.IngestServiceRulesRequest {
	return &rulesv1.IngestServiceRulesRequest{
		Version:     "1",
		Service:     "support",
		Revision:    rev,
		Description: "Support rules",
		DryRun:      dryRun,
		Rules: []*rulesv1.RouteRule{
			{
				Method:   "GET",
				Match:    "/support/api/{id}",
				Priority: 100,
				Tuples: []*rulesv1.RuleTuple{
					{
						UserResourceType:   "user",
						Permission:         "can_access",
						ObjectResourceType: "support/feature",
						ObjectResourceId:   "{id}",
					},
				},
			},
		},
	}
}

func defaultTypeDefs() []openfgaSdk.TypeDefinition {
	return []openfgaSdk.TypeDefinition{
		{Type: "user"},
		{Type: "support/feature", Relations: &map[string]openfgaSdk.Userset{"can_access": {}}},
	}
}

func newTestRuleIngestionServer(repo RuleIngestRepository) *RuleIngestionServer {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	fga := &fakeFGAWithWrapper{typeDefs: defaultTypeDefs()}
	return NewRuleIngestionServer(fga, "model-1", &fakeDB{}, repo, nil, logger)
}

func TestRuleIngestionServer_IngestServiceRules(t *testing.T) {
	t.Run("accepts a request without credentials", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Equal(t, 1, repo.replaced)
	})

	t.Run("accepts any service slug", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)
		req := validIngestReq("1.0.0", false)
		req.Service = "support"
		req.Rules[0].Tuples[0].ObjectResourceType = "support/feature"

		resp, err := srv.IngestServiceRules(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
	})

	t.Run("invalid request returns BadRequest and does not mutate", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)
		req := validIngestReq("1.0.0", false)
		req.Rules[0].Match = "/support/api/bad path"
		req.Rules[0].Tuples[0].ObjectResourceId = "kb"
		req.Rules[0].Tuples[0].Permission = "nonexistent_perm"

		_, err := srv.IngestServiceRules(context.Background(), req)
		st := status.Convert(err)
		assert.Equal(t, codes.InvalidArgument, st.Code())
		require.NotEmpty(t, st.Details())
		br, ok := st.Details()[0].(*errdetails.BadRequest)
		require.True(t, ok)
		assert.Len(t, br.GetFieldViolations(), 2)
		assert.Equal(t, 0, repo.replaced)
	})

	t.Run("dry_run validates without mutating", func(t *testing.T) {
		repo := &fakeRuleRepo{activeRev: "1.0.0", stored: &rules.StoredServiceRules{Revision: "1.0.0"}}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", true))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_VALIDATED, resp.GetStatus())
		assert.Equal(t, "1.0.0", resp.GetActiveRevision())
		assert.Equal(t, 0, repo.replaced)
	})

	t.Run("rollforward applies newer and skips older", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Equal(t, 1, repo.replaced)

		respOlder, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.5.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED, respOlder.GetStatus())
		assert.Equal(t, "2.0.0", respOlder.GetActiveRevision())
		assert.Equal(t, 1, repo.replaced)
	})

	t.Run("equal revision with identical content is skipped", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED, resp.GetStatus())
		assert.Equal(t, 1, repo.replaced)
	})

	t.Run("equal revision with different content is rejected", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)

		req := validIngestReq("2.0.0", false)
		req.Rules[0].Match = "/support/api/other"
		req.Rules[0].Tuples[0].ObjectResourceId = "kb"
		resp, err := srv.IngestServiceRules(context.Background(), req)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Nil(t, resp)
		assert.Equal(t, 1, repo.replaced)
	})

	t.Run("force overwrites a newer revision", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)

		req := validIngestReq("1.0.0", false)
		req.Force = true
		resp, err := srv.IngestServiceRules(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Equal(t, "1.0.0", resp.GetActiveRevision())
		assert.Contains(t, resp.GetWarnings(), "forced overwrite: replaced active revision 2.0.0")
		assert.Equal(t, 2, repo.replaced)
	})

	t.Run("force does not bypass validation", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)

		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)

		req := validIngestReq("1.0.0", false)
		req.Force = true
		req.Rules[0].Tuples[0].Permission = "nonexistent_perm"
		_, err = srv.IngestServiceRules(context.Background(), req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Equal(t, 1, repo.replaced)
	})

	t.Run("returns overlap warnings and applies", func(t *testing.T) {
		repo := &fakeRuleRepo{
			metadata: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/support/api/{id}", StaticPrefix: "/support/api/", SegmentCount: 3, RuleIndex: 0},
			},
		}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		require.Len(t, resp.GetWarnings(), 1)
		assert.Contains(t, resp.GetWarnings()[0], "path collision")
		assert.Contains(t, resp.GetWarnings()[0], "hook-service")
	})
}

func TestRuleIngestionServer_GetServiceRules(t *testing.T) {
	t.Run("returns stored rules without credentials", func(t *testing.T) {
		repo := &fakeRuleRepo{
			stored: &rules.StoredServiceRules{
				Service:     "support",
				Revision:    "2.0.0",
				Description: "Support rules",
				Rules: []rules.SeedRule{
					{
						Method:   "GET",
						Match:    "/support/api",
						Priority: 100,
						Tuples:   []rules.SeedTuple{{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"}},
					},
				},
			},
		}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.GetServiceRules(context.Background(), &rulesv1.GetServiceRulesRequest{Service: "support"})
		require.NoError(t, err)
		assert.Equal(t, "2.0.0", resp.GetRevision())
		require.Len(t, resp.GetRules(), 1)
		assert.Equal(t, "/support/api", resp.GetRules()[0].GetMatch())
	})

	t.Run("returns NotFound for an unknown service", func(t *testing.T) {
		srv := newTestRuleIngestionServer(&fakeRuleRepo{})
		_, err := srv.GetServiceRules(context.Background(), &rulesv1.GetServiceRulesRequest{Service: "unknown"})
		assert.Equal(t, codes.NotFound, status.Code(err))
	})

	t.Run("returns FailedPrecondition for legacy empty match", func(t *testing.T) {
		repo := &fakeRuleRepo{
			stored: &rules.StoredServiceRules{
				Service:  "support",
				Revision: "1.0.0",
				Rules:    []rules.SeedRule{{Method: "GET", Match: "", Priority: 100}},
			},
		}
		srv := newTestRuleIngestionServer(repo)

		_, err := srv.GetServiceRules(context.Background(), &rulesv1.GetServiceRulesRequest{Service: "support"})
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	})

	t.Run("rejects malformed service slugs", func(t *testing.T) {
		srv := newTestRuleIngestionServer(&fakeRuleRepo{})
		for _, badSlug := range []string{"", "bad/slug", "bad:slug", "bad slug", "-leading"} {
			_, err := srv.GetServiceRules(context.Background(), &rulesv1.GetServiceRulesRequest{Service: badSlug})
			assert.Equal(t, codes.InvalidArgument, status.Code(err), "slug=%q", badSlug)
		}
	})
}

type recordingRuleMetrics struct {
	results []string
}

func (m *recordingRuleMetrics) RecordRuleIngest(result string, _ time.Duration) {
	m.results = append(m.results, result)
}

func TestRuleIngestionServer_SlugMetricsLogsAndFieldViolations(t *testing.T) {
	t.Run("rejects invalid service slug and records invalid metric", func(t *testing.T) {
		rec := &recordingRuleMetrics{}
		srv := NewRuleIngestionServer(&fakeFGAWithWrapper{}, "", &fakeDB{}, &fakeRuleRepo{}, rec, slog.New(slog.NewTextHandler(io.Discard, nil)))

		for _, badSlug := range []string{"bad/slug", "bad:slug", "bad#slug", "bad slug", "-bad"} {
			req := validIngestReq("1.0.0", false)
			req.Service = badSlug
			_, err := srv.IngestServiceRules(context.Background(), req)
			st := status.Convert(err)
			assert.Equal(t, codes.InvalidArgument, st.Code(), "slug=%q", badSlug)
			require.NotEmpty(t, st.Details())
			br, ok := st.Details()[0].(*errdetails.BadRequest)
			require.True(t, ok)
			assert.Equal(t, "service", br.GetFieldViolations()[0].GetField())
		}
		assert.Equal(t, []string{"invalid", "invalid", "invalid", "invalid", "invalid"}, rec.results)
	})

	t.Run("validation errors omit empty file suffix and report accurate fields", func(t *testing.T) {
		srv := newTestRuleIngestionServer(&fakeRuleRepo{})
		req := validIngestReq("", false)
		req.Version = "2"

		_, err := srv.IngestServiceRules(context.Background(), req)
		st := status.Convert(err)
		assert.Equal(t, codes.InvalidArgument, st.Code())
		assert.NotContains(t, st.Message(), "in file ")

		require.NotEmpty(t, st.Details())
		br, ok := st.Details()[0].(*errdetails.BadRequest)
		require.True(t, ok)
		fields := make(map[string]bool)
		for _, v := range br.GetFieldViolations() {
			fields[v.GetField()] = true
			assert.NotContains(t, v.GetDescription(), "in file ")
		}
		assert.True(t, fields["version"])
		assert.True(t, fields["revision"])
	})

	t.Run("logs peer and request_id and records metric labels across outcomes", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		rec := &recordingRuleMetrics{}
		repo := &fakeRuleRepo{}
		fga := &fakeFGAWithWrapper{
			typeDefs: []openfgaSdk.TypeDefinition{
				{Type: "user"},
				{Type: "support/feature", Relations: &map[string]openfgaSdk.Userset{"can_access": {}}},
			},
		}
		srv := NewRuleIngestionServer(fga, "", &fakeDB{}, repo, rec, logger)

		ctx := peer.NewContext(context.Background(), &peer.Peer{
			Addr: &net.TCPAddr{IP: net.ParseIP("10.0.0.42"), Port: 54321},
		})
		ctx = metadata.NewIncomingContext(ctx, metadata.Pairs("x-request-id", "req-abc-123"))

		// 1. dry-run -> validated
		_, err := srv.IngestServiceRules(ctx, validIngestReq("1.0.0", true))
		require.NoError(t, err)

		// 2. apply -> applied
		_, err = srv.IngestServiceRules(ctx, validIngestReq("1.0.0", false))
		require.NoError(t, err)

		// 3. identical re-apply -> skipped
		_, err = srv.IngestServiceRules(ctx, validIngestReq("1.0.0", false))
		require.NoError(t, err)

		// 4. same revision different content -> FailedPrecondition + invalid metric
		diff := validIngestReq("1.0.0", false)
		diff.Rules[0].Match = "/support/other/{id}"
		_, err = srv.IngestServiceRules(ctx, diff)
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))

		assert.Equal(t, []string{"validated", "applied", "skipped", "invalid"}, rec.results)
		assert.Contains(t, logBuf.String(), `"peer":"10.0.0.42:54321"`)
		assert.Contains(t, logBuf.String(), `"request_id":"req-abc-123"`)
	})

	t.Run("rejects disallowed userResourceType and 3-segment objectResourceType via live OpenFGA model metadata", func(t *testing.T) {
		roleRelMeta := map[string]openfgaSdk.RelationMetadata{
			"assignee": {
				DirectlyRelatedUserTypes: &[]openfgaSdk.RelationReference{
					{Type: "user"},
				},
			},
		}
		relMeta := map[string]openfgaSdk.RelationMetadata{
			"can_access": {
				DirectlyRelatedUserTypes: &[]openfgaSdk.RelationReference{
					{Type: "user"},
					{Type: "role", Relation: openfgaSdk.PtrString("assignee")},
				},
			},
		}
		fga := &fakeFGAWithWrapper{
			typeDefs: []openfgaSdk.TypeDefinition{
				{Type: "user"},
				{Type: "group"},
				{
					Type:      "role",
					Relations: &map[string]openfgaSdk.Userset{"assignee": {}},
					Metadata:  &openfgaSdk.Metadata{Relations: &roleRelMeta},
				},
				{
					Type:      "support/feature",
					Relations: &map[string]openfgaSdk.Userset{"can_access": {}},
					Metadata:  &openfgaSdk.Metadata{Relations: &relMeta},
				},
			},
		}
		srv := NewRuleIngestionServer(fga, "", &fakeDB{}, &fakeRuleRepo{}, nil, nil)

		badSubjectReq := validIngestReq("1.0.0", false)
		badSubjectReq.Rules[0].Tuples[0].UserResourceType = "group"
		_, err := srv.IngestServiceRules(context.Background(), badSubjectReq)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.ErrorContains(t, err, `userResourceType "group" is not an allowed subject type`)

		threeSegReq := validIngestReq("1.0.0", false)
		threeSegReq.Rules[0].Tuples[0].ObjectResourceType = "tenantX/support/feature"
		_, err = srv.IngestServiceRules(context.Background(), threeSegReq)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.ErrorContains(t, err, `must be <type> or <service>/<type>`)
	})

	t.Run("resolves per-app userset and computed union in live OpenFGA model", func(t *testing.T) {
		emptyThis := map[string]any{}
		groupRelMeta := map[string]openfgaSdk.RelationMetadata{
			"member": {
				DirectlyRelatedUserTypes: &[]openfgaSdk.RelationReference{{Type: "user"}},
			},
		}
		featureRelMeta := map[string]openfgaSdk.RelationMetadata{
			"can_administer": {
				DirectlyRelatedUserTypes: &[]openfgaSdk.RelationReference{{Type: "user"}},
			},
			"can_access": {
				DirectlyRelatedUserTypes: &[]openfgaSdk.RelationReference{
					{Type: "support/group", Relation: openfgaSdk.PtrString("member")},
				},
			},
		}
		fga := &fakeFGAWithWrapper{
			typeDefs: []openfgaSdk.TypeDefinition{
				{Type: "user"},
				{
					Type:      "support/group",
					Relations: &map[string]openfgaSdk.Userset{"member": {This: &emptyThis}},
					Metadata:  &openfgaSdk.Metadata{Relations: &groupRelMeta},
				},
				{
					Type: "support/feature",
					Relations: &map[string]openfgaSdk.Userset{
						"can_administer": {This: &emptyThis},
						"can_access": {
							Union: &openfgaSdk.Usersets{
								Child: []openfgaSdk.Userset{
									{This: &emptyThis},
									{ComputedUserset: &openfgaSdk.ObjectRelation{Relation: openfgaSdk.PtrString("can_administer")}},
								},
							},
						},
					},
					Metadata: &openfgaSdk.Metadata{Relations: &featureRelMeta},
				},
			},
		}
		srv := NewRuleIngestionServer(fga, "", &fakeDB{}, &fakeRuleRepo{}, nil, nil)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
	})
}

func TestRuleIngestionServer_ReviewEdgeCases(t *testing.T) {
	t.Run("rejects requests exceeding MaxRulesPerRequest", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)
		req := validIngestReq("1.0.0", false)
		req.Rules = make([]*rulesv1.RouteRule, MaxRulesPerRequest+1)
		for i := range req.Rules {
			req.Rules[i] = validIngestReq("1.0.0", false).Rules[0]
		}

		_, err := srv.IngestServiceRules(context.Background(), req)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.ErrorContains(t, err, "exceeds maximum")
		assert.Equal(t, 0, repo.replaced)
	})

	t.Run("dry_run returns SKIPPED for older and identical revisions and FailedPrecondition with ErrorInfo on conflict", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)
		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", false))
		require.NoError(t, err)

		olderDry, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", true))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED, olderDry.GetStatus())
		assert.Equal(t, "2.0.0", olderDry.GetActiveRevision())

		sameDry, err := srv.IngestServiceRules(context.Background(), validIngestReq("2.0.0", true))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_SKIPPED, sameDry.GetStatus())

		diffDry := validIngestReq("2.0.0", true)
		diffDry.Rules[0].Match = "/support/other/{id}"
		resp, err := srv.IngestServiceRules(context.Background(), diffDry)
		require.Nil(t, resp)
		st := status.Convert(err)
		assert.Equal(t, codes.FailedPrecondition, st.Code())
		require.Len(t, st.Details(), 1)
		info, ok := st.Details()[0].(*errdetails.ErrorInfo)
		require.True(t, ok)
		assert.Equal(t, "REJECTED_SAME_REVISION", info.GetReason())
		assert.Equal(t, errorInfoDomain, info.GetDomain())
		assert.Equal(t, map[string]string{"active_revision": "2.0.0", "service": "support"}, info.GetMetadata())

		forceDry := validIngestReq("1.0.0", true)
		forceDry.Force = true
		forceDryResp, err := srv.IngestServiceRules(context.Background(), forceDry)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_VALIDATED, forceDryResp.GetStatus())
		assert.Contains(t, forceDryResp.GetWarnings(), "forced overwrite: replaced active revision 2.0.0")
	})

	t.Run("force with newer revision does not emit forced overwrite warning", func(t *testing.T) {
		repo := &fakeRuleRepo{}
		srv := newTestRuleIngestionServer(repo)
		_, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", false))
		require.NoError(t, err)

		req := validIngestReq("2.0.0", false)
		req.Force = true
		resp, err := srv.IngestServiceRules(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Empty(t, resp.GetWarnings())
	})

	t.Run("overlap query failure adds warning instead of silent nil", func(t *testing.T) {
		repo := &fakeRuleRepo{metadataErr: errors.New("db timeout")}
		srv := newTestRuleIngestionServer(repo)

		resp, err := srv.IngestServiceRules(context.Background(), validIngestReq("1.0.0", false))
		require.NoError(t, err)
		assert.Equal(t, rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED, resp.GetStatus())
		assert.Equal(t, []string{"overlap check did not run: failed to query active rules"}, resp.GetWarnings())
	})

	t.Run("reads request_id from interceptor context before incoming metadata", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&logBuf, nil))
		fga := &fakeFGAWithWrapper{typeDefs: defaultTypeDefs()}
		srv := NewRuleIngestionServer(fga, "", &fakeDB{}, &fakeRuleRepo{}, nil, logger)

		ctx := logging.ContextWithRequestID(context.Background(), "ctx-req-id-999")
		_, err := srv.IngestServiceRules(ctx, validIngestReq("1.0.0", true))
		require.NoError(t, err)
		assert.Contains(t, logBuf.String(), `"request_id":"ctx-req-id-999"`)
	})
}
