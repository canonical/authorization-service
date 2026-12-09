//go:build integration

package worker

import (
	"context"
	"fmt"
	"net"
	"sync"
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

type multitenancyFakeApplier struct {
	mu     sync.Mutex
	writes []client.ClientTupleKey
	called bool
}

func (a *multitenancyFakeApplier) ApplyTuples(_ context.Context, writes []client.ClientTupleKey, _ []client.ClientTupleKeyWithoutCondition) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.called = true
	a.writes = append(a.writes, writes...)
	return nil
}

func TestWorker_MultitenancyEnabled_Integration(t *testing.T) {
	client, pool := newTestPostgres(t)
	repo := repository.NewPostgresPermissionWorkRepository(client, nil)

	suffix := suite.UniqueSuffix()
	idem := "worker-multitenancy-" + suffix
	subject := "user:u-" + suffix
	serviceName := "payments"

	insertReceivedRow(t, repo, serviceName, idem, writeOperation(subject, "assignee", "role:r1"))

	applier := &multitenancyFakeApplier{}
	// Create Processor with multitenancyEnabled = true
	proc := worker.NewProcessor(repo, applier, listen.NewDecoder(), 5, true, nil, suite.TestLogger)
	w := worker.NewWorker(repo, proc, 50, 100*time.Millisecond, time.Minute, nil, suite.TestLogger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startWorker(ctx, w)

	waitForStatus(t, pool, serviceName, idem, "processed")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("worker shutdown error: %v", err)
	}

	applier.mu.Lock()
	defer applier.mu.Unlock()

	if !applier.called {
		t.Fatal("expected applier to be called, but it wasn't")
	}
	if len(applier.writes) != 1 {
		t.Fatalf("expected 1 write, got %d", len(applier.writes))
	}
	wTuple := applier.writes[0]
	if wTuple.Condition == nil {
		t.Fatal("expected written tuple to have a non-nil Condition")
	}
	if wTuple.Condition.Name != "tenant_match" {
		t.Errorf("expected Condition Name 'tenant_match', got %q", wTuple.Condition.Name)
	}
	if wTuple.Condition.Context == nil {
		t.Fatal("expected Condition Context to be non-nil")
	}
	ctxMap := *wTuple.Condition.Context
	if ctxMap["tenant"] != serviceName {
		t.Errorf("expected Condition tenant context to be %q, got %v", serviceName, ctxMap["tenant"])
	}
}

func TestWorker_MultitenancyDisabled_Integration(t *testing.T) {
	client, pool := newTestPostgres(t)
	repo := repository.NewPostgresPermissionWorkRepository(client, nil)

	suffix := suite.UniqueSuffix()
	serviceName := "payments"
	idemRole := "worker-no-mt-role-" + suffix
	idemGroup := "worker-no-mt-group-" + suffix
	subject := "user:u-" + suffix

	insertReceivedRow(t, repo, serviceName, idemRole, writeOperation(subject, "assignee", "role:r1"))
	insertReceivedRow(t, repo, serviceName, idemGroup, writeOperation(subject, "member", "group:g1"))

	applier := &multitenancyFakeApplier{}
	// Create Processor with multitenancyEnabled = false
	proc := worker.NewProcessor(repo, applier, listen.NewDecoder(), 5, false, nil, suite.TestLogger)
	w := worker.NewWorker(repo, proc, 50, 100*time.Millisecond, time.Minute, nil, suite.TestLogger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startWorker(ctx, w)

	waitForStatus(t, pool, serviceName, idemRole, "processed")
	waitForStatus(t, pool, serviceName, idemGroup, "processed")

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("worker shutdown error: %v", err)
	}

	applier.mu.Lock()
	defer applier.mu.Unlock()

	if !applier.called || len(applier.writes) != 2 {
		t.Fatalf("expected 2 writes across role.assignee and group.member, got %d (called=%t)", len(applier.writes), applier.called)
	}
	var sawRole, sawGroup bool
	for _, wt := range applier.writes {
		switch {
		case wt.Object == "role:r1" && wt.Relation == "assignee":
			sawRole = true
			if wt.Condition == nil || wt.Condition.Name != "tenant_match" {
				t.Fatalf("expected tenant_match condition on role:r1 write, got %+v", wt.Condition)
			}
			if wt.Condition.Context == nil || (*wt.Condition.Context)["tenant"] != "" {
				t.Errorf("expected empty tenant in disabled-multitenancy condition context, got %+v", wt.Condition.Context)
			}
		case wt.Object == "group:g1" && wt.Relation == "member":
			sawGroup = true
			if wt.Condition != nil {
				t.Errorf("expected nil Condition on group:g1 write, got %+v", wt.Condition)
			}
		}
	}
	if !sawRole || !sawGroup {
		t.Fatalf("expected both role:r1 and group:g1 writes, got %+v", applier.writes)
	}
}

func TestWorker_OpenFGAConditionCompatibility_Integration(t *testing.T) {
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

	for _, tc := range []struct {
		name                string
		multitenancyEnabled bool
		checkUserTenant     string
	}{
		{name: "multitenancy_enabled", multitenancyEnabled: true, checkUserTenant: "payments"},
		{name: "multitenancy_disabled", multitenancyEnabled: false, checkUserTenant: "other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suffix := suite.UniqueSuffix()
			serviceName := "payments"
			userID := "user:u-" + suffix
			groupID := "group:g-" + suffix
			roleID := "role:r-" + suffix
			assetID := "generic-asset:doc-" + suffix

			ops := []struct {
				idem string
				subj string
				rel  string
				obj  string
			}{
				{"group-member-" + suffix, userID, "member", groupID},
				{"role-user-" + suffix, userID, "assignee", roleID},
				{"role-group-" + suffix, groupID + "#member", "assignee", roleID},
				{"asset-role-" + suffix, roleID + "#assignee", "editor", assetID},
			}
			for _, op := range ops {
				insertReceivedRow(t, repo, serviceName, op.idem, writeOperation(op.subj, op.rel, op.obj))
			}

			proc := worker.NewProcessor(repo, applier, listen.NewDecoder(), 5, tc.multitenancyEnabled, nil, suite.TestLogger)
			w := worker.NewWorker(repo, proc, 50, 100*time.Millisecond, time.Minute, nil, suite.TestLogger)

			runCtx, cancel := context.WithCancel(ctx)
			errCh := startWorker(runCtx, w)
			for _, op := range ops {
				waitForStatus(t, pool, serviceName, op.idem, "processed")
			}
			cancel()
			if err := <-errCh; err != nil {
				t.Fatalf("worker shutdown error: %v", err)
			}

			checkResp, err := fgaClient.Check(ctx).Body(client.ClientCheckRequest{
				User:     userID,
				Relation: "editor",
				Object:   assetID,
				Context: &map[string]interface{}{
					"tenant_enabled": tc.multitenancyEnabled,
					"user_tenant":    tc.checkUserTenant,
				},
			}).Execute()
			if err != nil {
				t.Fatalf("OpenFGA Check failed: %v", err)
			}
			if !checkResp.GetAllowed() {
				t.Fatalf("expected OpenFGA Check to allow %s editor %s", userID, assetID)
			}
		})
	}
}
