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

func TestValidateGroupID(t *testing.T) {
	valid := []string{"g-eng", "01923abc-7def-7abc-8def-0123456789ab", "a"}
	for _, id := range valid {
		assert.True(t, ValidateGroupID(id), "expected %q to be valid", id)
	}

	invalid := []string{"", "*", "g#x", "g:x", "g x", "g\nx", "g\x00x"}
	for _, id := range invalid {
		assert.False(t, ValidateGroupID(id), "expected %q to be invalid", id)
	}

	// 251-byte ID exceeds the limit.
	long := make([]byte, 251)
	for i := range long {
		long[i] = 'a'
	}
	assert.False(t, ValidateGroupID(string(long)), "expected 251-byte id to be invalid")

	// 250-byte ID is the accepted boundary.
	boundary := make([]byte, 250)
	for i := range boundary {
		boundary[i] = 'a'
	}
	assert.True(t, ValidateGroupID(string(boundary)), "expected 250-byte id to be valid")
}
