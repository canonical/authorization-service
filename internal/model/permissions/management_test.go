// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseRoleUUID(t *testing.T) {
	const canonical = "01923abc-7def-7abc-8def-0123456789ab"

	tests := []struct {
		name   string
		object string
		wantID string
		wantOK bool
	}{
		{
			name:   "canonical lowercase UUID",
			object: "role:" + canonical,
			wantID: canonical,
			wantOK: true,
		},
		{
			name:   "uppercase UUID",
			object: "role:" + strings.ToUpper(canonical),
		},
		{
			name:   "raw 32 hex UUID",
			object: "role:" + strings.ReplaceAll(canonical, "-", ""),
		},
		{
			name:   "braced UUID",
			object: "role:{" + canonical + "}",
		},
		{
			name:   "URN UUID",
			object: "role:urn:uuid:" + canonical,
		},
		{
			name:   "platform role",
			object: "role:admin",
		},
		{
			name:   "missing role prefix",
			object: canonical,
		},
		{
			name:   "wrong object type",
			object: "user:" + canonical,
		},
		{
			name:   "uppercase role prefix",
			object: "ROLE:" + canonical,
		},
		{
			name:   "empty UUID",
			object: "role:",
		},
		{
			name:   "leading whitespace",
			object: "role: " + canonical,
		},
		{
			name:   "trailing whitespace",
			object: "role:" + canonical + " ",
		},
		{
			name:   "trailing path segment",
			object: "role:" + canonical + ":extra",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, ok := ParseRoleUUID(tt.object)
			assert.Equal(t, tt.wantOK, ok)
			assert.Equal(t, tt.wantID, id)
		})
	}
}

func TestValidateUserID_Validation(t *testing.T) {
	testIdentifierValidation(t, ValidateUserID)
	assert.False(t, ValidateUserID("alice@example.com"))
	assert.True(t, ValidateSubjectID("alice@example.com"))
}

func TestValidateSubjectID_UnicodeAndControls(t *testing.T) {
	testIdentifierValidation(t, ValidateSubjectID)
}

func testIdentifierValidation(t *testing.T, validate func(string) bool) {
	t.Helper()

	tests := []struct {
		name string
		id   string
		want bool
	}{
		{name: "simple", id: "u1", want: true},
		{name: "uuid", id: "01923abc-7def-7abc-8def-0123456789ab", want: true},
		{name: "non-ASCII letter", id: "usér", want: true},
		{name: "empty", id: ""},
		{name: "wildcard", id: "*"},
		{name: "hash", id: "u#1"},
		{name: "colon", id: "u:1"},
		{name: "ASCII space", id: "u 1"},
		{name: "tab", id: "u\t1"},
		{name: "newline", id: "u\n1"},
		{name: "NUL", id: "u\x001"},
		{name: "delete", id: "u\x7f1"},
		{name: "C1 control", id: "u\u00851"},
		{name: "non-breaking space", id: "u\u00a01"},
		{name: "ogham space mark", id: "u\u16801"},
		{name: "en quad", id: "u\u20001"},
		{name: "em space", id: "u\u20031"},
		{name: "figure space", id: "u\u20071"},
		{name: "line separator", id: "u\u20281"},
		{name: "paragraph separator", id: "u\u20291"},
		{name: "narrow no-break space", id: "u\u202f1"},
		{name: "medium mathematical space", id: "u\u205f1"},
		{name: "ideographic space", id: "u\u30001"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, validate(tt.id))
		})
	}
}

func TestValidateObject(t *testing.T) {
	// "t:" is 2 bytes, so max ID length for "t" is 254 bytes (total 256).
	assert.True(t, ValidateObject("t", strings.Repeat("a", 254)))
	assert.False(t, ValidateObject("t", strings.Repeat("a", 255)))
	assert.False(t, ValidateObject("", "doc-1"))
	assert.False(t, ValidateObject("generic-asset", ""))
	assert.False(t, ValidateObject("generic-asset", "*"))
	assert.False(t, ValidateObject("generic-asset", "a:b"))
	assert.False(t, ValidateObject("generic-asset", "a#b"))
	assert.False(t, ValidateObject("generic-asset", "bad id"))
	assert.True(t, ValidateObject("group", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"))
	assert.False(t, ValidateObject("group", "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"))
	assert.False(t, ValidateObject("group", "not-a-uuid"))
	assert.True(t, ValidateObject("role", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"))
	assert.False(t, ValidateObject("role", "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"))
	assert.False(t, ValidateObject("role", "admin"))
	assert.False(t, ValidateObject("role", "not-a-uuid"))
}
