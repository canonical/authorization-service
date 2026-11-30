// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import "testing"

func TestCountSegments(t *testing.T) {
	tests := []struct {
		name     string
		path     string
		expected int
	}{
		{"empty", "", 0},
		{"root", "/", 0},
		{"multiple slashes only", "///", 0},
		{"single segment with leading slash", "/users", 1},
		{"single segment without leading slash", "users", 1},
		{"typical path", "/api/v1/groups/123", 4},
		{"trailing slash", "/api/v1/", 2},
		{"leading and trailing repeated slashes", "//api///v1//", 2},
		{"no leading slash", "api/v1", 2},
		{"unicode segments", "/api/v1/группы/用户", 4},
		{"literal percent-encoded slash %2F stays in one segment", "/api/v1/groups/a%2Fb", 4},
		{"deeply nested", "/a/b/c/d/e/f", 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CountSegments(tt.path); got != tt.expected {
				t.Errorf("CountSegments(%q) = %d, want %d", tt.path, got, tt.expected)
			}
		})
	}
}
