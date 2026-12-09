// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"

	openfgav1 "github.com/openfga/api/proto/openfga/v1"
)

// AuthorizationModelReader loads the active authorization model by ID. The
// OpenFGA integration client satisfies this interface.
type AuthorizationModelReader interface {
	ReadAuthorizationModel(ctx context.Context, modelID string) (*openfgav1.AuthorizationModel, error)
}

// ModelInspector caches the parsed type/relation graph of the active
// authorization model for the process lifetime. It powers the assignable
// permission catalog, permission_type (can_grant and concentric relation)
// expansion, synchronous payload validation, and model-aware tenant_match
// detection for the worker.
type ModelInspector struct {
	// types maps object type name to its parsed relation metadata.
	types map[string]*typeInfo
	// impliedMu guards lazy implied-relation resolution.
	impliedMu sync.Mutex
}

type relationInfo struct {
	// stored is true when the relation has any directly related user type,
	// including group#member. Stored relations are the concrete relations a
	// concentric filter can match in SQL, regardless of subject kind.
	stored bool
	// userAssignable is true when the relation accepts a direct [user] subject.
	userAssignable bool
	// roleAssignable is true when the relation accepts a [role#assignee] subject.
	roleAssignable bool
	// assignable is true when either subject kind can be stored directly. It is
	// used for the catalog and payload validation, where the subject kind is
	// irrelevant.
	assignable bool
	// rewrite is the relation's userset rewrite tree, if any.
	rewrite *openfgav1.Userset
	// implied caches the lazily resolved stored relations for this relation.
	// impliedMu on ModelInspector guards these fields.
	implied         []string
	impliedErr      error
	impliedResolved bool
}

type typeInfo struct {
	relations   map[string]*relationInfo
	hasCanGrant bool
}

// NewModelInspector builds a ModelInspector from a compiled authorization model.
// It records direct relation metadata only; implied concentric relations are
// resolved lazily so unsupported rewrites on unrelated relations do not prevent
// the management API from starting.
func NewModelInspector(model *openfgav1.AuthorizationModel) (*ModelInspector, error) {
	if model == nil {
		return nil, fmt.Errorf("authorization model cannot be nil")
	}

	insp := &ModelInspector{
		types: make(map[string]*typeInfo, len(model.GetTypeDefinitions())),
	}

	for _, td := range model.GetTypeDefinitions() {
		ti := &typeInfo{relations: make(map[string]*relationInfo, len(td.GetRelations()))}
		insp.types[td.GetType()] = ti

		meta := td.GetMetadata().GetRelations()
		for relName, rewrite := range td.GetRelations() {
			ri := &relationInfo{rewrite: rewrite}
			if rm, ok := meta[relName]; ok {
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
					ri.stored = true
					t := drut.GetType()
					usersetRel := drut.GetRelation()
					if t == "user" && usersetRel == "" {
						ri.userAssignable = true
					}
					if t == "role" && usersetRel == "assignee" {
						ri.roleAssignable = true
					}
				}
			}
			ri.assignable = ri.userAssignable || ri.roleAssignable
			ti.relations[relName] = ri
		}
		_, ti.hasCanGrant = ti.relations["can_grant"]
	}

	return insp, nil
}

// NewModelInspectorFromReader loads the authorization model by ID and builds
// the inspector from it.
func NewModelInspectorFromReader(ctx context.Context, reader AuthorizationModelReader, modelID string) (*ModelInspector, error) {
	model, err := reader.ReadAuthorizationModel(ctx, modelID)
	if err != nil {
		return nil, fmt.Errorf("failed to read authorization model %q: %w", modelID, err)
	}
	return NewModelInspector(model)
}

// AssignableCatalog returns the assignable resource types and permission types
// defined in the model, excluding computed-only relations such as can_grant
// and types that do not define can_grant (which cannot be granted through the
// management API). When resourceType is non-empty it filters to that type.
func (m *ModelInspector) AssignableCatalog(resourceType string) map[string][]string {
	out := make(map[string][]string)
	for typeName, ti := range m.types {
		if resourceType != "" && typeName != resourceType {
			continue
		}
		if !ti.hasCanGrant {
			continue
		}
		var perms []string
		for relName, ri := range ti.relations {
			if ri.assignable {
				perms = append(perms, relName)
			}
		}
		if len(perms) > 0 {
			sort.Strings(perms)
			out[typeName] = perms
		}
	}
	return out
}

// ExpandPermissionType resolves a permission_type filter into the concrete
// stored relations to match in SQL. When exact is true, it returns the literal
// permission type only. When exact is false, it expands can_grant and other
// computed relations across concentric implied relations.
func (m *ModelInspector) ExpandPermissionType(resourceType, permissionType string, exact bool) ([]string, error) {
	if exact {
		return []string{permissionType}, nil
	}
	ti, ok := m.types[resourceType]
	if !ok {
		return nil, fmt.Errorf("unknown resource_type %q", resourceType)
	}
	if _, ok := ti.relations[permissionType]; !ok {
		return nil, fmt.Errorf("unknown permission_type %q on resource_type %q", permissionType, resourceType)
	}
	implied, err := m.resolveImplied(resourceType, permissionType)
	if err != nil {
		return nil, err
	}
	if len(implied) == 0 {
		return []string{permissionType}, nil
	}
	return implied, nil
}

// ExpandPermissionTypeAll resolves a permission_type filter across every
// resource type that defines it. It returns the sorted, deduplicated concrete
// stored relations. It returns an error when no resource type defines the
// permission type or when a matching relation uses an unsupported rewrite.
func (m *ModelInspector) ExpandPermissionTypeAll(permissionType string) ([]string, error) {
	var out []string
	found := false
	for typeName, ti := range m.types {
		if _, ok := ti.relations[permissionType]; !ok {
			continue
		}
		found = true
		implied, err := m.resolveImplied(typeName, permissionType)
		if err != nil {
			return nil, err
		}
		if len(implied) == 0 {
			out = append(out, permissionType)
			continue
		}
		out = append(out, implied...)
	}
	if !found {
		return nil, fmt.Errorf("unknown permission_type %q", permissionType)
	}
	return dedupeSorted(out), nil
}

// IsAssignable reports whether (resourceType, permissionType) can be granted
// to the given subject kind ("user" or "role"). With no subject kind it reports
// whether either kind is directly assignable. Unknown types/relations and
// types without a can_grant relation return false.
func (m *ModelInspector) IsAssignable(resourceType, permissionType string, subjectKind ...string) bool {
	ti, ok := m.types[resourceType]
	if !ok || !ti.hasCanGrant {
		return false
	}
	ri, ok := ti.relations[permissionType]
	if !ok {
		return false
	}
	if len(subjectKind) == 0 {
		return ri.assignable
	}
	switch subjectKind[0] {
	case "user":
		return ri.userAssignable
	case "role":
		return ri.roleAssignable
	default:
		return false
	}
}

// resolveImplied returns the concrete stored relations reachable from relName
// through same-object union and computedUserset rewrites. A stored relation
// resolves to itself. Results are computed lazily on first use and cached, so an
// unsupported rewrite only fails the relation that needs it.
func (m *ModelInspector) resolveImplied(typeName, relName string) ([]string, error) {
	ti, ok := m.types[typeName]
	if !ok {
		return nil, fmt.Errorf("unknown type %q", typeName)
	}
	ri, ok := ti.relations[relName]
	if !ok {
		return nil, fmt.Errorf("unknown relation %q on type %q", relName, typeName)
	}

	m.impliedMu.Lock()
	defer m.impliedMu.Unlock()

	if ri.impliedResolved {
		return slices.Clone(ri.implied), ri.impliedErr
	}
	implied, err := m.computeImplied(typeName, relName, make(map[string]bool))
	ri.implied = implied
	ri.impliedErr = err
	ri.impliedResolved = true
	return slices.Clone(implied), err
}

// computeImplied walks same-object union and computedUserset chains from
// relName and returns the concrete stored relations it reaches. The seen set is
// scoped to one top-level resolution so cached results never depend on the
// relation that triggered the walk.
func (m *ModelInspector) computeImplied(typeName, relName string, seen map[string]bool) ([]string, error) {
	ti, ok := m.types[typeName]
	if !ok {
		return nil, fmt.Errorf("unknown type %q", typeName)
	}
	ri, ok := ti.relations[relName]
	if !ok {
		return nil, fmt.Errorf("unknown relation %q on type %q", relName, typeName)
	}
	if seen[relName] {
		return nil, nil
	}
	seen[relName] = true

	var out []string
	if ri.stored {
		out = append(out, relName)
	}

	if ri.rewrite == nil {
		if !ri.stored {
			return nil, fmt.Errorf("relation %q on type %q has no userset rewrite", relName, typeName)
		}
		return dedupeSorted(out), nil
	}

	if err := m.collectConcentric(typeName, ri.rewrite, seen, &out); err != nil {
		return nil, err
	}
	return dedupeSorted(out), nil
}

// collectConcentric walks a userset rewrite tree and accumulates reachable
// stored relations. It returns an error on tupleToUserset ("from parent"),
// intersection, and difference references, which cannot be represented as a
// direct-relation filter.
func (m *ModelInspector) collectConcentric(typeName string, us *openfgav1.Userset, seen map[string]bool, out *[]string) error {
	switch v := us.GetUserset().(type) {
	case *openfgav1.Userset_This:
		return nil
	case *openfgav1.Userset_ComputedUserset:
		ref := v.ComputedUserset.GetRelation()
		if ref == "" {
			return fmt.Errorf("computed userset on type %q has empty relation reference", typeName)
		}
		sub, err := m.computeImplied(typeName, ref, seen)
		if err != nil {
			return err
		}
		*out = append(*out, sub...)
		return nil
	case *openfgav1.Userset_Union:
		for _, child := range v.Union.GetChild() {
			if err := m.collectConcentric(typeName, child, seen, out); err != nil {
				return err
			}
		}
		return nil
	case *openfgav1.Userset_Intersection:
		return fmt.Errorf("intersection rewrite on type %q is not supported for managed filter expansion", typeName)
	case *openfgav1.Userset_Difference:
		return fmt.Errorf("difference rewrite on type %q is not supported for managed filter expansion", typeName)
	case *openfgav1.Userset_TupleToUserset:
		return fmt.Errorf("tupleToUserset (from parent) relation on type %q is not supported by ModelInspector in Phase 1", typeName)
	default:
		return nil
	}
}

// dedupeSorted removes duplicates and returns a sorted slice.
func dedupeSorted(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}
