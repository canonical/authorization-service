// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

//go:generate mockgen -build_flags=--mod=mod -package=mocks -destination=mocks/mock_rules_client.go github.com/canonical/identity-platform-api/gen/go/authz/v1 RuleIngestionServiceClient

package authz

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/metadata"

	rulesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/cmd/authz/mocks"
	"github.com/canonical/authorization-service/internal/model/rules"
)

func TestExecuteRulesApplyAndGet(t *testing.T) {
	t.Run("apply sends proto without credentials and prints warnings", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockClient := mocks.NewMockRuleIngestionServiceClient(ctrl)
		mockClient.EXPECT().
			IngestServiceRules(gomock.Any(), gomock.Any()).
			DoAndReturn(func(ctx context.Context, in *rulesv1.IngestServiceRulesRequest, _ ...any) (*rulesv1.IngestServiceRulesResponse, error) {
				_, hasMetadata := metadata.FromOutgoingContext(ctx)
				assert.False(t, hasMetadata)
				assert.True(t, in.GetDryRun())
				assert.True(t, in.GetForce())
				return &rulesv1.IngestServiceRulesResponse{
					Status:         rulesv1.RuleIngestStatus_RULE_INGEST_STATUS_APPLIED,
					ActiveRevision: "1.0.0",
					Warnings:       []string{"forced overwrite: replaced active revision 0.9.0"},
				}, nil
			})

		sf := rules.SeedFile{
			Version:  "1",
			Service:  "support",
			Revision: "1.0.0",
			Rules: []rules.SeedRule{
				{
					Method:   "GET",
					Match:    "/support/api",
					Priority: 100,
					Tuples:   []rules.SeedTuple{{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"}},
				},
			},
		}
		var out bytes.Buffer
		err := executeRulesApply(context.Background(), mockClient, sf, true, true, &out)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "RULE_INGEST_STATUS_APPLIED")
		assert.Contains(t, out.String(), "warning: forced overwrite")
	})

	t.Run("get outputs YAML without credentials", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		mockClient := mocks.NewMockRuleIngestionServiceClient(ctrl)
		mockClient.EXPECT().
			GetServiceRules(gomock.Any(), &rulesv1.GetServiceRulesRequest{Service: "support"}).
			DoAndReturn(func(ctx context.Context, _ *rulesv1.GetServiceRulesRequest, _ ...any) (*rulesv1.GetServiceRulesResponse, error) {
				_, hasMetadata := metadata.FromOutgoingContext(ctx)
				assert.False(t, hasMetadata)
				return &rulesv1.GetServiceRulesResponse{
					Version:  "1",
					Service:  "support",
					Revision: "1.0.0",
					Rules: []*rulesv1.RouteRule{
						{Method: "GET", Match: "/support/api", Priority: 100},
					},
				}, nil
			})

		var out bytes.Buffer
		err := executeRulesGet(context.Background(), mockClient, "support", &out)
		require.NoError(t, err)
		assert.Contains(t, out.String(), "service: support")
		assert.Contains(t, out.String(), "match: /support/api")
	})

	t.Run("runRulesApply fails fast on invalid local YAML without connecting", func(t *testing.T) {
		dir := t.TempDir()
		badFile := filepath.Join(dir, "bad.yaml")
		require.NoError(t, os.WriteFile(badFile, []byte("version: '1'\nservice: ''\n"), 0o600))

		rulesFile = badFile
		rulesService = ""
		rulesGRPCAddr = "127.0.0.1:1"
		err := runRulesApply(rulesApplyCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "local validation failed")
	})

	t.Run("runRulesApply rejects unknown YAML fields", func(t *testing.T) {
		dir := t.TempDir()
		badFile := filepath.Join(dir, "typo.yaml")
		require.NoError(t, os.WriteFile(badFile, []byte("version: '1'\nservice: support\nrevision: '1.0.0'\nunknown_field: true\nrules: []\n"), 0o600))

		rulesFile = badFile
		rulesService = ""
		err := runRulesApply(rulesApplyCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to parse rules YAML")
	})

	t.Run("runRulesApply rejects mismatched --service flag", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "rules.yaml")
		content := "version: '1'\nservice: support\nrevision: '1.0.0'\nrules:\n  - method: GET\n    match: /support/api\n    priority: 100\n    tuples:\n      - user_resource_type: user\n        permission: can_access\n        object_resource_type: support/feature\n        object_resource_id: kb\n"
		require.NoError(t, os.WriteFile(f, []byte(content), 0o600))

		rulesFile = f
		rulesService = "other-service"
		defer func() { rulesService = "" }()

		err := runRulesApply(rulesApplyCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "service mismatch")
	})

	t.Run("runRulesApply fails fast when backfill section is present", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "rules-with-backfill.yaml")
		content := "version: '1'\nservice: support\nrevision: '1.0.0'\nrules:\n  - method: GET\n    match: /support/api\n    priority: 100\n    tuples:\n      - user_resource_type: user\n        permission: can_access\n        object_resource_type: support/feature\n        object_resource_id: kb\nbackfill:\n  - object_resource_type: support/feature\n    role_types:\n      admin:\n        - can_access\n"
		require.NoError(t, os.WriteFile(f, []byte(content), 0o600))

		rulesFile = f
		rulesService = ""
		rulesGRPCAddr = "127.0.0.1:1"
		err := runRulesApply(rulesApplyCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "backfill mappings are applied only by 'seed'")
	})

	t.Run("runRulesApply fails on unreachable --grpc-addr", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		closedAddr := ln.Addr().String()
		require.NoError(t, ln.Close())

		dir := t.TempDir()
		f := filepath.Join(dir, "valid.yaml")
		content := "version: '1'\nservice: support\nrevision: '1.0.0'\nrules:\n  - method: GET\n    match: /support/api\n    priority: 100\n    tuples:\n      - user_resource_type: user\n        permission: can_access\n        object_resource_type: support/feature\n        object_resource_id: kb\n"
		require.NoError(t, os.WriteFile(f, []byte(content), 0o600))

		rulesFile = f
		rulesService = "support"
		rulesGRPCAddr = closedAddr
		defer func() { rulesService = "" }()

		rulesApplyCmd.SetContext(context.Background())
		err = runRulesApply(rulesApplyCmd, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "IngestServiceRules failed")
	})

	t.Run("resolveGetServiceSlug supports --service flag and positional arg", func(t *testing.T) {
		slug, err := resolveGetServiceSlug("support", nil)
		require.NoError(t, err)
		assert.Equal(t, "support", slug)

		slug, err = resolveGetServiceSlug("", []string{"support"})
		require.NoError(t, err)
		assert.Equal(t, "support", slug)

		slug, err = resolveGetServiceSlug("support", []string{"support"})
		require.NoError(t, err)
		assert.Equal(t, "support", slug)

		_, err = resolveGetServiceSlug("support", []string{"other"})
		require.Error(t, err)

		_, err = resolveGetServiceSlug("", nil)
		require.Error(t, err)
	})
}
