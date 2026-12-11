// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/authorization-service/internal/model/rules"
)

func validTuple() rules.SeedTuple {
	return rules.SeedTuple{
		UserResourceType:   "user",
		Permission:         "can_access",
		ObjectResourceType: "support/feature",
		ObjectResourceId:   "kb",
	}
}

func TestValidateSeedFile_CollectsPriorityAndOtherErrors(t *testing.T) {
	sf := rules.SeedFile{
		Version:  "1",
		Service:  "support",
		Revision: "1.0.0",
		Rules: []rules.SeedRule{
			{Method: "GET", Match: "/a", Priority: 40000, Tuples: []rules.SeedTuple{validTuple()}},
			{Method: "BREW", Match: "/b", Priority: 1, Tuples: []rules.SeedTuple{validTuple()}},
		},
	}

	err := ValidateSeedFile(sf)
	require.Error(t, err)
	var ve *ValidationErrors
	require.ErrorAs(t, err, &ve)
	assert.Len(t, ve.Errors, 2)
	assert.Contains(t, err.Error(), "priority 40000")
	assert.Contains(t, err.Error(), "invalid HTTP method")
}

func TestCrossValidateRulesWithTypeRelations_DoesNotDuplicateSyntaxChecks(t *testing.T) {
	typeRelations := map[string]map[string]struct{}{
		"user":            {},
		"support/feature": {"can_access": {}},
	}
	sf := rules.SeedFile{
		Version:  "1",
		Service:  "support",
		Revision: "1.0.0",
		Rules: []rules.SeedRule{
			{
				Method:   "GET",
				Match:    "/bad path",
				Priority: 1,
				Tuples: []rules.SeedTuple{
					{UserResourceType: "user", Permission: "missing", ObjectResourceType: "support/feature", ObjectResourceId: "kb"},
				},
			},
		},
	}

	validateErr := ValidateSeedFile(sf)
	require.Error(t, validateErr)
	crossErr := CrossValidateRulesWithTypeRelations(typeRelations, []rules.SeedFile{sf})
	require.Error(t, crossErr)

	var validateVE, crossVE *ValidationErrors
	require.ErrorAs(t, validateErr, &validateVE)
	require.ErrorAs(t, crossErr, &crossVE)
	assert.Len(t, validateVE.Errors, 1)
	assert.Len(t, crossVE.Errors, 1)
	assert.Contains(t, crossVE.Errors[0].Error(), "permission")
}
