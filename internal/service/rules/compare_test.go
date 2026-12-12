// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/canonical/authorization-service/internal/model/rules"
)

func TestRuleSetsEqual(t *testing.T) {
	tupleA := rules.SeedTuple{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "a"}
	tupleB := rules.SeedTuple{UserResourceType: "user", Permission: "can_access", ObjectResourceType: "support/feature", ObjectResourceId: "b"}

	a := []rules.SeedRule{
		{Method: "GET", Match: "/a", Priority: 100, Tuples: []rules.SeedTuple{tupleA, tupleB}},
		{Method: "POST", Match: "/b", Priority: 200, Tuples: []rules.SeedTuple{tupleA}},
	}
	b := []rules.SeedRule{
		{Method: "POST", Match: "/b", Priority: 200, Tuples: []rules.SeedTuple{tupleA}},
		{Method: "GET", Match: "/a", Priority: 100, Tuples: []rules.SeedTuple{tupleB, tupleA}},
	}

	assert.True(t, ruleSetsEqual(a, b))

	b[1].Tuples[0].ObjectResourceId = "changed"
	assert.False(t, ruleSetsEqual(a, b))
}
