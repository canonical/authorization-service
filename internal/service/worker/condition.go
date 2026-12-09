// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"fmt"
	"io/fs"
	"path"
	"strings"
	"sync"
	"unicode"

	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	"github.com/openfga/language/pkg/go/transformer"

	"github.com/canonical/authorization-service/authz/model"
)

const tenantMatchConditionName = "tenant_match"

// ConditionRequirement describes whether a write tuple for a given
// (objectType, relation, subjectType, subjectRelation) must, may, or must not
// carry the tenant_match condition according to the OpenFGA model.
type ConditionRequirement uint8

const (
	// ConditionUnknown indicates the (objectType, relation, subject) entry is
	// not present in the compiled model (for example synthetic unit-test types).
	ConditionUnknown ConditionRequirement = iota
	// ConditionRequired indicates the model restricts this relation/subject to
	// conditioned tuples (e.g. role.assignee: [user with tenant_match]).
	ConditionRequired
	// ConditionDisallowed indicates the model restricts this relation/subject to
	// unconditioned tuples (e.g. group.member: [user]).
	ConditionDisallowed
	// ConditionOptional indicates the model permits both conditioned and
	// unconditioned tuples for this relation/subject.
	ConditionOptional
)

type restrictionKey struct {
	objType      string
	relation     string
	subjType     string
	subjRel      string
	subjWildcard bool
}

type restrictionFlags struct {
	conditioned   bool
	unconditioned bool
}

// ConditionPolicy resolves per-tuple tenant_match condition requirements from a
// compiled OpenFGA authorization model.
type ConditionPolicy struct {
	knownTypes map[string]struct{}
	rules      map[restrictionKey]ConditionRequirement
}

var embeddedConditionPolicyOnce = sync.OnceValues(func() (*ConditionPolicy, error) {
	return NewConditionPolicyFromFS(model.ModelFS)
})

// EmbeddedConditionPolicy returns the cached ConditionPolicy compiled from the
// embedded authorization model (authz/model.ModelFS).
func EmbeddedConditionPolicy() (*ConditionPolicy, error) {
	return embeddedConditionPolicyOnce()
}

// NewConditionPolicyFromFS compiles fga.mod and its module files from fsys into
// a ConditionPolicy.
func NewConditionPolicyFromFS(fsys fs.FS) (*ConditionPolicy, error) {
	modData, err := fs.ReadFile(fsys, "fga.mod")
	if err != nil {
		return nil, fmt.Errorf("failed to read fga.mod: %w", err)
	}

	modFile, err := transformer.TransformModFile(string(modData))
	if err != nil {
		return nil, fmt.Errorf("failed to parse fga.mod: %w", err)
	}

	modules := make([]transformer.ModuleFile, 0, len(modFile.Contents.Value))
	for _, fileProp := range modFile.Contents.Value {
		relPath := path.Clean(strings.ReplaceAll(fileProp.Value, "\\", "/"))
		content, err := fs.ReadFile(fsys, relPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read module file %s: %w", relPath, err)
		}
		modules = append(modules, transformer.ModuleFile{
			Name:     relPath,
			Contents: string(content),
		})
	}

	authModel, err := transformer.TransformModuleFilesToModel(modules, modFile.Schema.Value)
	if err != nil {
		return nil, fmt.Errorf("failed to compile modular model: %w", err)
	}

	return NewConditionPolicyFromModel(authModel), nil
}

// NewConditionPolicyFromModel builds a ConditionPolicy from a compiled OpenFGA
// AuthorizationModel.
func NewConditionPolicyFromModel(authModel *openfgav1.AuthorizationModel) *ConditionPolicy {
	if authModel == nil {
		return &ConditionPolicy{}
	}

	typeDefs := authModel.GetTypeDefinitions()
	knownTypes := make(map[string]struct{}, len(typeDefs))
	flags := make(map[restrictionKey]restrictionFlags)

	for _, td := range typeDefs {
		objType := td.GetType()
		knownTypes[objType] = struct{}{}
		relsMeta := td.GetMetadata().GetRelations()
		for relName, relMeta := range relsMeta {
			for _, ref := range relMeta.GetDirectlyRelatedUserTypes() {
				k := restrictionKey{
					objType:      objType,
					relation:     relName,
					subjType:     ref.GetType(),
					subjRel:      ref.GetRelation(),
					subjWildcard: ref.GetWildcard() != nil,
				}
				f := flags[k]
				switch ref.GetCondition() {
				case tenantMatchConditionName:
					f.conditioned = true
				case "":
					f.unconditioned = true
				}
				flags[k] = f
			}
		}
	}

	rules := make(map[restrictionKey]ConditionRequirement, len(flags))
	for k, f := range flags {
		switch {
		case f.conditioned && f.unconditioned:
			rules[k] = ConditionOptional
		case f.conditioned:
			rules[k] = ConditionRequired
		case f.unconditioned:
			rules[k] = ConditionDisallowed
		}
	}

	return &ConditionPolicy{
		knownTypes: knownTypes,
		rules:      rules,
	}
}

// Requirement returns the tenant_match ConditionRequirement for writing
// (subject, relation, object).
func (p *ConditionPolicy) Requirement(subject, relation, object string) ConditionRequirement {
	if p == nil || len(p.rules) == 0 {
		return ConditionUnknown
	}

	baseSubj, subjRel, hasRel := strings.Cut(subject, "#")
	if hasRel && subjRel == "" {
		return ConditionUnknown
	}
	subjType, subjID, ok := strings.Cut(baseSubj, ":")
	if !ok || subjType == "" || subjID == "" {
		return ConditionUnknown
	}
	subjWildcard := !hasRel && subjID == "*"

	objType, objID, ok := strings.Cut(object, ":")
	if !ok || objType == "" || objID == "" {
		return ConditionUnknown
	}

	resolvedObjType, ok := p.resolveType(objType)
	if !ok {
		return ConditionUnknown
	}
	resolvedSubjType, ok := p.resolveType(subjType)
	if !ok {
		return ConditionUnknown
	}

	req, ok := p.rules[restrictionKey{
		objType:      resolvedObjType,
		relation:     relation,
		subjType:     resolvedSubjType,
		subjRel:      subjRel,
		subjWildcard: subjWildcard,
	}]
	if !ok {
		return ConditionUnknown
	}
	return req
}

func (p *ConditionPolicy) resolveType(resourceType string) (string, bool) {
	if _, ok := p.knownTypes[resourceType]; ok {
		return resourceType, true
	}
	if parts := strings.Split(resourceType, "/"); len(parts) == 3 &&
		parts[0] != "" && parts[1] != "" && parts[2] != "" &&
		!strings.ContainsFunc(parts[0], func(r rune) bool { return unicode.IsSpace(r) || r == ':' || r == '#' }) {
		fallback := parts[1] + "/" + parts[2]
		if _, ok := p.knownTypes[fallback]; ok {
			return fallback, true
		}
	}
	return "", false
}
