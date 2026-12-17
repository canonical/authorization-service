// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"sort"

	"github.com/canonical/authorization-service/internal/model/rules"
)

// ruleSetsEqual compares rule content independent of rule and tuple order.
func ruleSetsEqual(a, b []rules.SeedRule) bool {
	na := normalizeRuleSet(a)
	nb := normalizeRuleSet(b)
	if len(na) != len(nb) {
		return false
	}
	for i := range na {
		if na[i].Method != nb[i].Method ||
			na[i].Match != nb[i].Match ||
			na[i].Priority != nb[i].Priority ||
			len(na[i].Tuples) != len(nb[i].Tuples) {
			return false
		}
		for j := range na[i].Tuples {
			if na[i].Tuples[j] != nb[i].Tuples[j] {
				return false
			}
		}
	}
	return true
}

func normalizeRuleSet(in []rules.SeedRule) []rules.SeedRule {
	out := make([]rules.SeedRule, len(in))
	copy(out, in)
	for i := range out {
		tuples := make([]rules.SeedTuple, len(out[i].Tuples))
		copy(tuples, out[i].Tuples)
		sort.Slice(tuples, func(a, b int) bool {
			if tuples[a].UserResourceType != tuples[b].UserResourceType {
				return tuples[a].UserResourceType < tuples[b].UserResourceType
			}
			if tuples[a].Permission != tuples[b].Permission {
				return tuples[a].Permission < tuples[b].Permission
			}
			if tuples[a].ObjectResourceType != tuples[b].ObjectResourceType {
				return tuples[a].ObjectResourceType < tuples[b].ObjectResourceType
			}
			return tuples[a].ObjectResourceId < tuples[b].ObjectResourceId
		})
		out[i].Tuples = tuples
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Method != out[j].Method {
			return out[i].Method < out[j].Method
		}
		if out[i].Match != out[j].Match {
			return out[i].Match < out[j].Match
		}
		return out[i].Priority < out[j].Priority
	})
	return out
}
