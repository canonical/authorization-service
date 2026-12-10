// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// Role is a tenant-scoped named grouping managed by the ReBAC management API.
// DeletedAt soft-deletes the role so reads exclude it immediately while
// asynchronous cleanup removes its assignments and resource permissions.
type Role struct {
	ID          string
	SeqID       int64
	Tenant      string
	Name        string
	Description string
	IsSystem    bool
	RoleTypes   []string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	DeletedAt   *time.Time
}

// UserRole is a persisted user-to-role assignment (user -> role soft link).
type UserRole struct {
	UserID    string
	RoleID    string
	SeqID     int64
	CreatedAt time.Time
}

// GroupRole is a persisted group-to-role assignment (group -> role soft link).
// Group membership (user -> group) is never persisted; it stays ephemeral in
// STS TokenClaims.groups.
type GroupRole struct {
	GroupID   string
	RoleID    string
	SeqID     int64
	CreatedAt time.Time
}

// DirectGrant is a single direct resource permission row projected from
// authorization_tuples for keyset-paginated listing. It carries the decomposed
// subject and object parts plus the cursor sequence.
type DirectGrant struct {
	SeqID           int64
	Tenant          string
	SubjectType     string
	SubjectID       string
	UsersetRelation *string
	Relation        string
	ObjectType      string
	ObjectID        string
	Object          string
	CreatedAt       time.Time
}

// OperationRecord is the status view of a queued management mutation returned
// by GET /api/v1/operations/{operation_id}.
type OperationRecord struct {
	ID            string
	Service       string
	Status        WorkStatus
	Tenant        string
	CreatedAt     time.Time
	UpdatedAt     time.Time
	LastError     *string
	LastErrorCode *string
}

// PermissionItem is a natural-key permission operation on a resource supplied
// by management API payloads.
type PermissionItem struct {
	ResourceType   string
	ResourceID     string
	PermissionType string
}

// ValidateUserID reports whether id is a syntactically valid STS subject
// identifier (non-empty, not "*", <= 250 bytes, and free of "#", ":",
// whitespace, and control characters).
func ValidateUserID(id string) bool {
	return ValidateGroupID(id)
}

// RoleType describes a built-in or service-defined role template and its
// seeded resource permission rules.
type RoleType struct {
	ID          string
	Slug        string
	Service     string
	Description string
	IsBuiltin   bool
	Rules       []RoleTypeRule
}

// RoleTypeRule maps one object resource type to the relations granted by a
// role type.
type RoleTypeRule struct {
	ObjectResourceType string
	Relations          []string
}

// ResourceRecord represents a tracked resource in authorization_resources.
type ResourceRecord struct {
	SeqID      int64
	Tenant     string
	Service    string
	ObjectType string
	ObjectID   string
}

// BackfillTupleGrant is a role-to-relation grant resolved from role_types and
// role_type_mappings for resource creation backfill.
type BackfillTupleGrant struct {
	RoleID   string
	Relation string
}

// ValidateGroupID reports whether id is a syntactically valid OpenFGA group
// identifier (non-empty, not "*", <= 250 bytes, and free of "#", ":",
// whitespace, and control characters). It matches the fail-closed validation
// applied to STS TokenClaims.groups in the external authorization service.
func ValidateGroupID(id string) bool {
	if id == "" || id == "*" || len(id) > 250 {
		return false
	}
	for _, r := range id {
		if r == '#' || r == ':' {
			return false
		}
		if r <= 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			return false
		}
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// ParseRoleUUID extracts the canonical lowercase UUID from a "role:<uuid>"
// object. It returns false for platform roles such as "role:admin" and for
// non-canonical spellings such as uppercase, raw hex, braced, or URN forms.
func ParseRoleUUID(object string) (string, bool) {
	const prefix = "role:"
	if !strings.HasPrefix(object, prefix) {
		return "", false
	}
	suffix := object[len(prefix):]
	id, err := uuid.Parse(suffix)
	if err != nil {
		return "", false
	}
	canonical := id.String()
	if suffix != canonical {
		return "", false
	}
	return canonical, true
}
