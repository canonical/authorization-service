// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
// permission catalog, concentric permission_type expansion, synchronous payload
// validation, and can_edit-baseline check planning.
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
	// implied caches the lazily resolved stored relations and reachable
	// relation names for this relation. impliedMu guards these fields.
	implied         []string
	reachable       map[string]bool
	impliedErr      error
	impliedResolved bool
}

type typeInfo struct {
	relations  map[string]*relationInfo
	hasCanEdit bool
	manageable bool
}

func isReservedCoreType(typeName string) bool {
	switch typeName {
	case "user", "service":
		return true
	default:
		return false
	}
}

// IsEphemeralRelation reports whether (typeName, relName) is a contextual-only
// relation that must never be persisted, granted, expanded, or surfaced in the
// permission catalog. Group membership (group#member) is derived from STS
// TokenClaims.groups and injected as contextual tuples at request time.
func IsEphemeralRelation(typeName, relName string) bool {
	return typeName == "group" && relName == "member"
}

// IsReservedMembershipRelation reports whether (typeName, relName) is a
// membership relation (group#member or role#assignee) that must never be
// surfaced in the permission catalog, expanded in permission filters, granted
// via /api/v1/*/permissions, or mapped in backfill rules.
func IsReservedMembershipRelation(typeName, relName string) bool {
	return IsEphemeralRelation(typeName, relName) || (typeName == "role" && relName == "assignee")
}

func isScopedGroupType(typeName string) bool {
	return strings.HasSuffix(typeName, "/group")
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
			if IsReservedMembershipRelation(td.GetType(), relName) {
				continue
			}
			ri := &relationInfo{rewrite: rewrite}
			if rm, ok := meta[relName]; ok {
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
					ri.stored = true
					t := drut.GetType()
					usersetRel := drut.GetRelation()
					if t == "user" && usersetRel == "" && drut.GetWildcard() == nil && drut.GetCondition() == "" {
						ri.userAssignable = true
					}
					if t == "role" && usersetRel == "assignee" && drut.GetWildcard() == nil && drut.GetCondition() == "" {
						ri.roleAssignable = true
					}
				}
			}
			ri.assignable = ri.userAssignable || ri.roleAssignable
			ti.relations[relName] = ri
		}
		_, ti.hasCanEdit = ti.relations["can_edit"]
		ti.manageable = !isReservedCoreType(td.GetType()) && (ti.hasCanEdit || isScopedGroupType(td.GetType()))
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
// defined in the model, excluding computed-only relations, reserved core
// primitives (user, role, service), ephemeral relations such as group#member,
// and non-*/group types that do not define can_edit. When resourceType is
// non-empty it filters to that type.
func (m *ModelInspector) AssignableCatalog(resourceType string) map[string][]string {
	out := make(map[string][]string)
	for typeName, ti := range m.types {
		if resourceType != "" && typeName != resourceType {
			continue
		}
		if !ti.manageable {
			continue
		}
		var perms []string
		for relName, ri := range ti.relations {
			if ri.assignable {
				perms = append(perms, relName)
			}
		}
		if len(perms) > 0 {
			slices.Sort(perms)
			out[typeName] = perms
		}
	}
	return out
}

// ExpandPermissionType resolves a permission_type filter into the concrete
// stored relations to match in SQL. When exact is true, it returns the literal
// permission type only. When exact is false, it expands concentric implied
// relations.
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

// ExpandPermissionTypeAll resolves a permission_type filter across manageable
// resource types that define it, returning per-type stored relations sorted by
// resource_type. It returns an error when no manageable resource type defines
// the permission type or when a matching relation uses an unsupported rewrite.
func (m *ModelInspector) ExpandPermissionTypeAll(permissionType string) ([]TypeRelations, error) {
	types := make([]string, 0, len(m.types))
	for typeName, ti := range m.types {
		if !ti.manageable {
			continue
		}
		if _, ok := ti.relations[permissionType]; !ok {
			continue
		}
		types = append(types, typeName)
	}
	if len(types) == 0 {
		return nil, fmt.Errorf("unknown permission_type %q", permissionType)
	}
	slices.Sort(types)

	out := make([]TypeRelations, 0, len(types))
	for _, typeName := range types {
		implied, err := m.resolveImplied(typeName, permissionType)
		if err != nil {
			return nil, err
		}
		if len(implied) == 0 {
			implied = []string{permissionType}
		}
		out = append(out, TypeRelations{
			ResourceType: typeName,
			Relations:    implied,
		})
	}
	return out, nil
}

// IsAssignable reports whether (resourceType, permissionType) can be granted
// to the given subject kind ("user" or "role"). With no subject kind it reports
// whether either kind is directly assignable. Unknown types/relations, reserved
// core types, and non-*/group types without can_edit return false.
func (m *ModelInspector) IsAssignable(resourceType, permissionType string, subjectKind ...string) bool {
	ti, ok := m.types[resourceType]
	if !ok || !ti.manageable {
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

// RequiredGrantChecks returns the OpenFGA relation checks a caller must pass on
// the target resource to grant or revoke permissionType.
//
// For types defining can_edit (the baseline directive):
//   - If permissionType concentrically implies can_edit (e.g. can_delete or a
//     higher-priority relation), checking permissionType alone satisfies both.
//   - If can_edit concentrically implies permissionType (e.g. can_edit or
//     can_view), checking can_edit alone enforces the baseline and covers it.
//   - Otherwise, both can_edit and permissionType are checked.
//
// For temporary */group types lacking can_edit, only permissionType is checked.
func (m *ModelInspector) RequiredGrantChecks(resourceType, permissionType string) ([]string, error) {
	ti, ok := m.types[resourceType]
	if !ok || !ti.manageable {
		return nil, fmt.Errorf("resource_type %q is not manageable", resourceType)
	}
	if _, ok := ti.relations[permissionType]; !ok {
		return nil, fmt.Errorf("unknown permission_type %q on resource_type %q", permissionType, resourceType)
	}
	if !ti.hasCanEdit {
		return []string{permissionType}, nil
	}
	if permissionType == "can_edit" {
		return []string{"can_edit"}, nil
	}

	m.impliedMu.Lock()
	defer m.impliedMu.Unlock()

	editRI, err := m.resolveRelationLocked(resourceType, "can_edit")
	if err == nil && editRI.reachable[permissionType] {
		// permissionType is above can_edit (permissionType => can_edit).
		return []string{permissionType}, nil
	}

	permRI, err := m.resolveRelationLocked(resourceType, permissionType)
	if err == nil && permRI.reachable["can_edit"] {
		// permissionType is at or below can_edit (can_edit => permissionType).
		return []string{"can_edit"}, nil
	}

	// Independent relation (or non-concentric rewrite): enforce both floor and ceiling.
	return []string{"can_edit", permissionType}, nil
}

// resolveImplied returns the concrete stored relations reachable from relName
// through same-object union and computedUserset rewrites. A stored relation
// resolves to itself. Results are computed lazily on first use and cached, so an
// unsupported rewrite only fails the relation that needs it.
func (m *ModelInspector) resolveImplied(typeName, relName string) ([]string, error) {
	m.impliedMu.Lock()
	defer m.impliedMu.Unlock()

	ri, err := m.resolveRelationLocked(typeName, relName)
	if err != nil {
		return nil, err
	}
	return slices.Clone(ri.implied), nil
}

func (m *ModelInspector) resolveRelationLocked(typeName, relName string) (*relationInfo, error) {
	ti, ok := m.types[typeName]
	if !ok {
		return nil, fmt.Errorf("unknown type %q", typeName)
	}
	ri, ok := ti.relations[relName]
	if !ok {
		return nil, fmt.Errorf("unknown relation %q on type %q", relName, typeName)
	}
	if !ri.impliedResolved {
		seen := make(map[string]bool)
		implied, err := m.computeImplied(typeName, relName, seen)
		ri.implied = implied
		ri.reachable = seen
		ri.impliedErr = err
		ri.impliedResolved = true
	}
	if ri.impliedErr != nil {
		return nil, ri.impliedErr
	}
	return ri, nil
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
		if IsReservedMembershipRelation(typeName, ref) {
			return nil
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
	slices.Sort(out)
	return out
}
