// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"fmt"
	"strings"

	"github.com/canonical/authorization-service/internal/model/rules"
)

// MaxOverlapWarnings caps the number of individual advisory overlap warnings
// returned by DetectPathOverlaps so wildcard-heavy rule sets cannot trigger
// unbounded allocations or response sizes.
const MaxOverlapWarnings = 50

// DetectPathOverlaps returns advisory warnings for incoming rules that may
// overlap active rules owned by other services. It never returns an error and
// never blocks the write.
func DetectPathOverlaps(incoming []rules.SeedRule, active []rules.RuleMetadata) []string {
	var warnings []string
	omitted := 0
	for i, rule := range incoming {
		compiled, err := CompileMatch(rule.Match)
		if err != nil {
			continue
		}
		for _, other := range active {
			if rule.Method != other.Method {
				continue
			}
			if rule.Match == other.Match {
				if len(warnings) < MaxOverlapWarnings {
					warnings = append(warnings, fmt.Sprintf(
						"path collision: rule %d (%s %s) collides with %s rule %d (%s %s)",
						i, rule.Method, rule.Match, other.ServiceSlug, other.RuleIndex, other.Method, other.Match,
					))
				} else {
					omitted++
				}
				continue
			}
			if pathsMayOverlap(rule.Match, compiled, other) {
				if len(warnings) < MaxOverlapWarnings {
					warnings = append(warnings, fmt.Sprintf(
						"potential path overlap: rule %d (%s %s) may overlap %s rule %d (%s %s)",
						i, rule.Method, rule.Match, other.ServiceSlug, other.RuleIndex, other.Method, other.Match,
					))
				} else {
					omitted++
				}
			}
		}
	}
	if omitted > 0 {
		warnings = append(warnings, fmt.Sprintf("overlap warnings truncated: %d additional overlap(s) omitted", omitted))
	}
	return warnings
}

func pathsMayOverlap(match string, compiled CompiledPath, other rules.RuleMetadata) bool {
	if !pathPrefixOverlap(compiled.StaticPrefix, other.StaticPrefix) {
		return false
	}

	incomingWildcard := strings.Contains(match, "**")
	otherWildcard := strings.Contains(other.Match, "**")

	switch {
	case incomingWildcard && otherWildcard:
		return true
	case incomingWildcard:
		return staticSegmentCount(compiled.StaticPrefix) <= other.SegmentCount
	case otherWildcard:
		return staticSegmentCount(other.StaticPrefix) <= compiled.SegmentCount
	default:
		return compiled.SegmentCount == other.SegmentCount
	}
}

func staticSegmentCount(staticPrefix string) int {
	return len(strings.FieldsFunc(staticPrefix, func(r rune) bool { return r == '/' }))
}

func pathPrefixOverlap(a, b string) bool {
	if a == b {
		return true
	}
	short, long := a, b
	if len(short) > len(long) {
		short, long = long, short
	}
	if short == "" || !strings.HasPrefix(long, short) {
		return false
	}
	if strings.HasSuffix(short, "/") {
		return true
	}
	return len(long) > len(short) && long[len(short)] == '/'
}
