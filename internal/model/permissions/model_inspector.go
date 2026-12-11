// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"context"
	"fmt"
	"slices"
	"sort"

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
	model *openfgav1.AuthorizationModel
	// types maps object type name to its parsed relation metadata.
	types map[string]*typeInfo
}

type relationInfo struct {
	// userAssignable is true when the relation accepts a direct [user] subject.
	userAssignable bool
	// roleAssignable is true when the relation accepts a [role#assignee] subject.
	roleAssignable bool
	// assignable is true when either subject kind can be stored directly. It is
	// used for concentric expansion, where the subject kind is irrelevant.
	assignable bool
	// implied lists the concrete stored relations a computed relation expands
	// to through same-object concentric unions and computedUserset chains
	// (for example can_view -> [can_view can_edit can_delete]). For a stored
	// relation it contains only itself.
	implied []string
}

type typeInfo struct {
	relations   map[string]*relationInfo
	hasCanGrant bool
}

// NewModelInspector builds a ModelInspector from a compiled authorization model.
// It returns an error when a computed can_grant alias resolves to a
// non-concentric expression (such as tupleToUserset via "from parent"), which
// Phase 1 does not support.
func NewModelInspector(model *openfgav1.AuthorizationModel) (*ModelInspector, error) {
	if model == nil {
		return nil, fmt.Errorf("authorization model cannot be nil")
	}

	insp := &ModelInspector{
		model: model,
		types: make(map[string]*typeInfo, len(model.GetTypeDefinitions())),
	}

	for _, td := range model.GetTypeDefinitions() {
		ti := &typeInfo{relations: make(map[string]*relationInfo, len(td.GetRelations()))}
		insp.types[td.GetType()] = ti

		meta := td.GetMetadata().GetRelations()
		for relName := range td.GetRelations() {
			ri := &relationInfo{}
			if rm, ok := meta[relName]; ok {
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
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

	// Resolve implied concentric relations per type.
	for typeName, ti := range insp.types {
		for relName, ri := range ti.relations {
			implied, err := insp.resolveImplied(typeName, relName, map[string]bool{})
			if err != nil {
				return nil, fmt.Errorf("resolving implied relations for %s#%s: %w", typeName, relName, err)
			}
			ri.implied = implied
		}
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
	ri, ok := ti.relations[permissionType]
	if !ok {
		return nil, fmt.Errorf("unknown permission_type %q on resource_type %q", permissionType, resourceType)
	}
	if len(ri.implied) == 0 {
		return []string{permissionType}, nil
	}
	out := slices.Clone(ri.implied)
	sort.Strings(out)
	return out, nil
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

// resolveImplied walks same-object union and computedUserset chains from
// relName and returns the concrete stored (directly assignable) relations it
// reaches. A stored relation resolves to itself.
func (m *ModelInspector) resolveImplied(typeName, relName string, seen map[string]bool) ([]string, error) {
	ti, ok := m.types[typeName]
	if !ok {
		return nil, fmt.Errorf("unknown type %q", typeName)
	}
	if seen[relName] {
		return nil, nil
	}
	seen[relName] = true

	ri, ok := ti.relations[relName]
	if !ok {
		return nil, fmt.Errorf("unknown relation %q on type %q", relName, typeName)
	}

	// Always start with the relation itself when it is stored/assignable.
	var out []string
	if ri.assignable {
		out = append(out, relName)
	}

	// Follow the rewrite tree to surface any concentric union children (for
	// example can_view: [...] or can_edit where can_edit is itself stored).
	us := m.relationRewrite(typeName, relName)
	if us == nil {
		if !ri.assignable {
			return nil, fmt.Errorf("relation %q on type %q has no userset rewrite", relName, typeName)
		}
		return dedupeSorted(out), nil
	}

	if err := m.collectConcentric(typeName, us, seen, &out); err != nil {
		return nil, err
	}
	return dedupeSorted(out), nil
}

// collectConcentric walks a userset rewrite tree and accumulates reachable
// stored relations. It returns an error on tupleToUserset ("from parent")
// references, which Phase 1 cannot resolve into a same-object relation set.
func (m *ModelInspector) collectConcentric(typeName string, us *openfgav1.Userset, seen map[string]bool, out *[]string) error {
	switch v := us.GetUserset().(type) {
	case *openfgav1.Userset_This:
		return nil
	case *openfgav1.Userset_ComputedUserset:
		ref := v.ComputedUserset.GetRelation()
		if ref == "" {
			return fmt.Errorf("computed userset on type %q has empty relation reference", typeName)
		}
		sub, err := m.resolveImplied(typeName, ref, seen)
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
		for _, child := range v.Intersection.GetChild() {
			if err := m.collectConcentric(typeName, child, seen, out); err != nil {
				return err
			}
		}
		return nil
	case *openfgav1.Userset_Difference:
		if err := m.collectConcentric(typeName, v.Difference.GetBase(), seen, out); err != nil {
			return err
		}
		return m.collectConcentric(typeName, v.Difference.GetSubtract(), seen, out)
	case *openfgav1.Userset_TupleToUserset:
		return fmt.Errorf("tupleToUserset (from parent) relation on type %q is not supported by ModelInspector in Phase 1", typeName)
	default:
		return nil
	}
}

// relationRewrite returns the userset rewrite tree for (typeName, relName).
func (m *ModelInspector) relationRewrite(typeName, relName string) *openfgav1.Userset {
	for _, td := range m.model.GetTypeDefinitions() {
		if td.GetType() == typeName {
			return td.GetRelations()[relName]
		}
	}
	return nil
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
