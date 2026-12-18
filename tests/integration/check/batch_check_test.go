//go:build integration

// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package check

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	v1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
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
			{User: "user:u-alice", Relation: "can_view", Object: "generic-asset:doc-1"},
			{User: "group:g-eng#member", Relation: "assignee", Object: "role:r-eng"},
			{User: "role:r-eng#assignee", Relation: "can_edit", Object: "generic-asset:doc-2"},
		},
	}).Execute()
	require.NoError(t, err)

	reg := metrics.NewRegistry()
	extAuthz := authz.NewExternalAuthzService(nil, nil, nil, fgaClient, nil, suite.TestLogger, noop.NewTracerProvider().Tracer("test"))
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
				{Subject: "user:u-alice", Relation: "can_view", Object: "generic-asset:doc-1"},
				// 1: denied
				{Subject: "user:u-alice", Relation: "can_edit", Object: "generic-asset:doc-1"},
				// 2: allowed via contextual user -> group#member -> role#assignee -> generic-asset:doc-2
				{
					Subject:  "user:u-bob",
					Relation: "can_edit",
					Object:   "generic-asset:doc-2",
					ContextualTuples: []*v1.TupleKey{
						{Subject: "user:u-bob", Relation: "member", Object: "group:g-eng"},
					},
				},
				// 3: invalid relation triggers per-item OpenFGA error isolated without failing batch
				{Subject: "user:u-alice", Relation: "nonexistent_rel", Object: "generic-asset:doc-1"},
			},
		})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 4)

		assert.True(t, resp.GetResults()[0].GetAllowed())
		assert.Empty(t, resp.GetResults()[0].GetError())
		assert.Equal(t, v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNSPECIFIED, resp.GetResults()[0].GetErrorCode())

		assert.False(t, resp.GetResults()[1].GetAllowed())
		assert.Empty(t, resp.GetResults()[1].GetError())
		assert.Equal(t, v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNSPECIFIED, resp.GetResults()[1].GetErrorCode())

		assert.True(t, resp.GetResults()[2].GetAllowed())
		assert.Empty(t, resp.GetResults()[2].GetError())
		assert.Equal(t, v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNSPECIFIED, resp.GetResults()[2].GetErrorCode())

		assert.False(t, resp.GetResults()[3].GetAllowed())
		assert.NotEmpty(t, resp.GetResults()[3].GetError())
		assert.Equal(t, v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INPUT_ERROR, resp.GetResults()[3].GetErrorCode())
	})

	t.Run("50-check boundary succeeds and 51 checks fails InvalidArgument", func(t *testing.T) {
		checks50 := make([]*v1.BatchCheckItem, 50)
		for i := range checks50 {
			obj := "generic-asset:doc-1"
			if i%2 == 1 {
				obj = "generic-asset:doc-other"
			}
			checks50[i] = &v1.BatchCheckItem{
				Subject:  "user:u-alice",
				Relation: "can_view",
				Object:   obj,
			}
		}

		resp, err := checkClient.BatchCheck(ctx, &v1.BatchCheckRequest{Checks: checks50})
		require.NoError(t, err)
		require.Len(t, resp.GetResults(), 50)
		for i, res := range resp.GetResults() {
			assert.Equal(t, i%2 == 0, res.GetAllowed())
			assert.Empty(t, res.GetError())
			assert.Equal(t, v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNSPECIFIED, res.GetErrorCode())
		}

		checks51 := append(checks50, &v1.BatchCheckItem{
			Subject:  "user:u-alice",
			Relation: "can_view",
			Object:   "generic-asset:doc-1",
		})
		_, err = checkClient.BatchCheck(ctx, &v1.BatchCheckRequest{Checks: checks51})
		require.Error(t, err)
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("OpenFGA unreachable fails closed with Unavailable via real SDK", func(t *testing.T) {
		closedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		unreachableAddr := closedSrv.URL
		closedSrv.Close()

		unreachableFGA, err := client.NewSdkClient(&client.ClientConfiguration{
			ApiUrl:  unreachableAddr,
			StoreId: storeID,
		})
		require.NoError(t, err)

		unreachReg := metrics.NewRegistry()
		unreachSvc := authz.NewBatchCheckService(unreachableFGA, 2*time.Second, metrics.NewBatchCheckRecorder(unreachReg), suite.TestLogger, noop.NewTracerProvider().Tracer("test"))
		unreachSrv, err := grpcserver.NewServer(
			&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0, Development: false},
			suite.TestLogger,
			unreachReg,
			grpcserver.WithBatchCheckService(unreachSvc),
		)
		require.NoError(t, err)
		go func() { _ = unreachSrv.Start() }()
		defer unreachSrv.Stop()

		unreachConn, err := grpc.NewClient(unreachSrv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() { _ = unreachConn.Close() }()

		_, err = v1.NewAuthorizationCheckServiceClient(unreachConn).BatchCheck(ctx, &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{{Subject: "user:u-alice", Relation: "can_view", Object: "generic-asset:doc-1"}},
		})
		require.Error(t, err)
		assert.Equal(t, codes.Unavailable, status.Code(err))
	})

	t.Run("OpenFGA timeout fails closed with DeadlineExceeded via real SDK", func(t *testing.T) {
		slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(250 * time.Millisecond):
			case <-r.Context().Done():
			}
		}))
		defer slowSrv.Close()

		slowFGA, err := client.NewSdkClient(&client.ClientConfiguration{
			ApiUrl:  slowSrv.URL,
			StoreId: storeID,
		})
		require.NoError(t, err)

		timeoutReg := metrics.NewRegistry()
		timeoutSvc := authz.NewBatchCheckService(slowFGA, 30*time.Millisecond, metrics.NewBatchCheckRecorder(timeoutReg), suite.TestLogger, noop.NewTracerProvider().Tracer("test"))
		timeoutSrv, err := grpcserver.NewServer(
			&config.ServerConfig{Host: "127.0.0.1", GRPCPort: 0, Development: false},
			suite.TestLogger,
			timeoutReg,
			grpcserver.WithBatchCheckService(timeoutSvc),
		)
		require.NoError(t, err)
		go func() { _ = timeoutSrv.Start() }()
		defer timeoutSrv.Stop()

		timeoutConn, err := grpc.NewClient(timeoutSrv.Addr(), grpc.WithTransportCredentials(insecure.NewCredentials()))
		require.NoError(t, err)
		defer func() { _ = timeoutConn.Close() }()

		_, err = v1.NewAuthorizationCheckServiceClient(timeoutConn).BatchCheck(ctx, &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{{Subject: "user:u-alice", Relation: "can_view", Object: "generic-asset:doc-1"}},
		})
		require.Error(t, err)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	})
}
