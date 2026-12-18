// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
)

// BuiltinRoleTypes lists the sorted built-in role_type slugs seeded by migration
// 00005 and materialized as tenant system roles. Callers must not mutate it.
var BuiltinRoleTypes = []string{"admin", "editor", "viewer"}

// IsBuiltinRoleType reports whether slug is one of BuiltinRoleTypes.
func IsBuiltinRoleType(slug string) bool {
	return slices.Contains(BuiltinRoleTypes, slug)
}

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
}

// TypeRelations pairs a manageable resource_type with the concrete stored
// relations that satisfy a permission_type filter for that type.
type TypeRelations struct {
	ResourceType string
	Relations    []string
}

// OperationRecord is the status view of a queued management mutation returned
// by GET /api/v1/operations/{operation_id}.
type OperationRecord struct {
	ID             string
	Service        string
	IdempotencyKey string
	Status         WorkStatus
	Tenant         string
	CreatedAt      time.Time
	UpdatedAt      time.Time
	LastError      *string
	LastErrorCode  *string
}

// PermissionItem is a natural-key permission operation on a resource supplied
// by management API payloads.
type PermissionItem struct {
	ResourceType   string
	ResourceID     string
	PermissionType string
}

// ValidateUserID reports whether id is a syntactically valid STS subject
// identifier (non-empty, not "*", <= 250 bytes, and free of "#", ":", "@",
// whitespace, and control characters).
func ValidateUserID(id string) bool {
	return ValidateSubjectID(id) && !strings.ContainsRune(id, '@')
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

// ValidateSubjectID reports whether id is a syntactically valid STS subject
// identifier (non-empty, not "*", <= 250 bytes, and free of "#", ":",
// whitespace, and control characters). It does not validate UUIDs;
// TokenClaims.groups are validated with CanonicalGroupUUID/ValidateGroupUUID.
func ValidateSubjectID(id string) bool {
	return id != "" && id != "*" && len(id) <= 250 && isValidIDChars(id)
}

// CanonicalGroupUUID parses id as a UUID and returns its canonical lowercase
// form. It accepts any spelling that google/uuid.Parse accepts (uppercase,
// braced, URN, or unhyphenated) and normalizes it. For 38-character inputs,
// it requires surrounding '{' and '}' braces. It returns false for non-UUID
// input. Nil UUIDs are accepted, consistent with ParseRoleUUID. Braced, URN,
// and unhyphenated spellings of one UUID collapse to the same canonical key.
func CanonicalGroupUUID(id string) (string, bool) {
	if len(id) == 38 && (id[0] != '{' || id[37] != '}') {
		return "", false
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return "", false
	}
	return parsed.String(), true
}

// ValidateGroupUUID reports whether id is already in canonical lowercase UUID
// form, mirroring ParseRoleUUID. Non-canonical spellings are rejected.
func ValidateGroupUUID(id string) bool {
	parsed, err := uuid.Parse(id)
	if err != nil {
		return false
	}
	return id == parsed.String()
}

// ValidateObject reports whether typ and id form a syntactically valid OpenFGA
// "<type>:<id>" object reference (non-empty type and id, id != "*", total
// length <= 256 bytes, and id free of "#", ":", whitespace, and control chars).
// When typ is "group" or "role", id must also be a canonical lowercase UUID.
func ValidateObject(typ, id string) bool {
	if typ == "" || id == "" || id == "*" || len(typ)+1+len(id) > 256 {
		return false
	}
	if typ == "group" || typ == "role" {
		return ValidateGroupUUID(id)
	}
	return isValidIDChars(id)
}

func isValidIDChars(id string) bool {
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
