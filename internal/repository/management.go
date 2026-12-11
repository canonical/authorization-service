// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package repository

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/permissions"
)

// ErrAlreadyExists is returned when a role name is already active in the tenant.
var ErrAlreadyExists = errors.New("role already exists")

// ManagementRepository provides the read/write surface for the ReBAC management
// API: tenant-scoped roles, user_roles/group_roles soft links, and direct-only
// keyset-paginated permission projections over authorization_tuples.
type ManagementRepository interface {
	// Role lifecycle
	UpsertRole(ctx context.Context, role *permissions.Role) (written bool, err error)
	GetRole(ctx context.Context, tenant, id string) (*permissions.Role, error)
	ListRoles(ctx context.Context, tenant string, after int64, pageSize int) ([]permissions.Role, int64, error)
	// SoftDeleteRole marks the role deleted and builds its cleanup work row in
	// the same transaction. buildWork receives the assignments and grants to
	// clean up and returns the work row to insert. found is false when no active
	// role exists in the tenant.
	SoftDeleteRole(ctx context.Context, tenant, id string, buildWork func(userIDs, groupIDs []string, grants []permissions.Tuple) (permissions.WorkRow, error)) (opID string, found bool, err error)

	// Role links
	ListUserRoles(ctx context.Context, tenant, userID string, after int64, pageSize int) ([]permissions.Role, int64, error)
	ListGroupRoles(ctx context.Context, tenant, groupID string, after int64, pageSize int) ([]permissions.Role, int64, error)

	// Direct permission projections
	ListUserPermissions(ctx context.Context, tenant, userID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error)
	ListRolePermissions(ctx context.Context, tenant, roleID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error)
	ListGroupPermissions(ctx context.Context, tenant, groupID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error)
}

// PermissionFilter narrows direct permission projections. Relations is the
// expanded set of concrete stored relations to match (from ModelInspector).
type PermissionFilter struct {
	ResourceType   string
	ResourceID     string
	PermissionType string
	Relations      []string // expanded relations to match (relation = ANY); empty = no relation filter
	Exact          bool
	After          int64
	PageSize       int
}

// Compile-time check to ensure PostgresManagementRepository implements the interface.
var _ ManagementRepository = (*PostgresManagementRepository)(nil)

// PostgresManagementRepository implements ManagementRepository using PostgreSQL.
type PostgresManagementRepository struct {
	db      postgres.DBClientInterface
	metrics Metrics
}

// NewPostgresManagementRepository creates a new PostgresManagementRepository.
// If metrics is nil a no-op is used.
func NewPostgresManagementRepository(db postgres.DBClientInterface, metrics Metrics) *PostgresManagementRepository {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &PostgresManagementRepository{db: db, metrics: metrics}
}

// UpsertRole creates or updates a role by ID within its tenant. written is
// false when the ID belongs to another tenant or a soft-deleted role.
func (r *PostgresManagementRepository) UpsertRole(ctx context.Context, role *permissions.Role) (written bool, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_upsert_role", err, time.Since(start)) }()

	tag, err := r.db.Exec(ctx, `
		INSERT INTO roles (id, tenant, name, description)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (id) DO UPDATE
		SET name = EXCLUDED.name, description = EXCLUDED.description, updated_at = now()
		WHERE roles.deleted_at IS NULL AND roles.tenant = EXCLUDED.tenant
	`, role.ID, role.Tenant, role.Name, role.Description)
	if err != nil {
		if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && pgErr.Code == pgUniqueViolation {
			return false, ErrAlreadyExists
		}
		return false, fmt.Errorf("failed to upsert role: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// GetRole returns one active role by ID within a tenant.
func (r *PostgresManagementRepository) GetRole(ctx context.Context, tenant, id string) (role *permissions.Role, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_get_role", err, time.Since(start)) }()

	role = &permissions.Role{}
	err = r.db.QueryRow(ctx, `
		SELECT id, seq_id, tenant, name, description, created_at, updated_at, deleted_at
		FROM roles
		WHERE id = $1 AND tenant = $2 AND deleted_at IS NULL
	`, id, tenant).Scan(
		&role.ID, &role.SeqID, &role.Tenant, &role.Name, &role.Description,
		&role.CreatedAt, &role.UpdatedAt, &role.DeletedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get role: %w", err)
	}
	return role, nil
}

// ListRoles returns active roles in a tenant via seq_id keyset pagination.
func (r *PostgresManagementRepository) ListRoles(ctx context.Context, tenant string, after int64, pageSize int) (roles []permissions.Role, next int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_list_roles", err, time.Since(start)) }()

	if pageSize <= 0 {
		pageSize = 50
	}

	rows, err := r.db.Query(ctx, `
		SELECT id, seq_id, tenant, name, description, created_at, updated_at, deleted_at
		FROM roles
		WHERE tenant = $1 AND deleted_at IS NULL AND seq_id > $2
		ORDER BY seq_id ASC
		LIMIT $3
	`, tenant, after, pageSize+1)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list roles: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var ro permissions.Role
		if err := rows.Scan(&ro.ID, &ro.SeqID, &ro.Tenant, &ro.Name, &ro.Description, &ro.CreatedAt, &ro.UpdatedAt, &ro.DeletedAt); err != nil {
			return nil, 0, fmt.Errorf("failed to scan role: %w", err)
		}
		roles = append(roles, ro)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(roles) > pageSize {
		next = roles[pageSize-1].SeqID
		roles = roles[:pageSize]
	}
	return roles, next, nil
}

// SoftDeleteRole marks a role deleted in the target tenant, reads the
// assignments and direct resource grants to clean up, and inserts the cleanup
// work row in the same transaction. buildWork turns that snapshot into the
// durable work row; an error rolls the soft-delete back.
func (r *PostgresManagementRepository) SoftDeleteRole(ctx context.Context, tenant, id string, buildWork func(userIDs, groupIDs []string, grants []permissions.Tuple) (permissions.WorkRow, error)) (opID string, found bool, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_soft_delete_role", err, time.Since(start)) }()

	tx, err := r.db.Begin(ctx)
	if err != nil {
		return "", false, fmt.Errorf("failed to begin soft-delete transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	// Soft-delete the role, returning its seq_id for the link reads.
	var seqID int64
	err = tx.QueryRow(ctx, `
		UPDATE roles SET deleted_at = now(), updated_at = now()
		WHERE id = $1 AND tenant = $2 AND deleted_at IS NULL
		RETURNING seq_id
	`, id, tenant).Scan(&seqID)
	if err == pgx.ErrNoRows {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("failed to soft-delete role: %w", err)
	}

	// Read user assignments.
	var userIDs []string
	urRows, err := tx.Query(ctx, `SELECT user_id FROM user_roles WHERE role_id = $1`, id)
	if err != nil {
		return "", true, fmt.Errorf("failed to read user_roles: %w", err)
	}
	for urRows.Next() {
		var uid string
		if err := urRows.Scan(&uid); err != nil {
			urRows.Close()
			return "", true, err
		}
		userIDs = append(userIDs, uid)
	}
	urRows.Close()

	// Read group assignments.
	var groupIDs []string
	grRows, err := tx.Query(ctx, `SELECT group_id FROM group_roles WHERE role_id = $1`, id)
	if err != nil {
		return "", true, fmt.Errorf("failed to read group_roles: %w", err)
	}
	for grRows.Next() {
		var gid string
		if err := grRows.Scan(&gid); err != nil {
			grRows.Close()
			return "", true, err
		}
		groupIDs = append(groupIDs, gid)
	}
	grRows.Close()

	// Read direct resource grants for the role (subject role:<id>#assignee).
	// The tuple mirror is tenant-less, so match the role across all labels.
	var grants []permissions.Tuple
	grantRows, err := tx.Query(ctx, `
		SELECT subject, user_set_subject_relation, relation, object
		FROM authorization_tuples
		WHERE subject_type = 'role' AND subject_id = $1
	`, id)
	if err != nil {
		return "", true, fmt.Errorf("failed to read role grants: %w", err)
	}
	for grantRows.Next() {
		var subject, object, relation string
		var userset sql.NullString
		if err := grantRows.Scan(&subject, &userset, &relation, &object); err != nil {
			grantRows.Close()
			return "", true, err
		}
		var us *string
		if userset.Valid {
			v := userset.String
			us = &v
		}
		grants = append(grants, permissions.Tuple{
			Subject:  permissions.FormatSubject(subject, us),
			Relation: relation,
			Object:   object,
		})
	}
	grantRows.Close()

	workRow, err := buildWork(userIDs, groupIDs, grants)
	if err != nil {
		return "", true, err
	}
	opID, err = insertWorkRow(ctx, tx, workRow)
	if err != nil {
		return "", true, err
	}

	if err := tx.Commit(ctx); err != nil {
		return "", true, fmt.Errorf("failed to commit soft-delete: %w", err)
	}
	return opID, true, nil
}

// ListUserRoles returns active roles assigned to a user via seq_id keyset pagination.
func (r *PostgresManagementRepository) ListUserRoles(ctx context.Context, tenant, userID string, after int64, pageSize int) (roles []permissions.Role, next int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_list_user_roles", err, time.Since(start)) }()

	if pageSize <= 0 {
		pageSize = 50
	}

	rows, err := r.db.Query(ctx, `
		SELECT r.id, r.seq_id, r.tenant, r.name, r.description, r.created_at, r.updated_at, r.deleted_at, ur.seq_id
		FROM user_roles ur
		JOIN roles r ON r.id = ur.role_id
		WHERE ur.user_id = $1 AND r.tenant = $2 AND r.deleted_at IS NULL AND ur.seq_id > $3
		ORDER BY ur.seq_id ASC
		LIMIT $4
	`, userID, tenant, after, pageSize+1)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list user roles: %w", err)
	}
	defer rows.Close()

	var linkSeqs []int64
	for rows.Next() {
		var ro permissions.Role
		var linkSeq int64
		if err := rows.Scan(&ro.ID, &ro.SeqID, &ro.Tenant, &ro.Name, &ro.Description, &ro.CreatedAt, &ro.UpdatedAt, &ro.DeletedAt, &linkSeq); err != nil {
			return nil, 0, fmt.Errorf("failed to scan user role: %w", err)
		}
		roles = append(roles, ro)
		linkSeqs = append(linkSeqs, linkSeq)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(roles) > pageSize {
		next = linkSeqs[pageSize-1]
		roles = roles[:pageSize]
	}
	return roles, next, nil
}

// ListGroupRoles returns active roles assigned to a group via seq_id keyset pagination.
func (r *PostgresManagementRepository) ListGroupRoles(ctx context.Context, tenant, groupID string, after int64, pageSize int) (roles []permissions.Role, next int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery("management_list_group_roles", err, time.Since(start)) }()

	if pageSize <= 0 {
		pageSize = 50
	}

	rows, err := r.db.Query(ctx, `
		SELECT r.id, r.seq_id, r.tenant, r.name, r.description, r.created_at, r.updated_at, r.deleted_at, gr.seq_id
		FROM group_roles gr
		JOIN roles r ON r.id = gr.role_id
		WHERE gr.group_id = $1 AND r.tenant = $2 AND r.deleted_at IS NULL AND gr.seq_id > $3
		ORDER BY gr.seq_id ASC
		LIMIT $4
	`, groupID, tenant, after, pageSize+1)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to list group roles: %w", err)
	}
	defer rows.Close()

	var linkSeqs []int64
	for rows.Next() {
		var ro permissions.Role
		var linkSeq int64
		if err := rows.Scan(&ro.ID, &ro.SeqID, &ro.Tenant, &ro.Name, &ro.Description, &ro.CreatedAt, &ro.UpdatedAt, &ro.DeletedAt, &linkSeq); err != nil {
			return nil, 0, fmt.Errorf("failed to scan group role: %w", err)
		}
		roles = append(roles, ro)
		linkSeqs = append(linkSeqs, linkSeq)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(roles) > pageSize {
		next = linkSeqs[pageSize-1]
		roles = roles[:pageSize]
	}
	return roles, next, nil
}

// ListUserPermissions returns direct resource grants stored for a user
// (excluding role assignee rows) via seq_id keyset pagination.
func (r *PostgresManagementRepository) ListUserPermissions(ctx context.Context, tenant, userID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	return r.listDirectPermissions(ctx, "management_list_user_permissions", tenant, "user", userID, nil, true, f)
}

// ListRolePermissions returns direct resource grants stored for a role
// (subject role:<id>#assignee) via seq_id keyset pagination.
func (r *PostgresManagementRepository) ListRolePermissions(ctx context.Context, tenant, roleID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	assignee := "assignee"
	return r.listDirectPermissions(ctx, "management_list_role_permissions", tenant, "role", roleID, &assignee, false, f)
}

// ListGroupPermissions returns direct resource grants stored for a group
// (subject group:<id>#member, excluding role assignee rows) via seq_id keyset
// pagination.
func (r *PostgresManagementRepository) ListGroupPermissions(ctx context.Context, tenant, groupID string, f PermissionFilter) ([]permissions.DirectGrant, int64, error) {
	member := "member"
	return r.listDirectPermissions(ctx, "management_list_group_permissions", tenant, "group", groupID, &member, true, f)
}

// listDirectQueries runs a direct-only keyset scan on authorization_tuples for
// one subject. When usersetRelation is nil it matches rows with no userset;
// otherwise it matches the given userset relation. When excludeRoleObjects is
// true, rows whose object_type is 'role' are excluded (for user/group direct
// resource queries).
func (r *PostgresManagementRepository) listDirectPermissions(ctx context.Context, op, tenant, subjectType, subjectID string, usersetRelation *string, excludeRoleObjects bool, f PermissionFilter) (grants []permissions.DirectGrant, next int64, err error) {
	start := time.Now()
	defer func() { r.metrics.ObserveQuery(op, err, time.Since(start)) }()

	pageSize := f.PageSize
	if pageSize <= 0 {
		pageSize = 50
	}

	b := r.db.Builder().
		Select("seq_id", "tenant", "subject_type", "subject_id", "user_set_subject_relation", "relation", "object_type", "object_id", "object", "created_at").
		From("authorization_tuples").
		Where(sq.Eq{"tenant": tenant, "subject_type": subjectType, "subject_id": subjectID}).
		Where(sq.Gt{"seq_id": f.After}).
		OrderBy("seq_id ASC").
		Limit(uint64(pageSize) + 1)

	if usersetRelation == nil {
		b = b.Where(sq.Eq{"user_set_subject_relation": nil})
	} else {
		b = b.Where(sq.Eq{"user_set_subject_relation": *usersetRelation})
	}
	if excludeRoleObjects {
		b = b.Where(sq.NotEq{"object_type": "role"})
	}
	if f.ResourceType != "" {
		b = b.Where(sq.Eq{"object_type": f.ResourceType})
	}
	if f.ResourceID != "" {
		b = b.Where(sq.Eq{"object_id": f.ResourceID})
	}
	if len(f.Relations) > 0 {
		b = b.Where(sq.Eq{"relation": f.Relations})
	} else if f.PermissionType != "" && f.Exact {
		b = b.Where(sq.Eq{"relation": f.PermissionType})
	}

	query, args, err := b.ToSql()
	if err != nil {
		return nil, 0, fmt.Errorf("failed to build direct permission query: %w", err)
	}

	rows, err := r.db.Query(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to query direct permissions: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var g permissions.DirectGrant
		var userset sql.NullString
		if err := rows.Scan(&g.SeqID, &g.Tenant, &g.SubjectType, &g.SubjectID, &userset, &g.Relation, &g.ObjectType, &g.ObjectID, &g.Object, &g.CreatedAt); err != nil {
			return nil, 0, fmt.Errorf("failed to scan direct grant: %w", err)
		}
		if userset.Valid {
			v := userset.String
			g.UsersetRelation = &v
		}
		grants = append(grants, g)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if len(grants) > pageSize {
		next = grants[pageSize-1].SeqID
		grants = grants[:pageSize]
	}
	return grants, next, nil
}

// NewRoleID generates a new UUIDv7 role ID.
func NewRoleID() (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	return id.String(), nil
}

// IsRoleID reports whether id is a UUID-backed tenant role reference.
func IsRoleID(id string) bool {
	_, err := uuid.Parse(strings.TrimPrefix(id, "role:"))
	return err == nil
}
