//go:build integration

// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"fmt"
	"net"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/metrics"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	ruleservice "github.com/canonical/authorization-service/internal/service/rules"
	"github.com/canonical/authorization-service/internal/service/worker"
	"github.com/canonical/authorization-service/internal/testutil"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func insertResourceEventRow(t *testing.T, repo *repository.PostgresPermissionWorkRepository, service, idem, tenant string, events []*messagesv1.ResourceLifecycleEvent, ops ...*messagesv1.PermissionOperation) {
	t.Helper()
	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        service,
		MessageId:      "msg-" + idem,
		IdempotencyKey: idem,
		Operations:     ops,
		ResourceEvents: events,
	}
	if tenant != "" {
		tCopy := tenant
		env.Tenant = &tCopy
	}
	payload, err := proto.Marshal(env)
	require.NoError(t, err)

	row := permissions.WorkRow{
		Service:        service,
		MessageID:      env.GetMessageId(),
		IdempotencyKey: idem,
		Version:        "1",
		IngestionTime:  time.Now().UTC(),
		Payload:        payload,
	}
	require.NoError(t, repo.Insert(context.Background(), row))
}

func startOpenFGAContainer(t *testing.T, ctx context.Context) (*client.OpenFgaClient, string) {
	t.Helper()
	fgaCtr, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "openfga/openfga:v1.14.1",
			ExposedPorts: []string{"8080/tcp"},
			Cmd:          []string{"run"},
			WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
		},
		Started: true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { testutil.StopContainer(ctx, fgaCtr) })

	fgaHost, err := fgaCtr.Host(ctx)
	require.NoError(t, err)
	fgaPort, err := fgaCtr.MappedPort(ctx, "8080/tcp")
	require.NoError(t, err)
	fgaAddr := fmt.Sprintf("http://%s", net.JoinHostPort(fgaHost, fgaPort.Port()))

	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: fgaAddr})
	require.NoError(t, err)
	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "backfill-test-store"}).Execute()
	require.NoError(t, err)
	storeID := store.GetId()
	require.NoError(t, fgaClient.SetStoreId(storeID))

	require.NoError(t, cmdauthz.WriteAuthorizationModel(ctx, storeID, &config.Config{
		OpenFGA: &config.OpenFGAConfig{Address: fgaAddr, Timeout: 10 * time.Second},
	}, suite.TestLogger))

	modelResp, err := fgaClient.ReadLatestAuthorizationModel(ctx).Execute()
	require.NoError(t, err)
	require.NotNil(t, modelResp.AuthorizationModel)
	modelID := modelResp.AuthorizationModel.GetId()
	require.NoError(t, fgaClient.SetAuthorizationModelId(modelID))
	return fgaClient, modelID
}

func countObjectTuplesInPG(t *testing.T, pool *pgxpool.Pool, tenant, object string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM authorization_tuples WHERE tenant = $1 AND object = $2`,
		tenant, object,
	).Scan(&n)
	require.NoError(t, err)
	return n
}

func countTrackedResources(t *testing.T, pool *pgxpool.Pool, tenant, service, objectType, objectID string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM authorization_resources WHERE tenant = $1 AND service = $2 AND object_type = $3 AND object_id = $4`,
		tenant, service, objectType, objectID,
	).Scan(&n)
	require.NoError(t, err)
	return n
}

func TestWorker_ResourceBackfill_EndToEnd(t *testing.T) {
	ctx := context.Background()
	fgaClient, modelID := startOpenFGAContainer(t, ctx)

	pgClient, pool := newTestPostgres(t)
	_, err := pool.Exec(ctx, "TRUNCATE TABLE role_type_mappings, authorization_resources, authorization_rule_tuple, authorization_rule, federated_service CASCADE")
	require.NoError(t, err)

	reg := metrics.NewRegistry()
	repoRec := metrics.NewRepositoryRecorder(reg)
	workRepo := repository.NewPostgresPermissionWorkRepository(pgClient, repoRec)
	mgmtRepo := repository.NewPostgresManagementRepository(pgClient, repoRec)
	ruleRepo := repository.NewPostgresRuleRepository(pgClient, repoRec)
	seeder := ruleservice.NewRuleSeeder(pgClient, ruleRepo)

	// Seed tenant-service owning "tenant" (initially only admin: [can_delete] so we can test backfill replay upgrade later)
	// and support owning "support/feature".
	seedTenantV1 := rules.SeedFile{
		Version:     "1",
		Service:     "tenant-service",
		Revision:    "1.0.0",
		Description: "Tenant service v1",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v0/tenants/{id}",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "tenant", ObjectResourceId: "{id}"},
				},
			},
		},
		Backfill: []rules.SeedBackfill{
			{
				ObjectResourceType: "tenant",
				RoleTypes: map[string][]string{
					"admin": {"can_delete"},
				},
			},
		},
	}
	_, _, err = seeder.SeedService(ctx, seedTenantV1)
	require.NoError(t, err)

	seedSupport := rules.SeedFile{
		Version:     "1",
		Service:     "support",
		Revision:    "1.0.0",
		Description: "Support service",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/support/api",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
				},
			},
		},
		Backfill: []rules.SeedBackfill{
			{
				ObjectResourceType: "support/feature",
				RoleTypes: map[string][]string{
					"admin": {"can_administer"},
				},
			},
		},
	}
	_, _, err = seeder.SeedService(ctx, seedSupport)
	require.NoError(t, err)

	applier := worker.NewOpenFGAApplierWithMetrics(fgaClient, modelID, metrics.NewApplierRecorder(reg))
	proc := worker.NewProcessor(
		workRepo,
		applier,
		listen.NewDecoder(),
		5,
		metrics.NewProcessorRecorder(reg),
		suite.TestLogger,
		worker.WithResourceBackfill(workRepo, mgmtRepo, mgmtRepo),
	)
	w := worker.NewWorker(workRepo, proc, 50, 50*time.Millisecond, time.Minute, metrics.NewWorkerLoopRecorder(reg), suite.TestLogger)

	runCtx, stopWorker := context.WithCancel(ctx)
	errCh := startWorker(runCtx, w)
	defer func() {
		stopWorker()
		require.NoError(t, <-errCh)
	}()

	suffix := suite.UniqueSuffix()
	tenant1 := "t1-" + suffix
	tenantObjID := "ten-" + suffix

	t.Run("CREATED expands roles-only tuples and tracks resource", func(t *testing.T) {
		idem := "created-1-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idem, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "tenant:" + tenantObjID},
		})
		waitForStatus(t, pool, "tenant-service", idem, "processed")

		assert.Equal(t, 1, countTrackedResources(t, pool, tenant1, "tenant-service", "tenant", tenantObjID))
		assert.Equal(t, 1, countObjectTuplesInPG(t, pool, tenant1, "tenant:"+tenantObjID))

		roles, _, err := mgmtRepo.ListRoles(ctx, tenant1, 0, 50)
		require.NoError(t, err)
		var adminRoleID string
		for _, r := range roles {
			if r.Name == "admin" && r.IsSystem {
				adminRoleID = r.ID
			}
		}
		require.NotEmpty(t, adminRoleID)

		// Assign a user to the system admin role and confirm OpenFGA grants can_delete (unconditioned).
		assignIdem := "assign-admin-" + suffix
		insertResourceEventRow(t, workRepo, "authorization-service", assignIdem, tenant1, nil,
			writeOperation("user:alice-"+suffix, "assignee", "role:"+adminRoleID),
		)
		waitForStatus(t, pool, "authorization-service", assignIdem, "processed")

		chk, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
			User:     "user:alice-" + suffix,
			Relation: "can_delete",
			Object:   "tenant:" + tenantObjID,
		}).Execute()
		require.NoError(t, err)
		assert.True(t, chk.GetAllowed())
	})

	t.Run("CREATED rejects unmapped resource type permanently", func(t *testing.T) {
		idem := "unmapped-" + suffix
		insertResourceEventRow(t, workRepo, "support", idem, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:unmapped-" + suffix},
		})
		waitForStatus(t, pool, "support", idem, "failed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, tenant1, "generic-asset:unmapped-"+suffix))
	})

	t.Run("chunking applies >100 tuples on CREATED and DELETED", func(t *testing.T) {
		chunkTenant := "t-chunk-" + suffix
		require.NoError(t, mgmtRepo.EnsureSystemRoles(ctx, chunkTenant))

		// Link 105 custom roles to built-in 'admin' role_type so one tenant CREATED event
		// expands to 106 tuples (>100 OpenFGA batch limit -> 2 chunks: 100 + 6).
		var adminRoleTypeID string
		err := pool.QueryRow(ctx, `SELECT id FROM role_types WHERE slug = 'admin'`).Scan(&adminRoleTypeID)
		require.NoError(t, err)

		for i := range 105 {
			rid := uuid.NewString()
			_, err = mgmtRepo.UpsertRole(ctx, &permissions.Role{
				ID:     rid,
				Tenant: chunkTenant,
				Name:   fmt.Sprintf("bulk-admin-%d-%s", i, suffix),
			})
			require.NoError(t, err)
			_, err := pool.Exec(ctx, `INSERT INTO role_role_types (role_id, role_type_id) VALUES ($1, $2)`, rid, adminRoleTypeID)
			require.NoError(t, err)
		}

		chunkObjID := "bulk-ten-" + suffix
		idemCreate := "chunk-create-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idemCreate, chunkTenant, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "tenant:" + chunkObjID},
		})
		waitForStatus(t, pool, "tenant-service", idemCreate, "processed")
		assert.Equal(t, 106, countObjectTuplesInPG(t, pool, chunkTenant, "tenant:"+chunkObjID))

		// Verify OpenFGA actually stores >100 tuples by reading pages from OpenFGA.
		var fgaCount int
		var contToken string
		obj := "tenant:" + chunkObjID
		for {
			opts := client.ClientReadOptions{}
			if contToken != "" {
				opts.ContinuationToken = &contToken
			}
			readResp, err := fgaClient.Read(ctx).Body(client.ClientReadRequest{Object: &obj}).Options(opts).Execute()
			require.NoError(t, err)
			fgaCount += len(readResp.GetTuples())
			if readResp.GetContinuationToken() == "" {
				break
			}
			contToken = readResp.GetContinuationToken()
		}
		assert.Equal(t, 106, fgaCount)

		// Deleting the chunked resource also chunks >100 deletes cleanly.
		idemDel := "chunk-del-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idemDel, chunkTenant, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "tenant:" + chunkObjID},
		})
		waitForStatus(t, pool, "tenant-service", idemDel, "processed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, chunkTenant, "tenant:"+chunkObjID))
		assert.Equal(t, 0, countTrackedResources(t, pool, chunkTenant, "tenant-service", "tenant", chunkObjID))
	})

	t.Run("DELETED rejects cross-service delete, purges manual+backfilled grants, and is idempotent", func(t *testing.T) {
		delObjID := "del-ten-" + suffix
		idemCreate := "del-create-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idemCreate, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "tenant:" + delObjID},
		})
		waitForStatus(t, pool, "tenant-service", idemCreate, "processed")

		// Add a manual user grant under service = "authorization-service".
		manualUser := "user:manual-" + suffix
		idemManual := "manual-grant-" + suffix
		insertResourceEventRow(t, workRepo, "authorization-service", idemManual, tenant1, nil,
			writeOperation(manualUser, "can_view", "tenant:"+delObjID),
		)
		waitForStatus(t, pool, "authorization-service", idemManual, "processed")
		assert.Equal(t, 2, countObjectTuplesInPG(t, pool, tenant1, "tenant:"+delObjID))

		// Non-owner service attempting DELETED fails permanently and preserves tuples.
		idemCrossDel := "cross-del-" + suffix
		insertResourceEventRow(t, workRepo, "support", idemCrossDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "tenant:" + delObjID},
		})
		waitForStatus(t, pool, "support", idemCrossDel, "failed")
		assert.Equal(t, 2, countObjectTuplesInPG(t, pool, tenant1, "tenant:"+delObjID))

		// Owning service deletes all tuples (both backfilled role tuple and manual user grant).
		idemOwnerDel := "owner-del-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idemOwnerDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "tenant:" + delObjID},
		})
		waitForStatus(t, pool, "tenant-service", idemOwnerDel, "processed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, tenant1, "tenant:"+delObjID))
		assert.Equal(t, 0, countTrackedResources(t, pool, tenant1, "tenant-service", "tenant", delObjID))

		chkManual, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
			User:     manualUser,
			Relation: "can_view",
			Object:   "tenant:" + delObjID,
		}).Execute()
		require.NoError(t, err)
		assert.False(t, chkManual.GetAllowed())

		// Idempotent delete for absent resource succeeds.
		idemAbsentDel := "absent-del-" + suffix
		insertResourceEventRow(t, workRepo, "tenant-service", idemAbsentDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "tenant:missing-" + suffix},
		})
		waitForStatus(t, pool, "tenant-service", idemAbsentDel, "processed")
	})

	t.Run("backfill CLI replays updated mappings across tracked resources", func(t *testing.T) {
		replayTenant := "t-replay-" + suffix
		for i := range 3 {
			id := fmt.Sprintf("replay-%d-%s", i, suffix)
			idem := "seed-res-" + id
			insertResourceEventRow(t, workRepo, "tenant-service", idem, replayTenant, []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "tenant:" + id},
			})
			waitForStatus(t, pool, "tenant-service", idem, "processed")
			assert.Equal(t, 1, countObjectTuplesInPG(t, pool, replayTenant, "tenant:"+id))
		}

		// Upgrade tenant-service mappings to include editor: [can_edit] and viewer: [can_view].
		seedTenantV2 := seedTenantV1
		seedTenantV2.Revision = "2.0.0"
		seedTenantV2.Backfill = []rules.SeedBackfill{
			{
				ObjectResourceType: "tenant",
				RoleTypes: map[string][]string{
					"admin":  {"can_delete"},
					"editor": {"can_edit"},
					"viewer": {"can_view"},
				},
			},
		}
		inserted, _, err := seeder.SeedService(ctx, seedTenantV2)
		require.NoError(t, err)
		require.True(t, inserted)

		// Build CLI binary and invoke `backfill --service tenant-service --tenant <replayTenant> --batch-size 2`.
		binPath := filepath.Join(t.TempDir(), "authorization-service")
		buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../../..")
		buildOut, err := buildCmd.CombinedOutput()
		require.NoError(t, err, "go build failed: %s", string(buildOut))

		runCmd := exec.CommandContext(ctx, binPath,
			"backfill",
			"--service", "tenant-service",
			"--tenant", replayTenant,
			"--batch-size", "2",
			"--db-host", pgConfig.Host,
			"--db-port", strconv.Itoa(pgConfig.Port),
			"--db-name", pgConfig.DBName,
			"--db-user", pgConfig.User,
		)
		runCmd.Env = append(runCmd.Environ(), "POSTGRES_PASSWORD="+pgConfig.Password)
		cliOut, err := runCmd.CombinedOutput()
		require.NoError(t, err, "backfill CLI failed: %s", string(cliOut))

		// Wait for worker to process the enqueued backfill rows so each of the 3 resources now has 3 tuples.
		for i := range 3 {
			obj := fmt.Sprintf("tenant:replay-%d-%s", i, suffix)
			require.Eventually(t, func() bool {
				return countObjectTuplesInPG(t, pool, replayTenant, obj) == 3
			}, 15*time.Second, 100*time.Millisecond, "expected 3 tuples after backfill replay for %s", obj)
		}
	})
}
