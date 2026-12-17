// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"fmt"

	"github.com/canonical/authorization-service/internal/model/rules"
)

// ModelRelationRef represents one entry in OpenFGA's DirectlyRelatedUserTypes.
type ModelRelationRef struct {
	Type     string
	Relation string
}

// ModelUserset represents an OpenFGA relation rewrite expression.
type ModelUserset struct {
	Direct           bool
	ComputedRelation string
	TupleToUserset   *ModelTupleToUserset
	Union            []*ModelUserset
	Intersection     []*ModelUserset
	Difference       *ModelDifference
}

// ModelTupleToUserset represents a `<computed> from <tupleset>` expression.
type ModelTupleToUserset struct {
	TuplesetRelation string
	ComputedRelation string
}

// ModelDifference represents a `base but not subtract` expression.
type ModelDifference struct {
	Base     *ModelUserset
	Subtract *ModelUserset
}

// ModelRelationDef holds a relation's rewrite expression and direct user-type metadata.
type ModelRelationDef struct {
	Userset     *ModelUserset
	DirectTypes []ModelRelationRef
}

// ModelTypeDef holds all relation definitions for one OpenFGA type.
type ModelTypeDef struct {
	Type      string
	Relations map[string]ModelRelationDef
}

type typeRelKey struct {
	typ string
	rel string
}

// BuildModelValidationMaps derives typeRelations and transitive allowedSubjects
// from a model's type definitions and relation rewrite trees. Both offline
// model validation and live gRPC ingestion share this helper so subject-type
// checks stay identical across both paths.
func BuildModelValidationMaps(typeDefs []ModelTypeDef) (map[string]map[string]struct{}, map[string]map[string]map[string]struct{}) {
	typeRelations := make(map[string]map[string]struct{}, len(typeDefs))
	model := make(map[string]map[string]ModelRelationDef, len(typeDefs))
	for _, td := range typeDefs {
		rels := make(map[string]struct{}, len(td.Relations))
		for relName := range td.Relations {
			rels[relName] = struct{}{}
		}
		typeRelations[td.Type] = rels
		model[td.Type] = td.Relations
	}

	allowedSubjects := make(map[string]map[string]map[string]struct{}, len(typeDefs))
	for _, td := range typeDefs {
		typeAllowed := make(map[string]map[string]struct{}, len(td.Relations))
		for relName := range td.Relations {
			if allowed, known := resolveAllowedSubjects(model, td.Type, relName, make(map[typeRelKey]bool)); known {
				typeAllowed[relName] = allowed
			}
		}
		allowedSubjects[td.Type] = typeAllowed
	}

	return typeRelations, allowedSubjects
}

func resolveAllowedSubjects(
	model map[string]map[string]ModelRelationDef,
	typeName, relName string,
	visiting map[typeRelKey]bool,
) (map[string]struct{}, bool) {
	rels, ok := model[typeName]
	if !ok {
		return nil, false
	}
	relDef, ok := rels[relName]
	if !ok {
		return nil, false
	}

	key := typeRelKey{typ: typeName, rel: relName}
	if visiting[key] {
		return nil, true
	}
	visiting[key] = true
	defer delete(visiting, key)

	if relDef.Userset == nil {
		// Synthetic test stubs sometimes populate DirectTypes without a rewrite tree.
		if len(relDef.DirectTypes) == 0 {
			return nil, false
		}
		return resolveDirectTypes(model, relDef.DirectTypes, visiting)
	}

	return evalUserset(model, typeName, relDef.DirectTypes, relDef.Userset, visiting)
}

func resolveDirectTypes(
	model map[string]map[string]ModelRelationDef,
	directTypes []ModelRelationRef,
	visiting map[typeRelKey]bool,
) (map[string]struct{}, bool) {
	if len(directTypes) == 0 {
		return nil, false
	}
	allowed := make(map[string]struct{}, len(directTypes))
	for _, ref := range directTypes {
		if ref.Relation == "" {
			allowed[ref.Type] = struct{}{}
			continue
		}
		sub, known := resolveAllowedSubjects(model, ref.Type, ref.Relation, visiting)
		if !known {
			return nil, false
		}
		for s := range sub {
			allowed[s] = struct{}{}
		}
	}
	return allowed, true
}

func evalUserset(
	model map[string]map[string]ModelRelationDef,
	typeName string,
	directTypes []ModelRelationRef,
	u *ModelUserset,
	visiting map[typeRelKey]bool,
) (map[string]struct{}, bool) {
	if u == nil {
		return nil, false
	}
	switch {
	case u.Direct:
		return resolveDirectTypes(model, directTypes, visiting)
	case u.ComputedRelation != "":
		return resolveAllowedSubjects(model, typeName, u.ComputedRelation, visiting)
	case u.TupleToUserset != nil:
		rels, ok := model[typeName]
		if !ok {
			return nil, false
		}
		tuplesetDef, ok := rels[u.TupleToUserset.TuplesetRelation]
		if !ok || len(tuplesetDef.DirectTypes) == 0 {
			return nil, false
		}
		allowed := make(map[string]struct{})
		for _, ref := range tuplesetDef.DirectTypes {
			if ref.Relation != "" {
				continue
			}
			sub, known := resolveAllowedSubjects(model, ref.Type, u.TupleToUserset.ComputedRelation, visiting)
			if !known {
				return nil, false
			}
			for s := range sub {
				allowed[s] = struct{}{}
			}
		}
		return allowed, true
	case len(u.Union) > 0:
		allowed := make(map[string]struct{})
		for _, child := range u.Union {
			sub, known := evalUserset(model, typeName, directTypes, child, visiting)
			if !known {
				return nil, false
			}
			for s := range sub {
				allowed[s] = struct{}{}
			}
		}
		return allowed, true
	case len(u.Intersection) > 0:
		var intersection map[string]struct{}
		for i, child := range u.Intersection {
			sub, known := evalUserset(model, typeName, directTypes, child, visiting)
			if !known {
				return nil, false
			}
			if i == 0 {
				intersection = make(map[string]struct{}, len(sub))
				for s := range sub {
					intersection[s] = struct{}{}
				}
				continue
			}
			for s := range intersection {
				if _, ok := sub[s]; !ok {
					delete(intersection, s)
				}
			}
		}
		return intersection, true
	case u.Difference != nil && u.Difference.Base != nil:
		return evalUserset(model, typeName, directTypes, u.Difference.Base, visiting)
	default:
		return nil, false
	}
}

// CrossValidateRulesWithTypeRelations verifies that every tuple in seedFiles references
// types and relations defined in typeRelations, and when allowedSubjects metadata is
// provided for an (objectResourceType, permission) pair, verifies that userResourceType
// is an allowed subject type for that relation in the OpenFGA model.
//
// Resource types must match an OpenFGA model type directly (<type> or <serviceSlug>/<type>);
// legacy 3-segment multitenant types (<tenant>/<serviceSlug>/<type>) are rejected.
//
// Syntax, priority, and namespace checks belong to ValidateSeedFile. This
// function only checks the live model so callers can combine both validators
// without duplicate violations.
func CrossValidateRulesWithTypeRelations(
	typeRelations map[string]map[string]struct{},
	allowedSubjects map[string]map[string]map[string]struct{},
	seedFiles []rules.SeedFile,
) error {
	if typeRelations == nil {
		return fmt.Errorf("type relations map cannot be nil")
	}

	var errs []error
	for _, sf := range seedFiles {
		for idx, r := range sf.Rules {
			for tIdx, t := range r.Tuples {
				userTypeOK := false
				if t.UserResourceType != "" {
					if _, ok := typeRelations[t.UserResourceType]; !ok {
						errs = append(errs, fmt.Errorf(
							"cross-check failed%s (service %q, rule %d %s %s, tuple %d): userResourceType %q is not defined in the OpenFGA model",
							filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.UserResourceType,
						))
					} else {
						userTypeOK = true
					}
				}

				if t.ObjectResourceType != "" {
					if _, ok := typeRelations[t.ObjectResourceType]; !ok {
						errs = append(errs, fmt.Errorf(
							"cross-check failed%s (service %q, rule %d %s %s, tuple %d): objectResourceType %q is not defined in the OpenFGA model",
							filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.ObjectResourceType,
						))
					} else if t.Permission != "" {
						if _, relOK := typeRelations[t.ObjectResourceType][t.Permission]; !relOK {
							errs = append(errs, fmt.Errorf(
								"cross-check failed%s (service %q, rule %d %s %s, tuple %d): permission %q is not defined on type %q in the OpenFGA model",
								filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.Permission, t.ObjectResourceType,
							))
						} else if userTypeOK && allowedSubjects != nil {
							if allowed, hasMeta := allowedSubjects[t.ObjectResourceType][t.Permission]; hasMeta {
								if _, subjectOK := allowed[t.UserResourceType]; !subjectOK {
									errs = append(errs, fmt.Errorf(
										"cross-check failed%s (service %q, rule %d %s %s, tuple %d): userResourceType %q is not an allowed subject type for permission %q on type %q in the OpenFGA model",
										filePathSuffix(sf.FilePath), sf.Service, idx, r.Method, r.Match, tIdx, t.UserResourceType, t.Permission, t.ObjectResourceType,
									))
								}
							}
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
