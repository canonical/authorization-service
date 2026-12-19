// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package management

import (
	"encoding/base64"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeDecodeCursor_RoundTripAllScopes(t *testing.T) {
	scopes := []string{
		cursorScopeRoles,
		cursorScopeRoleUsers,
		cursorScopeRoleGroups,
		cursorScopeRolePermissions,
		cursorScopeUserPermissions,
		cursorScopeGroupPermissions,
		cursorScopeUserRoles,
		cursorScopeGroupRoles,
	}

	for _, scope := range scopes {
		t.Run(scope, func(t *testing.T) {
			token := encodeCursor(scope, 4821)
			require.NotEmpty(t, token)
			assert.NotEqual(t, "4821", token)

			seq, err := decodeCursor(scope, token)
			require.NoError(t, err)
			assert.Equal(t, int64(4821), seq)
		})
	}
}

func TestEncodeCursor_NonPositiveReturnsEmpty(t *testing.T) {
	assert.Empty(t, encodeCursor(cursorScopeRoles, 0))
	assert.Empty(t, encodeCursor(cursorScopeRoles, -5))
}

func TestDecodeCursor_EmptyReturnsZero(t *testing.T) {
	seq, err := decodeCursor(cursorScopeRoles, "")
	require.NoError(t, err)
	assert.Equal(t, int64(0), seq)
}

func TestDecodeCursor_RejectsInvalidTokens(t *testing.T) {
	rolesToken := encodeCursor(cursorScopeRoles, 42)
	padded := base64.URLEncoding.EncodeToString([]byte("v1:roles:42"))
	wrongVersion := base64.RawURLEncoding.EncodeToString([]byte("v2:roles:42"))
	zeroSeq := base64.RawURLEncoding.EncodeToString([]byte("v1:roles:0"))
	negSeq := base64.RawURLEncoding.EncodeToString([]byte("v1:roles:-7"))
	badSeq := base64.RawURLEncoding.EncodeToString([]byte("v1:roles:abc"))
	tooShort := base64.RawURLEncoding.EncodeToString([]byte("v1:roles"))
	tooLong := base64.RawURLEncoding.EncodeToString([]byte("v1:roles:42:extra"))

	cases := []struct {
		name  string
		scope string
		token string
	}{
		{name: "raw integer", scope: cursorScopeRoles, token: "42"},
		{name: "raw zero", scope: cursorScopeRoles, token: "0"},
		{name: "invalid base64", scope: cursorScopeRoles, token: "!!!not-base64!!!"},
		{name: "padded base64", scope: cursorScopeRoles, token: padded},
		{name: "cross-endpoint cursor", scope: cursorScopeRoleUsers, token: rolesToken},
		{name: "unknown version", scope: cursorScopeRoles, token: wrongVersion},
		{name: "zero sequence", scope: cursorScopeRoles, token: zeroSeq},
		{name: "negative sequence", scope: cursorScopeRoles, token: negSeq},
		{name: "non-numeric sequence", scope: cursorScopeRoles, token: badSeq},
		{name: "missing parts", scope: cursorScopeRoles, token: tooShort},
		{name: "extra parts", scope: cursorScopeRoles, token: tooLong},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seq, err := decodeCursor(tc.scope, tc.token)
			assert.ErrorIs(t, err, errInvalidArgument)
			assert.Zero(t, seq)
		})
	}
}
