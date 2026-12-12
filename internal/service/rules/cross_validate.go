// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/canonical/authorization-service/internal/model/rules"
)

// CrossValidateRulesWithTypeRelations verifies that every tuple in seedFiles references
// types and relations defined in typeRelations. For 3-segment multitenant types
// (<tenant>/<serviceSlug>/<type>), it checks an exact match first and falls back to
// <serviceSlug>/<type>.
//
// Syntax, priority, and namespace checks belong to ValidateSeedFile. This
// function only checks the live model so callers can combine both validators
// without duplicate violations.
func CrossValidateRulesWithTypeRelations(typeRelations map[string]map[string]struct{}, seedFiles []rules.SeedFile) error {
	if typeRelations == nil {
		return fmt.Errorf("type relations map cannot be nil")
	}

	resolveType := func(resourceType string) (string, bool) {
		if _, ok := typeRelations[resourceType]; ok {
			return resourceType, true
		}
		if parts := strings.Split(resourceType, "/"); len(parts) == 3 &&
			parts[0] != "" && parts[1] != "" && parts[2] != "" &&
			!strings.ContainsFunc(parts[0], func(r rune) bool { return unicode.IsSpace(r) || r == ':' || r == '#' }) {
			fallback := parts[1] + "/" + parts[2]
			if _, ok := typeRelations[fallback]; ok {
				return fallback, true
			}
		}
		return "", false
	}

	var errs []error
	for _, sf := range seedFiles {
		for idx, r := range sf.Rules {
			for tIdx, t := range r.Tuples {
				if t.UserResourceType != "" {
					if _, ok := resolveType(t.UserResourceType); !ok {
						errs = append(errs, fmt.Errorf(
							"cross-check failed%s (service %q, rule %d %s %s, tuple %d): userResourceType %q is not defined in the OpenFGA model",
							filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.UserResourceType,
						))
					}
				}

				if t.ObjectResourceType != "" {
					resolvedObjType, ok := resolveType(t.ObjectResourceType)
					if !ok {
						errs = append(errs, fmt.Errorf(
							"cross-check failed%s (service %q, rule %d %s %s, tuple %d): objectResourceType %q is not defined in the OpenFGA model",
							filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.ObjectResourceType,
						))
					} else if t.Permission != "" {
						if _, relOK := typeRelations[resolvedObjType][t.Permission]; !relOK {
							errs = append(errs, fmt.Errorf(
								"cross-check failed%s (service %q, rule %d %s %s, tuple %d): permission %q is not defined on type %q in the OpenFGA model",
								filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.Permission, resolvedObjType,
							))
						}
					}
				}
			}
		}
	}

	if len(errs) > 0 {
		return &ValidationErrors{Errors: errs}
	}
	return nil
}

func filePathSuffix(filePath string) string {
	if filePath == "" {
		return ""
	}
	return " in " + filePath
}
