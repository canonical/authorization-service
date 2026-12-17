// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

func TestDetectPathOverlaps(t *testing.T) {
	tests := []struct {
		name     string
		incoming rules.SeedRule
		active   []rules.RuleMetadata
		want     string
	}{
		{
			name:     "exact collision",
			incoming: rules.SeedRule{Method: "GET", Match: "/api/v1/policies"},
			active: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/api/v1/policies", StaticPrefix: "/api/v1/policies", SegmentCount: 3},
			},
			want: "path collision",
		},
		{
			name:     "template overlap",
			incoming: rules.SeedRule{Method: "GET", Match: "/api/v1/groups/{id}"},
			active: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/api/v1/groups/special", StaticPrefix: "/api/v1/groups/special", SegmentCount: 4},
			},
			want: "potential path overlap",
		},
		{
			name:     "wildcard overlap",
			incoming: rules.SeedRule{Method: "GET", Match: "/api/v1/admin/**"},
			active: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/api/v1/admin/reports", StaticPrefix: "/api/v1/admin/reports", SegmentCount: 4},
			},
			want: "potential path overlap",
		},
		{
			name:     "different methods",
			incoming: rules.SeedRule{Method: "POST", Match: "/api/v1/policies"},
			active: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/api/v1/policies", StaticPrefix: "/api/v1/policies", SegmentCount: 3},
			},
		},
		{
			name:     "no overlap",
			incoming: rules.SeedRule{Method: "GET", Match: "/support/tickets/{id}"},
			active: []rules.RuleMetadata{
				{ServiceSlug: "hook-service", Method: "GET", Match: "/api/v1/policies", StaticPrefix: "/api/v1/policies", SegmentCount: 3},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			warnings := DetectPathOverlaps([]rules.SeedRule{tc.incoming}, tc.active)
			if tc.want == "" {
				assert.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			assert.Contains(t, warnings[0], tc.want)
			assert.Contains(t, warnings[0], "hook-service")
		})
	}
}

func TestDetectPathOverlaps_TruncatesAtMaxWarnings(t *testing.T) {
	incoming := []rules.SeedRule{{Method: "GET", Match: "/{p1}/**"}}
	active := make([]rules.RuleMetadata, MaxOverlapWarnings+7)
	for i := range active {
		active[i] = rules.RuleMetadata{
			ServiceSlug:  "hook-service",
			RuleIndex:    i,
			Method:       "GET",
			Match:        "/api/v1/item",
			StaticPrefix: "/api/v1/item",
			SegmentCount: 3,
		}
	}

	warnings := DetectPathOverlaps(incoming, active)
	require.Len(t, warnings, MaxOverlapWarnings+1)
	assert.Equal(t, "overlap warnings truncated: 7 additional overlap(s) omitted", warnings[MaxOverlapWarnings])
}
