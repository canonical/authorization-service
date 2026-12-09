//go:build integration

package writemodel

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/openfga/go-sdk/client"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/canonical/authorization-service/cmd/authz"
	"github.com/canonical/authorization-service/config"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func TestWriteModel_Integration(t *testing.T) {
	ctx := context.Background()

	// 1. Start a temporary OpenFGA container (in-memory, fast, and isolated)
	req := testcontainers.ContainerRequest{
		Image:        "openfga/openfga:v1.14.1",
		ExposedPorts: []string{"8080/tcp", "8081/tcp"},
		Cmd:          []string{"run"},
		WaitingFor:   wait.ForHTTP("/healthz").WithPort("8080/tcp").WithStartupTimeout(30 * time.Second),
	}

	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: req,
		Started:          true,
	})
	if err != nil {
		t.Fatalf("failed to start OpenFGA container: %v", err)
	}
	defer func() {
		_ = container.Terminate(ctx)
	}()

	// Get the mapped HTTP port from the test container
	mappedPort, err := container.MappedPort(ctx, "8080/tcp")
	if err != nil {
		t.Fatalf("failed to get mapped port: %v", err)
	}
	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("failed to get container host: %v", err)
	}
	openfgaAddr := net.JoinHostPort(host, mappedPort.Port())

	// 2. Initialize OpenFGA SDK Client to create a temporary test store
	clientConfig := &client.ClientConfiguration{
		ApiUrl: "http://" + openfgaAddr,
	}
	fgaClient, err := client.NewSdkClient(clientConfig)
	if err != nil {
		t.Fatalf("failed to create OpenFGA SDK client: %v", err)
	}

	store, err := fgaClient.CreateStore(ctx).Body(client.ClientCreateStoreRequest{
		Name: "integration-test-store",
	}).Execute()
	if err != nil {
		t.Fatalf("failed to create OpenFGA test store: %v", err)
	}
	storeID := store.GetId()

	// 3. Prepare config with nested OpenFGAConfig initialized
	cfg := &config.Config{
		OpenFGA: &config.OpenFGAConfig{
			Address: "http://" + openfgaAddr,
			Timeout: 10 * time.Second,
		},
	}

	// 4. Upload the compiled modular model by invoking the exported WriteAuthorizationModel
	err = authz.WriteAuthorizationModel(ctx, storeID, cfg, suite.TestLogger)
	if err != nil {
		t.Fatalf("failed to write modular authorization model: %v", err)
	}

	// 5. Verification: Read back the written model from OpenFGA and assert types & conditions
	fgaClient.SetStoreId(storeID)
	modelResp, err := fgaClient.ReadLatestAuthorizationModel(ctx).Execute()
	if err != nil {
		t.Fatalf("failed to read latest authorization model: %v", err)
	}

	model := modelResp.GetAuthorizationModel()

	// Check core and federated types
	expectedTypes := map[string]bool{
		"user":          false,
		"group":         false,
		"role":          false,
		"generic-asset": false,
		"domainAdmin":   false,
		"smallRole":     false,
		"testGroup":     false,
	}

	for _, td := range model.GetTypeDefinitions() {
		if _, ok := expectedTypes[td.GetType()]; ok {
			expectedTypes[td.GetType()] = true
		}
		switch td.GetType() {
		case "group":
			rels := td.GetRelations()
			if _, ok := rels["member"]; !ok {
				t.Error("expected group type to define 'member' relation")
			}
			if _, ok := rels["owner"]; ok {
				t.Error("expected group type not to define 'owner' relation")
			}
			meta := td.GetMetadata()
			relsMeta := meta.GetRelations()
			if relsMeta == nil {
				t.Fatal("expected group metadata relations to be present")
			}
			memberMeta, ok := relsMeta["member"]
			if !ok {
				t.Fatal("expected group.member relation metadata to be present")
			}
			refs := memberMeta.GetDirectlyRelatedUserTypes()
			if len(refs) != 1 {
				t.Fatalf("expected exactly 1 directly related user type on group.member, got %d", len(refs))
			}
			ref := refs[0]
			if ref.GetType() != "user" || ref.GetRelation() != "" || ref.GetCondition() != "" || ref.HasWildcard() {
				t.Errorf("expected group.member to allow only unconditioned user without wildcard, got type=%q rel=%q cond=%q wildcard=%t",
					ref.GetType(), ref.GetRelation(), ref.GetCondition(), ref.HasWildcard())
			}
		case "role":
			rels := td.GetRelations()
			if _, ok := rels["assignee"]; !ok {
				t.Error("expected role type to define 'assignee' relation")
			}
			if _, ok := rels["owner"]; ok {
				t.Error("expected role type not to define 'owner' relation")
			}
			meta := td.GetMetadata()
			relsMeta := meta.GetRelations()
			if relsMeta == nil {
				t.Fatal("expected role metadata relations to be present")
			}
			relMeta, ok := relsMeta["assignee"]
			if !ok {
				t.Fatal("expected role.assignee relation metadata to be present")
			}
			refs := relMeta.GetDirectlyRelatedUserTypes()
			if len(refs) != 2 {
				t.Fatalf("expected exactly 2 directly related user types on role.assignee, got %d", len(refs))
			}
			var hasUser, hasGroupMember bool
			for _, ref := range refs {
				switch {
				case ref.GetType() == "user" && ref.GetRelation() == "" && ref.GetCondition() == "" && !ref.HasWildcard():
					hasUser = true
				case ref.GetType() == "group" && ref.GetRelation() == "member" && ref.GetCondition() == "" && !ref.HasWildcard():
					hasGroupMember = true
				default:
					t.Errorf("unexpected relation reference on role.assignee: type=%q rel=%q cond=%q wildcard=%t",
						ref.GetType(), ref.GetRelation(), ref.GetCondition(), ref.HasWildcard())
				}
			}
			if !hasUser || !hasGroupMember {
				t.Errorf("expected role.assignee to allow unconditioned user and group#member, got user=%t group#member=%t", hasUser, hasGroupMember)
			}
		}
	}

	for typeName, found := range expectedTypes {
		if !found {
			t.Errorf("expected type %q not found in written authorization model", typeName)
		}
	}

	// The compiled model defines no conditions.
	if conditions := model.GetConditions(); len(conditions) != 0 {
		t.Errorf("expected no conditions in the compiled model, got %v", conditions)
	}

	// Verify computed can_grant aliases and tenant_match on direct generic-asset grants
	foundCanGrant := map[string]bool{
		"generic-asset":   false,
		"tenant":          false,
		"support/feature": false,
	}
	foundDirectUserTenantMatch := map[string]bool{
		"generic-asset": false,
		"role":          false,
	}

	for _, td := range model.GetTypeDefinitions() {
		typeName := td.GetType()
		relations := td.GetRelations()
		metadata := td.GetMetadata()

		if _, ok := foundCanGrant[typeName]; ok {
			if _, exists := relations["can_grant"]; exists {
				foundCanGrant[typeName] = true
			}
		}

		if typeName == "generic-asset" {
			for _, relName := range []string{"viewer", "editor"} {
				relMeta, ok := metadata.GetRelations()[relName]
				if !ok {
					continue
				}
				for _, dirRel := range relMeta.GetDirectlyRelatedUserTypes() {
					if dirRel.GetType() == "user" && dirRel.GetCondition() == "tenant_match" {
						foundDirectUserTenantMatch["generic-asset"] = true
					}
				}
			}
		}

		if typeName == "role" {
			relMeta, ok := metadata.GetRelations()["assignee"]
			if !ok {
				continue
			}
			for _, dirRel := range relMeta.GetDirectlyRelatedUserTypes() {
				if dirRel.GetType() == "user" && dirRel.GetCondition() == "tenant_match" {
					foundDirectUserTenantMatch["role"] = true
				}
			}
		}
	}

	for typeName, found := range foundCanGrant {
		if !found {
			t.Errorf("expected computed relation 'can_grant' not found on type %q", typeName)
		}
	}

	for typeName, found := range foundDirectUserTenantMatch {
		if !found {
			t.Errorf("expected direct 'user with tenant_match' not found on type %q", typeName)
		}
	}
}
