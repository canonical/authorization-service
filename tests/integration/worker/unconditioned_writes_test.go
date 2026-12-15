//go:build integration

package worker

import (
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/openfga/go-sdk/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	cmdauthz "github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/worker"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestWorker_UnconditionedWrites_Integration(t *testing.T) {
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
	if err != nil {
		t.Fatalf("failed to start OpenFGA container: %v", err)
	}
	defer func() { _ = fgaCtr.Terminate(ctx) }()

	fgaPort, err := fgaCtr.MappedPort(ctx, "8080/tcp")
	if err != nil {
		t.Fatalf("failed to get OpenFGA port: %v", err)
	}
	fgaHost, err := fgaCtr.Host(ctx)
	if err != nil {
		t.Fatalf("failed to get OpenFGA host: %v", err)
	}
	fgaAddr := fmt.Sprintf("http://%s", net.JoinHostPort(fgaHost, fgaPort.Port()))

	fgaClient, err := client.NewSdkClient(&client.ClientConfiguration{ApiUrl: fgaAddr})
	if err != nil {
		t.Fatalf("failed to create OpenFGA client: %v", err)
	}
	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{Name: "worker-openfga-store"}).Execute()
	if err != nil {
		t.Fatalf("failed to create OpenFGA store: %v", err)
	}
	storeID := store.GetId()
	fgaClient.SetStoreId(storeID)

	cfg := &config.Config{
		OpenFGA: &config.OpenFGAConfig{Address: fgaAddr, Timeout: 10 * time.Second},
	}
	if err := cmdauthz.WriteAuthorizationModel(ctx, storeID, cfg, suite.TestLogger); err != nil {
		t.Fatalf("failed to write authorization model: %v", err)
	}
	modelResp, err := fgaClient.ReadLatestAuthorizationModel(ctx).Execute()
	if err != nil {
		t.Fatalf("failed to read latest model: %v", err)
	}
	am := modelResp.GetAuthorizationModel()
	modelID := am.GetId()

	pgClient, pool := newTestPostgres(t)
	repo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)
	applier := worker.NewOpenFGAApplier(fgaClient, modelID)

	suffix := suite.UniqueSuffix()
	serviceName := "payments"
	directUserID := "user:u-direct-" + suffix
	groupUserID := "user:u-group-" + suffix
	deniedUserID := "user:u-denied-" + suffix
	groupID := "group:g-" + suffix
	roleID := "role:r-" + suffix
	assetID := "generic-asset:doc-" + suffix

	ops := []struct {
		idem string
		subj string
		rel  string
		obj  string
	}{
		{"role-user-" + suffix, directUserID, "assignee", roleID},
		{"role-group-" + suffix, groupID + "#member", "assignee", roleID},
		{"asset-role-" + suffix, roleID + "#assignee", "can_edit", assetID},
	}
	for _, op := range ops {
		insertReceivedRow(t, repo, serviceName, op.idem, writeOperation(op.subj, op.rel, op.obj))
	}
	badGroupIdem := "bad-group-member-" + suffix
	insertReceivedRow(t, repo, serviceName, badGroupIdem, writeOperation(groupUserID, "member", groupID))

	proc := worker.NewProcessor(repo, applier, listen.NewDecoder(), 5, nil, suite.TestLogger)
	w := worker.NewWorker(repo, proc, 50, 100*time.Millisecond, time.Minute, nil, suite.TestLogger)

	runCtx, cancel := context.WithCancel(ctx)
	errCh := startWorker(runCtx, w)
	for _, op := range ops {
		waitForStatus(t, pool, serviceName, op.idem, "processed")
	}
	waitForStatus(t, pool, serviceName, badGroupIdem, "failed")
	var lastErrCode string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(last_error_code, '') FROM permission_update_work WHERE service = $1 AND idempotency_key = $2`,
		serviceName, badGroupIdem,
	).Scan(&lastErrCode); err != nil {
		t.Fatalf("query last_error_code: %v", err)
	}
	if lastErrCode != "invalid_operation" {
		t.Fatalf("last_error_code = %q, want %q", lastErrCode, "invalid_operation")
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("worker shutdown error: %v", err)
	}

	// 1. Direct role assignee resolves.
	directResp, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
		User:     directUserID,
		Relation: "can_edit",
		Object:   assetID,
	}).Execute()
	if err != nil {
		t.Fatalf("direct OpenFGA Check failed: %v", err)
	}
	if !directResp.GetAllowed() {
		t.Fatalf("expected direct user %s to be allowed on %s", directUserID, assetID)
	}

	// 2. Group-only user resolves solely via contextual (groupUserID, member, groupID).
	withoutCtxResp, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
		User:     groupUserID,
		Relation: "can_edit",
		Object:   assetID,
	}).Execute()
	if err != nil {
		t.Fatalf("group user Check without context failed: %v", err)
	}
	if withoutCtxResp.GetAllowed() {
		t.Fatalf("expected %s without contextual group tuple to be denied", groupUserID)
	}

	withCtxResp, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
		User:     groupUserID,
		Relation: "can_edit",
		Object:   assetID,
		ContextualTuples: []client.ClientContextualTupleKey{
			{User: groupUserID, Relation: "member", Object: groupID},
		},
	}).Execute()
	if err != nil {
		t.Fatalf("group user Check with contextual tuple failed: %v", err)
	}
	if !withCtxResp.GetAllowed() {
		t.Fatalf("expected %s with contextual %s#member to be allowed on %s", groupUserID, groupID, assetID)
	}

	// 3. Unassigned user is denied.
	deniedResp, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
		User:     deniedUserID,
		Relation: "can_edit",
		Object:   assetID,
	}).Execute()
	if err != nil {
		t.Fatalf("denied user Check failed: %v", err)
	}
	if deniedResp.GetAllowed() {
		t.Fatalf("expected unassigned user %s to be denied", deniedUserID)
	}
}
