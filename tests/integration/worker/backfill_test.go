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

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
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

func countObjectTuplesInPG(t *testing.T, pool *pgxpool.Pool, object string) int {
	t.Helper()
	var n int
	err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM authorization_tuples WHERE object = $1`,
		object,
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
	_, err := pool.Exec(ctx, "DELETE FROM role_type_mappings; DELETE FROM authorization_resources; DELETE FROM authorization_rule_tuple; DELETE FROM authorization_rule; DELETE FROM federated_service")
	require.NoError(t, err)

	reg := metrics.NewRegistry()
	repoRec := metrics.NewRepositoryRecorder(reg)
	workRepo := repository.NewPostgresPermissionWorkRepository(pgClient, repoRec)
	mgmtRepo := repository.NewPostgresManagementRepository(pgClient, repoRec)
	ruleRepo := repository.NewPostgresRuleRepository(pgClient, repoRec)
	seeder := ruleservice.NewRuleSeeder(pgClient, ruleRepo)

	// Seed asset-service owning "generic-asset" (initially only admin: [can_delete] so we can test backfill replay upgrade later)
	// and support owning "support/feature".
	seedAssetV1 := rules.SeedFile{
		Version:     "1",
		Service:     "asset-service",
		Revision:    "1.0.0",
		Description: "Asset service v1",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v0/assets/{id}",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{UserResourceType: "user", Permission: "can_view", ObjectResourceType: "generic-asset", ObjectResourceId: "{id}"},
				},
			},
		},
		Backfill: []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes: map[string][]string{
					"admin": {"can_delete"},
				},
			},
		},
	}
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
	_, err = seeder.SeedAll(ctx, []rules.SeedFile{seedAssetV1, seedSupport})
	require.NoError(t, err)

	applier := worker.NewOpenFGAApplierWithMetrics(fgaClient, modelID, metrics.NewApplierRecorder(reg))
	proc := worker.NewProcessor(
		workRepo,
		applier,
		listen.NewDecoder(),
		5,
		metrics.NewProcessorRecorder(reg),
		suite.TestLogger,
		worker.WithResourceBackfill(workRepo, mgmtRepo),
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
	assetObjID := "asset-" + suffix

	t.Run("CREATED expands roles-only tuples and tracks resource", func(t *testing.T) {
		idem := "created-1-" + suffix
		insertResourceEventRow(t, workRepo, "asset-service", idem, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:" + assetObjID},
		})
		waitForStatus(t, pool, "asset-service", idem, "processed")

		assert.Equal(t, 1, countTrackedResources(t, pool, tenant1, "asset-service", "generic-asset", assetObjID))
		assert.Equal(t, 1, countObjectTuplesInPG(t, pool, "generic-asset:"+assetObjID))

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
			Object:   "generic-asset:" + assetObjID,
		}).Execute()
		require.NoError(t, err)
		assert.True(t, chk.GetAllowed())
	})

	t.Run("CREATED skips unmapped resource type", func(t *testing.T) {
		idem := "unmapped-" + suffix
		unmappedID := "unmapped-" + suffix
		insertResourceEventRow(t, workRepo, "support", idem, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:" + unmappedID},
		})
		waitForStatus(t, pool, "support", idem, "processed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, "generic-asset:"+unmappedID))
		var resCount int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM authorization_resources WHERE service = $1 AND object_type = 'generic-asset' AND object_id = $2`,
			"support", unmappedID).Scan(&resCount))
		assert.Equal(t, 0, resCount)
	})

	t.Run("chunking applies >100 tuples on CREATED and DELETED", func(t *testing.T) {
		chunkTenant := "t-chunk-" + suffix
		require.NoError(t, mgmtRepo.EnsureSystemRoles(ctx, chunkTenant))

		// Link 105 custom roles to built-in 'admin' role_type so one generic-asset CREATED event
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

		chunkObjID := "bulk-asset-" + suffix
		idemCreate := "chunk-create-" + suffix
		insertResourceEventRow(t, workRepo, "asset-service", idemCreate, chunkTenant, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:" + chunkObjID},
		})
		waitForStatus(t, pool, "asset-service", idemCreate, "processed")
		assert.Equal(t, 106, countObjectTuplesInPG(t, pool, "generic-asset:"+chunkObjID))

		// Verify OpenFGA actually stores >100 tuples by reading pages from OpenFGA.
		var fgaCount int
		var contToken string
		obj := "generic-asset:" + chunkObjID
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
		insertResourceEventRow(t, workRepo, "asset-service", idemDel, chunkTenant, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "generic-asset:" + chunkObjID},
		})
		waitForStatus(t, pool, "asset-service", idemDel, "processed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, "generic-asset:"+chunkObjID))
		assert.Equal(t, 0, countTrackedResources(t, pool, chunkTenant, "asset-service", "generic-asset", chunkObjID))
	})

	t.Run("DELETED rejects cross-service delete, purges manual+cross-tenant+backfilled grants, and is idempotent", func(t *testing.T) {
		delObjID := "del-asset-" + suffix
		idemCreate := "del-create-" + suffix
		insertResourceEventRow(t, workRepo, "asset-service", idemCreate, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:" + delObjID},
		})
		waitForStatus(t, pool, "asset-service", idemCreate, "processed")

		// Add a manual user grant under service = "authorization-service" in tenant1
		// and an external/global user grant with empty tenant to verify tenant-agnostic cleanup.
		manualUser := "user:manual-" + suffix
		idemManual := "manual-grant-" + suffix
		insertResourceEventRow(t, workRepo, "authorization-service", idemManual, tenant1, nil,
			writeOperation(manualUser, "can_view", "generic-asset:"+delObjID),
		)
		waitForStatus(t, pool, "authorization-service", idemManual, "processed")

		externalUser := "user:external-" + suffix
		idemExternal := "external-grant-" + suffix
		insertResourceEventRow(t, workRepo, "authorization-service", idemExternal, "", nil,
			writeOperation(externalUser, "can_view", "generic-asset:"+delObjID),
		)
		waitForStatus(t, pool, "authorization-service", idemExternal, "processed")
		assert.Equal(t, 3, countObjectTuplesInPG(t, pool, "generic-asset:"+delObjID))

		// Also write an unmirrored tuple directly to OpenFGA (simulating a
		// prior write whose PG mirror failed) to prove DELETED drains OpenFGA directly.
		unmirroredUser := "user:unmirrored-" + suffix
		_, err := fgaClient.Write(ctx).Body(client.ClientWriteRequest{
			Writes: []client.ClientTupleKey{{
				User:     unmirroredUser,
				Relation: "can_view",
				Object:   "generic-asset:" + delObjID,
			}},
		}).Options(client.ClientWriteOptions{AuthorizationModelId: &modelID}).Execute()
		require.NoError(t, err)

		// Non-owner service attempting DELETED fails permanently and preserves tuples.
		idemCrossDel := "cross-del-" + suffix
		insertResourceEventRow(t, workRepo, "support", idemCrossDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "generic-asset:" + delObjID},
		})
		waitForStatus(t, pool, "support", idemCrossDel, "failed")
		assert.Equal(t, 3, countObjectTuplesInPG(t, pool, "generic-asset:"+delObjID))

		// Owning service deletes all tuples (backfilled role tuple, manual tenant grant, and global grant).
		idemOwnerDel := "owner-del-" + suffix
		insertResourceEventRow(t, workRepo, "asset-service", idemOwnerDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "generic-asset:" + delObjID},
		})
		waitForStatus(t, pool, "asset-service", idemOwnerDel, "processed")
		assert.Equal(t, 0, countObjectTuplesInPG(t, pool, "generic-asset:"+delObjID))
		assert.Equal(t, 0, countTrackedResources(t, pool, tenant1, "asset-service", "generic-asset", delObjID))

		for _, u := range []string{manualUser, externalUser, unmirroredUser} {
			chk, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
				User:     u,
				Relation: "can_view",
				Object:   "generic-asset:" + delObjID,
			}).Execute()
			require.NoError(t, err)
			assert.False(t, chk.GetAllowed())
		}

		// Idempotent delete for absent resource succeeds.
		idemAbsentDel := "absent-del-" + suffix
		insertResourceEventRow(t, workRepo, "asset-service", idemAbsentDel, tenant1, []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "generic-asset:missing-" + suffix},
		})
		waitForStatus(t, pool, "asset-service", idemAbsentDel, "processed")
	})

	t.Run("backfill CLI replays updated mappings across tracked resources", func(t *testing.T) {
		replayTenant := "t-replay-" + suffix
		for i := range 3 {
			id := fmt.Sprintf("replay-%d-%s", i, suffix)
			idem := "seed-res-" + id
			insertResourceEventRow(t, workRepo, "asset-service", idem, replayTenant, []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "generic-asset:" + id},
			})
			waitForStatus(t, pool, "asset-service", idem, "processed")
			assert.Equal(t, 1, countObjectTuplesInPG(t, pool, "generic-asset:"+id))
		}

		// Upgrade asset-service mappings to include editor: [can_edit] and viewer: [can_view].
		seedAssetV2 := seedAssetV1
		seedAssetV2.Revision = "2.0.0"
		seedAssetV2.Backfill = []rules.SeedBackfill{
			{
				ObjectResourceType: "generic-asset",
				RoleTypes: map[string][]string{
					"admin":  {"can_delete"},
					"editor": {"can_edit"},
					"viewer": {"can_view"},
				},
			},
		}
		seedRes, err := seeder.SeedAll(ctx, []rules.SeedFile{seedAssetV2, seedSupport})
		require.NoError(t, err)
		require.Equal(t, 1, seedRes.Succeeded)

		// Build CLI binary and invoke `backfill --service asset-service --tenant <replayTenant> --batch-size 2`.
		binPath := filepath.Join(t.TempDir(), "authorization-service")
		buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../../..")
		buildOut, err := buildCmd.CombinedOutput()
		require.NoError(t, err, "go build failed: %s", string(buildOut))

		runCmd := exec.CommandContext(ctx, binPath,
			"backfill",
			"--service", "asset-service",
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
			obj := fmt.Sprintf("generic-asset:replay-%d-%s", i, suffix)
			require.Eventually(t, func() bool {
				return countObjectTuplesInPG(t, pool, obj) == 3
			}, 15*time.Second, 100*time.Millisecond, "expected 3 tuples after backfill replay for %s", obj)
		}

		// Simulate a failed backfill batch at the same revision with a missing tuple,
		// verify plain rerun skips duplicate keys, and verify --run-id re-drives it.
		targetObj := fmt.Sprintf("generic-asset:replay-0-%s", suffix)
		_, err = pool.Exec(ctx, `
			UPDATE permission_update_work
			SET status = 'failed'
			WHERE service = 'asset-service' AND idempotency_key LIKE $1
		`, "backfill:asset-service:"+replayTenant+":%")
		require.NoError(t, err)
		_, err = pool.Exec(ctx, `
			DELETE FROM authorization_tuples
			WHERE object = $1 AND relation = 'can_view'
		`, targetObj)
		require.NoError(t, err)
		require.Equal(t, 2, countObjectTuplesInPG(t, pool, targetObj))

		rerunSame := exec.CommandContext(ctx, binPath,
			"backfill",
			"--service", "asset-service",
			"--tenant", replayTenant,
			"--batch-size", "2",
			"--db-host", pgConfig.Host,
			"--db-port", strconv.Itoa(pgConfig.Port),
			"--db-name", pgConfig.DBName,
			"--db-user", pgConfig.User,
		)
		rerunSame.Env = append(rerunSame.Environ(), "POSTGRES_PASSWORD="+pgConfig.Password)
		rerunSameOut, err := rerunSame.CombinedOutput()
		require.NoError(t, err, "duplicate backfill rerun failed: %s", string(rerunSameOut))
		assert.Equal(t, 2, countObjectTuplesInPG(t, pool, targetObj))

		rerunWithID := exec.CommandContext(ctx, binPath,
			"backfill",
			"--service", "asset-service",
			"--tenant", replayTenant,
			"--batch-size", "2",
			"--run-id", "retry-1",
			"--db-host", pgConfig.Host,
			"--db-port", strconv.Itoa(pgConfig.Port),
			"--db-name", pgConfig.DBName,
			"--db-user", pgConfig.User,
		)
		rerunWithID.Env = append(rerunWithID.Environ(), "POSTGRES_PASSWORD="+pgConfig.Password)
		rerunWithIDOut, err := rerunWithID.CombinedOutput()
		require.NoError(t, err, "backfill --run-id rerun failed: %s", string(rerunWithIDOut))
		require.Eventually(t, func() bool {
			return countObjectTuplesInPG(t, pool, targetObj) == 3
		}, 15*time.Second, 100*time.Millisecond, "expected --run-id rerun to restore 3 tuples for %s", targetObj)
	})
}

func TestWorker_GroupBackfillAndCleanup_EndToEnd(t *testing.T) {
	ctx := context.Background()
	fgaClient, modelID := startOpenFGAContainer(t, ctx)

	pgClient, pool := newTestPostgres(t)
	_, err := pool.Exec(ctx, "DELETE FROM role_type_mappings; DELETE FROM authorization_resources; DELETE FROM authorization_rule_tuple; DELETE FROM authorization_rule; DELETE FROM federated_service")
	require.NoError(t, err)

	reg := metrics.NewRegistry()
	repoRec := metrics.NewRepositoryRecorder(reg)
	workRepo := repository.NewPostgresPermissionWorkRepository(pgClient, repoRec)
	mgmtRepo := repository.NewPostgresManagementRepository(pgClient, repoRec)
	ruleRepo := repository.NewPostgresRuleRepository(pgClient, repoRec)
	seeder := ruleservice.NewRuleSeeder(pgClient, ruleRepo)

	seedHook := rules.SeedFile{
		Version:     "1",
		Service:     "hook-service",
		Revision:    "1.0.0",
		Description: "Hook service",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/api/v0/authz/groups",
				Priority: 100,
				Tuples: []rules.SeedTuple{
					{UserResourceType: "role", Permission: "assignee", ObjectResourceType: "role", ObjectResourceId: "admin"},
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
	_, err = seeder.SeedAll(ctx, []rules.SeedFile{seedHook})
	require.NoError(t, err)

	applier := worker.NewOpenFGAApplierWithMetrics(fgaClient, modelID, metrics.NewApplierRecorder(reg))
	proc := worker.NewProcessor(
		workRepo,
		applier,
		listen.NewDecoder(),
		5,
		metrics.NewProcessorRecorder(reg),
		suite.TestLogger,
		worker.WithResourceBackfill(workRepo, mgmtRepo),
	)
	w := worker.NewWorker(workRepo, proc, 50, 50*time.Millisecond, time.Minute, metrics.NewWorkerLoopRecorder(reg), suite.TestLogger)

	runCtx, stopWorker := context.WithCancel(ctx)
	errCh := startWorker(runCtx, w)
	defer func() {
		stopWorker()
		require.NoError(t, <-errCh)
	}()

	suffix := suite.UniqueSuffix()
	tenant := "t-grp-" + suffix
	gid := uuid.Must(uuid.NewV7()).String()
	groupObj := "group:" + gid
	groupSubj := groupObj + "#member"

	// 1. CREATED group:<uuid> backfills tenant system roles on group:<uuid>.
	idemCreate := "grp-create-" + suffix
	insertResourceEventRow(t, workRepo, "hook-service", idemCreate, tenant, []*messagesv1.ResourceLifecycleEvent{
		{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: groupObj},
	})
	waitForStatus(t, pool, "hook-service", idemCreate, "processed")
	assert.Equal(t, 1, countTrackedResources(t, pool, tenant, "hook-service", "group", gid))
	assert.Equal(t, 3, countObjectTuplesInPG(t, pool, groupObj))

	// 2. Grant custom role -> group can_edit, assign group#member -> two roles, and direct group#member -> asset.
	customRoleID := uuid.Must(uuid.NewV7()).String()
	keepRoleID := uuid.Must(uuid.NewV7()).String()
	_, err = mgmtRepo.UpsertRole(ctx, &permissions.Role{ID: customRoleID, Tenant: tenant, Name: "grp-editors-" + suffix})
	require.NoError(t, err)
	_, err = mgmtRepo.UpsertRole(ctx, &permissions.Role{ID: keepRoleID, Tenant: tenant, Name: "grp-keepers-" + suffix})
	require.NoError(t, err)

	idemGrants := "grp-grants-" + suffix
	insertResourceEventRow(t, workRepo, "authorization-service", idemGrants, tenant, nil,
		writeOperation("role:"+customRoleID+"#assignee", "can_edit", groupObj),
		writeOperation(groupSubj, "assignee", "role:"+customRoleID),
		writeOperation(groupSubj, "assignee", "role:"+keepRoleID),
		writeOperation(groupSubj, "can_view", "tenant:"+tenant),
	)
	waitForStatus(t, pool, "authorization-service", idemGrants, "processed")

	var groupRolesAfterGrants int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM group_roles WHERE group_id = $1`, gid).Scan(&groupRolesAfterGrants))
	assert.Equal(t, 2, groupRolesAfterGrants)

	for _, tc := range []struct{ user, rel, obj string }{
		{"role:" + customRoleID + "#assignee", "can_edit", groupObj},
		{groupSubj, "assignee", "role:" + customRoleID},
		{groupSubj, "assignee", "role:" + keepRoleID},
		{groupSubj, "can_view", "tenant:" + tenant},
	} {
		chk, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{User: tc.user, Relation: tc.rel, Object: tc.obj}).Execute()
		require.NoError(t, err)
		assert.True(t, chk.GetAllowed(), "expected %s %s %s to be allowed", tc.user, tc.rel, tc.obj)
	}

	// 3. Soft-delete customRoleID and ensure OpenFGA role -> group grant is purged.
	_, found, err := mgmtRepo.SoftDeleteRole(ctx, tenant, customRoleID, func() (permissions.WorkRow, error) {
		msgID := "role-del-" + suffix
		payload, mErr := proto.Marshal(&messagesv1.PermissionUpdateEnvelope{
			Version:        "1",
			Service:        "authorization-service",
			MessageId:      msgID,
			IdempotencyKey: msgID,
			Tenant:         &tenant,
		})
		if mErr != nil {
			return permissions.WorkRow{}, mErr
		}
		return permissions.WorkRow{
			Service:        "authorization-service",
			MessageID:      msgID,
			IdempotencyKey: msgID,
			Version:        "1",
			IngestionTime:  time.Now().UTC(),
			Payload:        payload,
			CleanupRoleID:  &customRoleID,
		}, nil
	})
	require.NoError(t, err)
	require.True(t, found)
	waitForStatus(t, pool, "authorization-service", "role-del-"+suffix, "processed")

	chkRoleGroup, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
		User:     "role:" + customRoleID + "#assignee",
		Relation: "can_edit",
		Object:   groupObj,
	}).Execute()
	require.NoError(t, err)
	assert.False(t, chkRoleGroup.GetAllowed())

	// 4. DELETED group:<uuid> removes object-side + subject-side OpenFGA tuples, group_roles, authorization_tuples, and authorization_resources.
	idemDel := "grp-del-" + suffix
	insertResourceEventRow(t, workRepo, "hook-service", idemDel, tenant, []*messagesv1.ResourceLifecycleEvent{
		{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: groupObj},
	})
	waitForStatus(t, pool, "hook-service", idemDel, "processed")

	assert.Equal(t, 0, countObjectTuplesInPG(t, pool, groupObj))
	assert.Equal(t, 0, countTrackedResources(t, pool, tenant, "hook-service", "group", gid))

	var groupRoleCount, subjectTupleCount int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM group_roles WHERE group_id = $1`, gid).Scan(&groupRoleCount))
	assert.Equal(t, 0, groupRoleCount)
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM authorization_tuples WHERE subject_type = 'group' AND subject_id = $1 AND user_set_subject_relation = 'member'`, gid).Scan(&subjectTupleCount))
	assert.Equal(t, 0, subjectTupleCount)

	for _, tc := range []struct{ user, rel, obj string }{
		{groupSubj, "assignee", "role:" + keepRoleID},
		{groupSubj, "can_view", "tenant:" + tenant},
	} {
		chk, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{User: tc.user, Relation: tc.rel, Object: tc.obj}).Execute()
		require.NoError(t, err)
		assert.False(t, chk.GetAllowed())
	}

	readResp, err := fgaClient.Read(ctx).Body(client.ClientReadRequest{Object: &groupObj}).Execute()
	require.NoError(t, err)
	assert.Empty(t, readResp.GetTuples())
}
