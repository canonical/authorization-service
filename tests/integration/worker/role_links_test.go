//go:build integration

package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/repository"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/service/worker"
	"github.com/canonical/authorization-service/tests/integration/suite"
)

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
		`INSERT INTO roles (id, tenant, name) VALUES ($1, '', $2)`, roleUUID, "role-"+suffix); err != nil {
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
	insertReceivedRow(t, repo, serviceName, userAssign, writeOperation(userID, "assignee", roleObj))
	insertReceivedRow(t, repo, serviceName, groupAssign, writeOperation(groupID+"#member", "assignee", roleObj))
	waitForStatus(t, pool, serviceName, userAssign, "processed")
	waitForStatus(t, pool, serviceName, groupAssign, "processed")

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
	insertReceivedRow(t, repo, serviceName, dupAssign, writeOperation(userID, "assignee", roleObj))
	waitForStatus(t, pool, serviceName, dupAssign, "processed")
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
	insertReceivedRow(t, repo, serviceName, userDel, &messagesv1.PermissionOperation{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
		Subject:  userID,
		Relation: "assignee",
		Object:   roleObj,
	})
	insertReceivedRow(t, repo, serviceName, groupDel, &messagesv1.PermissionOperation{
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
}
