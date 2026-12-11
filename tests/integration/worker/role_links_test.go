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

	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("worker shutdown error: %v", err)
	}
}
