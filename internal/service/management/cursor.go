// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"encoding/base64"
	"strconv"
	"strings"
)

const cursorVersion = "v1"

// Cursor scopes bind an opaque cursor token to the list endpoint that minted it
// so cross-endpoint cursor reuse fails cleanly with InvalidArgument.
const (
	cursorScopeRoles            = "roles"
	cursorScopeRoleUsers        = "role_users"
	cursorScopeRoleGroups       = "role_groups"
	cursorScopeRolePermissions  = "role_permissions"
	cursorScopeUserPermissions  = "user_permissions"
	cursorScopeGroupPermissions = "group_permissions"
	cursorScopeUserRoles        = "user_roles"
	cursorScopeGroupRoles       = "group_roles"
)

// encodeCursor formats a positive keyset sequence ID as an opaque, versioned,
// endpoint-scoped base64url token without padding.
func encodeCursor(scope string, seq int64) string {
	if seq <= 0 {
		return ""
	}
	payload := cursorVersion + ":" + scope + ":" + strconv.FormatInt(seq, 10)
	return base64.RawURLEncoding.EncodeToString([]byte(payload))
}

// decodeCursor parses an opaque cursor token for expectedScope. An empty after
// token returns 0 (start of collection). Raw integers, malformed tokens,
// unknown versions, and cursors from another endpoint are rejected.
func decodeCursor(expectedScope, after string) (int64, error) {
	if after == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(after)
	if err != nil {
		return 0, errInvalidArgument
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) != 3 || parts[0] != cursorVersion || parts[1] != expectedScope {
		return 0, errInvalidArgument
	}
	n, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || n <= 0 {
		return 0, errInvalidArgument
	}
	return n, nil
}
