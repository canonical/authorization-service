//go:build integration

package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/worker"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

func insertReceivedRowWithTenant(t *testing.T, repo *repository.PostgresPermissionWorkRepository, slug, idem, tenant string, op *messagesv1.PermissionOperation) {
	t.Helper()
	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        slug,
		MessageId:      "msg-" + idem,
		IdempotencyKey: idem,
		Tenant:         &tenant,
		Operations:     []*messagesv1.PermissionOperation{op},
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if err := repo.Insert(context.Background(), permissions.WorkRow{
		Service:        slug,
		MessageID:      env.GetMessageId(),
		IdempotencyKey: idem,
		Version:        "1",
		IngestionTime:  time.Now().UTC(),
		Payload:        payload,
	}); err != nil {
		t.Fatalf("insert received row: %v", err)
	}
}

// TestWorker_RoleLinkSync_Integration verifies that a processed user-to-role and
// group-to-role assignee write synchronizes the user_roles and group_roles soft
// links (and their deletes remove them) in lockstep with authorization_tuples.
func TestWorker_RoleLinkSync_Integration(t *testing.T) {
	pgClient, pool := newTestPostgres(t)
	repo := repository.NewPostgresPermissionWorkRepository(pgClient, nil)

	suffix := suite.UniqueSuffix()
	serviceName := "payments"
	userID := "user:u-" + suffix
	groupID := "group:g-" + suffix
	userPart := "u-" + suffix
	groupPart := "g-" + suffix

	// Insert a real UUID-backed tenant role so the FK on user_roles/group_roles holds.
	roleUUID := "00000000-0000-7000-8000-" + fmt.Sprintf("%012d", time.Now().UnixNano()%1e12)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO roles (id, tenant, name) VALUES ($1, 'acme', $2)`, roleUUID, "role-"+suffix); err != nil {
		t.Fatalf("insert role: %v", err)
	}
	roleObj := "role:" + roleUUID

	applier := &fakeApplier{}
	proc := worker.NewProcessor(repo, applier, listen.NewDecoder(), 5, nil, suite.TestLogger)
	w := worker.NewWorker(repo, proc, 50, 100*time.Millisecond, time.Minute, nil, suite.TestLogger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := startWorker(ctx, w)

	// Write user + group role assignments.
	userAssign := "user-assign-" + suffix
	groupAssign := "group-assign-" + suffix
	insertReceivedRowWithTenant(t, repo, serviceName, userAssign, "acme", writeOperation(userID, "assignee", roleObj))
	insertReceivedRowWithTenant(t, repo, serviceName, groupAssign, "acme", writeOperation(groupID+"#member", "assignee", roleObj))
	waitForStatus(t, pool, serviceName, userAssign, "processed")
	waitForStatus(t, pool, serviceName, groupAssign, "processed")

	var storedTenant string
	if err := pool.QueryRow(context.Background(),
		`SELECT tenant FROM authorization_tuples WHERE subject = $1 AND relation = 'assignee' AND object = $2`,
		userID, roleObj).Scan(&storedTenant); err != nil || storedTenant != "acme" {
		t.Fatalf("expected authorization_tuples.tenant='acme', got %q err=%v", storedTenant, err)
	}

	var userCount, groupCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_roles WHERE user_id = $1 AND role_id = $2`, userPart, roleUUID).Scan(&userCount); err != nil {
		t.Fatalf("count user_roles: %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM group_roles WHERE group_id = $1 AND role_id = $2`, groupPart, roleUUID).Scan(&groupCount); err != nil {
		t.Fatalf("count group_roles: %v", err)
	}
	if userCount != 1 {
		t.Fatalf("expected 1 user_roles link, got %d", userCount)
	}
	if groupCount != 1 {
		t.Fatalf("expected 1 group_roles link, got %d", groupCount)
	}
	if got := countTuples(t, pool, userID, "assignee", roleObj); got != 1 {
		t.Fatalf("expected 1 authorization_tuples row for user assignment, got %d", got)
	}
	if got := countTuples(t, pool, groupID+"#member", "assignee", roleObj); got != 1 {
		t.Fatalf("expected 1 authorization_tuples row for group assignment, got %d", got)
	}

	// Idempotent duplicate assignment keeps link count at 1.
	dupAssign := "user-assign-dup-" + suffix
	insertReceivedRowWithTenant(t, repo, serviceName, dupAssign, "beta", writeOperation(userID, "assignee", roleObj))
	waitForStatus(t, pool, serviceName, dupAssign, "processed")
	if err := pool.QueryRow(context.Background(),
		`SELECT tenant FROM authorization_tuples WHERE subject = $1 AND relation = 'assignee' AND object = $2`,
		userID, roleObj).Scan(&storedTenant); err != nil || storedTenant != "beta" {
		t.Fatalf("expected ON CONFLICT DO UPDATE to set tenant='beta', got %q err=%v", storedTenant, err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_roles WHERE user_id = $1 AND role_id = $2`, userPart, roleUUID).Scan(&userCount); err != nil {
		t.Fatalf("count user_roles after duplicate: %v", err)
	}
	if userCount != 1 {
		t.Fatalf("expected idempotent user_roles link count 1, got %d", userCount)
	}

	// Platform role (non-UUID) and non-assignee relation must process without creating role links.
	platformAssign := "platform-role-" + suffix
	nonAssignee := "non-assignee-" + suffix
	insertReceivedRow(t, repo, serviceName, platformAssign, writeOperation(userID, "assignee", "role:admin"))
	insertReceivedRow(t, repo, serviceName, nonAssignee, writeOperation(userID, "viewer", roleObj))
	waitForStatus(t, pool, serviceName, platformAssign, "processed")
	waitForStatus(t, pool, serviceName, nonAssignee, "processed")
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_roles WHERE user_id = $1`, userPart).Scan(&userCount); err != nil {
		t.Fatalf("count user_roles after negative paths: %v", err)
	}
	if userCount != 1 {
		t.Fatalf("expected no extra links for platform/non-assignee tuples, got %d", userCount)
	}

	// Soft-deleted role must not create role links.
	deletedRoleUUID := "00000000-0000-7000-8000-" + fmt.Sprintf("%012d", (time.Now().UnixNano()+1)%1e12)
	if _, err := pool.Exec(context.Background(),
		`INSERT INTO roles (id, tenant, name, deleted_at) VALUES ($1, '', $2, now())`, deletedRoleUUID, "deleted-role-"+suffix); err != nil {
		t.Fatalf("insert soft-deleted role: %v", err)
	}
	deletedAssign := "deleted-role-assign-" + suffix
	insertReceivedRow(t, repo, serviceName, deletedAssign, writeOperation(userID, "assignee", "role:"+deletedRoleUUID))
	waitForStatus(t, pool, serviceName, deletedAssign, "processed")
	var deletedCount int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_roles WHERE user_id = $1 AND role_id = $2`, userPart, deletedRoleUUID).Scan(&deletedCount); err != nil {
		t.Fatalf("count user_roles for deleted role: %v", err)
	}
	if deletedCount != 0 {
		t.Fatalf("expected 0 user_roles links for soft-deleted role, got %d", deletedCount)
	}
	// Delete the assignments; the links must be removed.
	userDel := "user-del-" + suffix
	groupDel := "group-del-" + suffix
	insertReceivedRowWithTenant(t, repo, serviceName, userDel, "gamma", &messagesv1.PermissionOperation{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
		Subject:  userID,
		Relation: "assignee",
		Object:   roleObj,
	})
	insertReceivedRowWithTenant(t, repo, serviceName, groupDel, "gamma", &messagesv1.PermissionOperation{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
		Subject:  groupID + "#member",
		Relation: "assignee",
		Object:   roleObj,
	})
	waitForStatus(t, pool, serviceName, userDel, "processed")
	waitForStatus(t, pool, serviceName, groupDel, "processed")

	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_roles WHERE user_id = $1 AND role_id = $2`, userPart, roleUUID).Scan(&userCount); err != nil {
		t.Fatalf("count user_roles after delete: %v", err)
	}
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM group_roles WHERE group_id = $1 AND role_id = $2`, groupPart, roleUUID).Scan(&groupCount); err != nil {
		t.Fatalf("count group_roles after delete: %v", err)
	}
	if userCount != 0 {
		t.Fatalf("expected user_roles link removed, got %d", userCount)
	}
	if groupCount != 0 {
		t.Fatalf("expected group_roles link removed, got %d", groupCount)
	}
	if got := countTuples(t, pool, userID, "assignee", roleObj); got != 0 {
		t.Fatalf("expected 0 authorization_tuples rows after user delete, got %d", got)
	}
	if got := countTuples(t, pool, groupID+"#member", "assignee", roleObj); got != 0 {
		t.Fatalf("expected 0 authorization_tuples rows after group delete, got %d", got)
	}
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("worker shutdown error: %v", err)
	}

	// Simulate a concurrent soft-delete between OpenFGA write and DB bookkeeping:
	// RecordProcessed on a federated service's write must enqueue cleanup_role_id
	// owned by permissions.ReservedManagementSlug ("authorization-service").
	racePayload, err := proto.Marshal(&messagesv1.PermissionUpdateEnvelope{
		Version: "1", Service: serviceName, MessageId: "msg-race-" + suffix, IdempotencyKey: "race-" + suffix,
	})
	if err != nil {
		t.Fatalf("marshal race envelope: %v", err)
	}
	raceRowID, err := repo.InsertReturningID(context.Background(), permissions.WorkRow{
		Service: serviceName, MessageID: "msg-race-" + suffix, IdempotencyKey: "race-" + suffix,
		Version: "1", IngestionTime: time.Now().UTC(), Payload: racePayload,
	})
	if err != nil {
		t.Fatalf("insert race row: %v", err)
	}
	if err := repo.RecordProcessed(context.Background(), raceRowID, serviceName,
		[]permissions.Tuple{{Subject: userID, Relation: "assignee", Object: "role:" + deletedRoleUUID}}, nil); err != nil {
		t.Fatalf("RecordProcessed race row: %v", err)
	}
	var cleanupRows int
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM permission_update_work WHERE cleanup_role_id = $1 AND service = $2`,
		deletedRoleUUID, permissions.ReservedManagementSlug).Scan(&cleanupRows); err != nil || cleanupRows != 1 {
		t.Fatalf("expected 1 cleanup work row owned by %s for late write, got %d err=%v", permissions.ReservedManagementSlug, cleanupRows, err)
	}
}
