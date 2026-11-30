// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSubject(t *testing.T) {
	strPtr := func(s string) *string { return &s }

	tests := []struct {
		name         string
		subject      string
		wantBase     string
		wantRelation *string
	}{
		{
			name:         "simple subject without relation",
			subject:      "user:alice",
			wantBase:     "user:alice",
			wantRelation: nil,
		},
		{
			name:         "userset subject with relation",
			subject:      "group:eng#member",
			wantBase:     "group:eng",
			wantRelation: strPtr("member"),
		},
		{
			name:         "subject with explicit empty relation",
			subject:      "group:eng#",
			wantBase:     "group:eng",
			wantRelation: strPtr(""),
		},
		{
			name:         "subject with repeated delimiter splits on first hash",
			subject:      "group:eng#member#extra",
			wantBase:     "group:eng",
			wantRelation: strPtr("member#extra"),
		},
		{
			name:         "only hash delimiter",
			subject:      "#",
			wantBase:     "",
			wantRelation: strPtr(""),
		},
		{
			name:         "empty input",
			subject:      "",
			wantBase:     "",
			wantRelation: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotBase, gotRel := ParseSubject(tt.subject)
			assert.Equal(t, tt.wantBase, gotBase)
			if tt.wantRelation == nil {
				assert.Nil(t, gotRel)
			} else {
				require.NotNil(t, gotRel)
				assert.Equal(t, *tt.wantRelation, *gotRel)
			}
		})
	}
}
