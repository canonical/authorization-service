//go:build integration

// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package check

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"testing"
	"time"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/openfga/language/pkg/go/transformer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1alpha"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"

	v1 "github.com/canonical/authorization-service/api/v1"
	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/service/authz"
	grpcserver "github.com/canonical/authorization-service/server/grpc"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestBatchCheck_Integration(t *testing.T) {
	ctx := context.Background()

	fgaReq := testcontainers.ContainerRequest{
		Image:        "openfga/openfga:v1.14.1",
		ExposedPorts: []string{"8080/tcp"},
		Cmd:          []string{"run"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
	}
	fgaCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: fgaReq,
		Started:          true,
	})
	require.NoError(t, err)
	defer func() { _ = fgaCtr.Terminate(ctx) }()

	fgaPort, err := fgaCtr.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	fgaHost, err := fgaCtr.Host(ctx)
	require.NoError(t, err)
	fgaAddr := fmt.Sprintf("http://%s", net.JoinHostPort(fgaHost, fgaPort.Port()))

	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: fgaAddr})
	require.NoError(t, err)

	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "batch-check-store"}).Execute()
	require.NoError(t, err)
	storeID := store.GetId()
	require.NoError(t, fgaClient.SetStoreId(storeID))

	cfg := &config.Config{
		OpenFGA: &config.OpenFGAConfig{Address: fgaAddr, Timeout: 10 * time.Second},
	}
	require.NoError(t, cmdauthz.WriteAuthorizationModel(ctx, storeID, cfg, suite.TestLogger))

	_, err = fgaClient.Write(ctx).Body(client.ClientWriteRequest{
		Writes: []client.ClientTupleKey{
			{User: "user:u-alice", Relation: "viewer", Object: "generic-asset:doc-1"},
			{User: "group:g-eng#member", Relation: "assignee", Object: "role:r-eng"},
			{User: "role:r-eng#assignee", Relation: "editor", Object: "generic-asset:doc-2"},
		},
	}).Execute()
	require.NoError(t, err)

	reg := metrics.NewRegistry()
	extAuthz := authz.NewExternalAuthzService(nil, nil, nil, fgaClient, false, nil, suite.TestLogger, noop.NewTracerProvider().Tracer("test"))
	batchSvc := authz.NewBatchCheckService(fgaClient, 10*time.Second, metrics.NewBatchCheckRecorder(reg), suite.TestLogger, noop.NewTracerProvider().Tracer("test"))

	srv, err := grpcserver.NewServer(
		&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0, Development: false},
		suite.TestLogger,
		reg,
		grpcserver.WithExternalAuthz(extAuthz),
		grpcserver.WithBatchCheckService(batchSvc),
	)
	require.NoError(t, err)
	go func() { _ = srv.Start() }()
	defer srv.Stop()

	conn, err := grpc.NewClient(srv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	checkClient := v1.NewAuthorizationCheckServiceClient(conn)

	t.Run("mixed allow deny contextual tuples and per-item error isolation", func(t *testing.T) {
		resp, err := checkClient.BatchCheck(ctx, &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{
				// 0: direct allow
				{User: "user:u-alice", Relation: "viewer", Object: "generic-asset:doc-1"},
				// 1: denied
				{User: "user:u-alice", Relation: "editor", Object: "generic-asset:doc-1"},
				// 2: allowed via contextual user -> group#member -> role#assignee -> generic-asset:doc-2
				{
					User:     "user:u-bob",
					Relation: "editor",
					Object:   "generic-asset:doc-2",
					ContextualTuples: []*v1.TupleKey{
						{User: "user:u-bob", Relation: "member", Object: "group:g-eng"},
					},
				},
				// 3: invalid relation triggers per-item OpenFGA error isolated without failing batch
				{User: "user:u-alice", Relation: "nonexistent_rel", Object: "generic-asset:doc-1"},
			},
		})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 4)

		assert.True(t, resp.GetResults()[0].GetAllowed())
		assert.Empty(t, resp.GetResults()[0].GetError())

		assert.False(t, resp.GetResults()[1].GetAllowed())
		assert.Empty(t, resp.GetResults()[1].GetError())

		assert.True(t, resp.GetResults()[2].GetAllowed())
		assert.Empty(t, resp.GetResults()[2].GetError())

		assert.False(t, resp.GetResults()[3].GetAllowed())
		assert.NotEmpty(t, resp.GetResults()[3].GetError())
	})

	t.Run("50-check boundary succeeds and 51 checks fails InvalidArgument", func(t *testing.T) {
		checks50 := make([]*v1.BatchCheckItem, authz.MaxBatchCheckItems)
		for i := range checks50 {
			obj := "generic-asset:doc-1"
			if i%2 == 1 {
				obj = "generic-asset:doc-other"
			}
			checks50[i] = &v1.BatchCheckItem{
				User:     "user:u-alice",
				Relation: "viewer",
				Object:   obj,
			}
		}

		resp, err := checkClient.BatchCheck(ctx, &v1.BatchCheckRequest{Checks: checks50})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), authz.MaxBatchCheckItems)
		for i, res := range resp.GetResults() {
			assert.Equal(t, i%2 == 0, res.GetAllowed())
			assert.Empty(t, res.GetError())
		}

		checks51 := append(checks50, &v1.BatchCheckItem{
			User:     "user:u-alice",
			Relation: "viewer",
			Object:   "generic-asset:doc-1",
		})
		_, err = checkClient.BatchCheck(ctx, &v1.BatchCheckRequest{Checks: checks51})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("reflection enabled unconditionally when Development is false", func(t *testing.T) {
		reflClient := reflectionpb.NewServerReflectionClient(conn)
		stream, err := reflClient.ServerReflectionInfo(ctx)
		require.NoError(t, err)

		require.NoError(t, stream.Send(&reflectionpb.ServerReflectionRequest{
			MessageRequest: &reflectionpb.ServerReflectionRequest_ListServices{
				ListServices: "",
			},
		}))
		resp, err := stream.Recv()
		require.NoError(t, err)

		var names []string
		for _, s := range resp.GetListServicesResponse().GetService() {
			names = append(names, s.GetName())
		}
		assert.Contains(t, names, "authorization.service.api.v1.AuthorizationCheckService")
		assert.Contains(t, names, "envoy.service.auth.v3.Authorization")
	})

	t.Run("condition context evaluation against conditioned OpenFGA model", func(t *testing.T) {
		condStore, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "batch-check-cond-store"}).Execute()
		require.NoError(t, err)

		condClient, err := client.NewSdkClient(&client.ClientConfiguration{
			ApiUrl:  fgaAddr,
			StoreId: condStore.GetId(),
		})
		require.NoError(t, err)

		const condDSL = `model
  schema 1.1

type user

type document
  relations
    define viewer: [user with email_domain_match]

condition email_domain_match(user_email: string, allowed_domain: string) {
  user_email.endsWith("@" + allowed_domain)
}
`
		protoModel, err := transformer.TransformDSLToProto(condDSL)
		require.NoError(t, err)

		rawModel, err := protojson.Marshal(protoModel)
		require.NoError(t, err)

		var writeModelReq client.ClientWriteAuthorizationModelRequest
		require.NoError(t, json.Unmarshal(rawModel, &writeModelReq))

		modelResp, err := condClient.WriteAuthorizationModel(ctx).Body(writeModelReq).Execute()
		require.NoError(t, err)
		condClient.SetAuthorizationModelId(modelResp.GetAuthorizationModelId())

		_, err = condClient.Write(ctx).Body(client.ClientWriteRequest{
			Writes: []client.ClientTupleKey{
				{
					User:     "user:u-alice",
					Relation: "viewer",
					Object:   "document:doc-cond",
					Condition: &openfga.RelationshipCondition{
						Name:    "email_domain_match",
						Context: &map[string]any{"allowed_domain": "canonical.com"},
					},
				},
			},
		}).Execute()
		require.NoError(t, err)

		condReg := metrics.NewRegistry()
		condSvc := authz.NewBatchCheckService(condClient, 10*time.Second, metrics.NewBatchCheckRecorder(condReg), suite.TestLogger, noop.NewTracerProvider().Tracer("test"))
		condSrv, err := grpcserver.NewServer(
			&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0, Development: false},
			suite.TestLogger,
			condReg,
			grpcserver.WithBatchCheckService(condSvc),
		)
		require.NoError(t, err)
		go func() { _ = condSrv.Start() }()
		defer condSrv.Stop()

		condConn, err := grpc.NewClient(condSrv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() { _ = condConn.Close() }()

		condCheckClient := v1.NewAuthorizationCheckServiceClient(condConn)

		allowCtx, err := structpb.NewStruct(map[string]any{"user_email": "alice@canonical.com"})
		require.NoError(t, err)
		denyCtx, err := structpb.NewStruct(map[string]any{"user_email": "alice@example.org"})
		require.NoError(t, err)

		resp, err := condCheckClient.BatchCheck(ctx, &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{
				{User: "user:u-alice", Relation: "viewer", Object: "document:doc-cond", Context: allowCtx},
				{User: "user:u-alice", Relation: "viewer", Object: "document:doc-cond", Context: denyCtx},
				// Missing required condition parameter yields isolated per-item error
				{User: "user:u-alice", Relation: "viewer", Object: "document:doc-cond"},
			},
		})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 3)

		assert.True(t, resp.GetResults()[0].GetAllowed())
		assert.Empty(t, resp.GetResults()[0].GetError())

		assert.False(t, resp.GetResults()[1].GetAllowed())
		assert.Empty(t, resp.GetResults()[1].GetError())

		assert.False(t, resp.GetResults()[2].GetAllowed())
		assert.NotEmpty(t, resp.GetResults()[2].GetError())
	})
}
