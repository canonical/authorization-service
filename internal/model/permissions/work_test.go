// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseSubject(t *testing.T) {
	t.Run("plain subject without userset relation", func(t *testing.T) {
		base, rel := ParseSubject("user:u1")
		assert.Equal(t, "user:u1", base)
		assert.Nil(t, rel)
	})

	t.Run("subject with userset relation", func(t *testing.T) {
		base, rel := ParseSubject("group:g1#member")
		assert.Equal(t, "group:g1", base)
		if assert.NotNil(t, rel) {
			assert.Equal(t, "member", *rel)
		}
	})
}

func TestFormatSubject(t *testing.T) {
	t.Run("plain subject", func(t *testing.T) {
		assert.Equal(t, "user:u1", FormatSubject("user:u1", nil))
	})

	t.Run("userset relation round trip", func(t *testing.T) {
		rel := "member"
		assert.Equal(t, "group:g1#member", FormatSubject("group:g1", &rel))
	})
}

func TestValidateSubjectID(t *testing.T) {
	valid := []string{"g-eng", "01923abc-7def-7abc-8def-0123456789ab", "a"}
	for _, id := range valid {
		assert.True(t, ValidateSubjectID(id), "expected %q to be valid", id)
	}

	invalid := []string{"", "*", "g#x", "g:x", "g x", "g\nx", "g\x00x"}
	for _, id := range invalid {
		assert.False(t, ValidateSubjectID(id), "expected %q to be invalid", id)
	}

	// 251-byte ID exceeds the limit.
	long := make([]byte, 251)
	for i := range long {
		long[i] = 'a'
	}
	assert.False(t, ValidateSubjectID(string(long)), "expected 251-byte id to be invalid")

	// 250-byte ID is the accepted boundary.
	boundary := make([]byte, 250)
	for i := range boundary {
		boundary[i] = 'a'
	}
	assert.True(t, ValidateSubjectID(string(boundary)), "expected 250-byte id to be valid")
}

func TestCanonicalGroupUUID(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true},
		{"AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true},
		{"{aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee}", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true},
		{"urn:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true},
		{"aaaaaaaabbbb4ccc8dddeeeeeeeeeeee", "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", true},
		{"00000000-0000-0000-0000-000000000000", "00000000-0000-0000-0000-000000000000", true},
		{"xaaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee#", "", false},
		{"not-a-uuid", "", false},
		{"", "", false},
	}
	for _, tc := range cases {
		got, ok := CanonicalGroupUUID(tc.in)
		assert.Equal(t, tc.ok, ok, tc.in)
		assert.Equal(t, tc.want, got, tc.in)
	}
}

func TestValidateGroupUUID(t *testing.T) {
	assert.True(t, ValidateGroupUUID("aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"))
	assert.False(t, ValidateGroupUUID("AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"))
	assert.False(t, ValidateGroupUUID("{aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee}"))
	assert.False(t, ValidateGroupUUID("urn:uuid:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"))
	assert.False(t, ValidateGroupUUID("aaaaaaaabbbb4ccc8dddeeeeeeeeeeee"))
	assert.False(t, ValidateGroupUUID("not-a-uuid"))
	assert.False(t, ValidateGroupUUID(""))
}

func TestValidatePersistedTuple(t *testing.T) {
	const validGID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	assert.NoError(t, ValidatePersistedTuple("can_view", "group:"+validGID))
	assert.NoError(t, ValidatePersistedTuple("can_edit", "group:"+validGID))
	assert.NoError(t, ValidatePersistedTuple("member", "support/group:g-1"))
	assert.Error(t, ValidatePersistedTuple("member", "group:"+validGID))
	assert.Error(t, ValidatePersistedTuple("can_view", "group:g-1"))
	assert.Error(t, ValidatePersistedTuple("can_view", "group:AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"))
}
