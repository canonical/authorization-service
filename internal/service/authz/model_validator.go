// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"sort"
	"strings"

	openfgav1 "github.com/openfga/api/proto/openfga/v1"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/language/pkg/go/transformer"
	"google.golang.org/protobuf/encoding/protojson"

	modelrules "github.com/canonical/authorization-service/internal/model/rules"
	"github.com/canonical/authorization-service/internal/service/rules"
)

// CompileModularModelFromFS reads fga.mod from fsys, resolves its content files, and compiles
// them into both the protobuf AuthorizationModel and the OpenFGA SDK WriteAuthorizationModelRequest.
func CompileModularModelFromFS(fsys fs.FS) (*openfgav1.AuthorizationModel, *openfga.WriteAuthorizationModelRequest, error) {
	authModel, req, _, err := compileModularModelWithManifestFromFS(fsys)
	return authModel, req, err
}

func compileModularModelWithManifestFromFS(fsys fs.FS) (*openfgav1.AuthorizationModel, *openfga.WriteAuthorizationModelRequest, *transformer.ModFile, error) {
	modData, err := fs.ReadFile(fsys, "fga.mod")
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to read fga.mod: %w", err)
	}

	modFile, err := transformer.TransformModFile(string(modData))
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to parse fga.mod: %w", err)
	}

	schemaVersion := modFile.Schema.Value
	modules := make([]transformer.ModuleFile, 0, len(modFile.Contents.Value))

	for _, fileProp := range modFile.Contents.Value {
		relPath := path.Clean(strings.ReplaceAll(fileProp.Value, "\\", "/"))

		content, err := fs.ReadFile(fsys, relPath)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("failed to read module file %s: %w", relPath, err)
		}

		modules = append(modules, transformer.ModuleFile{
			Name:     relPath,
			Contents: string(content),
		})
	}

	parsedAuthModel, err := transformer.TransformModuleFilesToModel(modules, schemaVersion)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to compile modular files to model: %w", err)
	}

	protoBytes, err := protojson.Marshal(parsedAuthModel)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to marshal proto to JSON: %w", err)
	}

	var request openfga.WriteAuthorizationModelRequest
	if err := json.Unmarshal(protoBytes, &request); err != nil {
		return nil, nil, nil, fmt.Errorf("failed to unmarshal into SDK request: %w", err)
	}

	return parsedAuthModel, &request, modFile, nil
}

// FindOrphanFGAFiles scans core/ and services/ in fsys for *.fga files that are not listed in modFile.
func FindOrphanFGAFiles(fsys fs.FS, modFile *transformer.ModFile) ([]string, error) {
	if modFile == nil {
		return nil, fmt.Errorf("modFile cannot be nil")
	}
	declared := make(map[string]struct{}, len(modFile.Contents.Value))
	for _, fileProp := range modFile.Contents.Value {
		declared[path.Clean(strings.ReplaceAll(fileProp.Value, "\\", "/"))] = struct{}{}
	}

	var orphans []string
	for _, root := range []string{"core", "services"} {
		if _, err := fs.Stat(fsys, root); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("failed to stat %s: %w", root, err)
		}

		err := fs.WalkDir(fsys, root, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if !d.IsDir() && strings.HasSuffix(d.Name(), ".fga") {
				cleanPath := path.Clean(p)
				if _, ok := declared[cleanPath]; !ok {
					orphans = append(orphans, cleanPath)
				}
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("failed to walk %s for .fga files: %w", root, err)
		}
	}

	sort.Strings(orphans)
	return orphans, nil
}

// CrossValidateRulesWithModel verifies that every tuple in seedFiles references types and relations
// defined in authModel. It delegates to the same implementation used by gRPC
// ingestion so offline and live validation cannot drift.
func CrossValidateRulesWithModel(authModel *openfgav1.AuthorizationModel, seedFiles []modelrules.SeedFile) error {
	if authModel == nil {
		return fmt.Errorf("compiled authorization model cannot be nil")
	}

	modelDefs := make([]rules.ModelTypeDef, 0, len(authModel.GetTypeDefinitions()))
	roleAssigneeRelations := make(map[string]map[string]bool, len(authModel.GetTypeDefinitions()))
	for _, td := range authModel.GetTypeDefinitions() {
		relDefs := make(map[string]rules.ModelRelationDef, len(td.GetRelations()))
		roleAssignee := make(map[string]bool, len(td.GetRelations()))
		meta := td.GetMetadata().GetRelations()
		for relName, us := range td.GetRelations() {
			var directTypes []rules.ModelRelationRef
			acceptsRoleAssignee := false
			if rm, ok := meta[relName]; ok && len(rm.GetDirectlyRelatedUserTypes()) > 0 {
				directTypes = make([]rules.ModelRelationRef, 0, len(rm.GetDirectlyRelatedUserTypes()))
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
					directTypes = append(directTypes, rules.ModelRelationRef{
						Type:     drut.GetType(),
						Relation: drut.GetRelation(),
					})
					if drut.GetType() == "role" && drut.GetRelation() == "assignee" {
						acceptsRoleAssignee = true
					}
				}
			}
			relDefs[relName] = rules.ModelRelationDef{
				Userset:     protoUsersetToModelUserset(us),
				DirectTypes: directTypes,
			}
			roleAssignee[relName] = acceptsRoleAssignee
		}
		modelDefs = append(modelDefs, rules.ModelTypeDef{
			Type:      td.GetType(),
			Relations: relDefs,
		})
		roleAssigneeRelations[td.GetType()] = roleAssignee
	}

	typeRelations, allowedSubjects := rules.BuildModelValidationMaps(modelDefs)

	var errs []error
	for _, sf := range seedFiles {
		if err := rules.CrossValidateRulesWithTypeRelations(typeRelations, allowedSubjects, []modelrules.SeedFile{sf}); err != nil {
			var ve *rules.ValidationErrors
			if errors.As(err, &ve) {
				errs = append(errs, ve.Errors...)
			} else {
				errs = append(errs, err)
			}
		}

		for bIdx, b := range sf.Backfill {
			if b.ObjectResourceType == "" {
				continue
			}
			// Backfill writes tuples verbatim with b.ObjectResourceType, so it
			// must match an OpenFGA model type directly without 3-segment fallback.
			resolvedObjType := b.ObjectResourceType
			if _, ok := typeRelations[resolvedObjType]; !ok {
				errs = append(errs, fmt.Errorf(
					"cross-check failed in %s (service %q, backfill[%d]): objectResourceType %q is not defined in the OpenFGA model",
					sf.FilePath, sf.Service, bIdx, b.ObjectResourceType,
				))
				continue
			}

			roleTypeKeys := make([]string, 0, len(b.RoleTypes))
			for rt := range b.RoleTypes {
				roleTypeKeys = append(roleTypeKeys, rt)
			}
			sort.Strings(roleTypeKeys)

			for _, roleType := range roleTypeKeys {
				for _, rel := range b.RoleTypes[roleType] {
					if rel == "" {
						continue
					}
					acceptsRoleAssignee, relOK := roleAssigneeRelations[resolvedObjType][rel]
					if !relOK {
						errs = append(errs, fmt.Errorf(
							"cross-check failed in %s (service %q, backfill[%d], role_type %q): relation %q is not defined on type %q in the OpenFGA model",
							sf.FilePath, sf.Service, bIdx, roleType, rel, resolvedObjType,
						))
					} else if !acceptsRoleAssignee {
						errs = append(errs, fmt.Errorf(
							"cross-check failed in %s (service %q, backfill[%d], role_type %q): relation %q on type %q does not accept role#assignee in the OpenFGA model",
							sf.FilePath, sf.Service, bIdx, roleType, rel, resolvedObjType,
						))
					}
				}
			}
		}
	}

	if len(errs) > 0 {
		return &rules.ValidationErrors{Errors: errs}
	}
	return nil
}

// ValidateModelAndRulesFS runs the full offline validation pipeline on fsys:
//  1. Compiles fga.mod and referenced *.fga modules.
//  2. Detects orphan *.fga files under core/ and services/ not listed in fga.mod.
//  3. Loads and validates all services/*/rules.yaml files.
//  4. Cross-checks all rules.yaml tuples against the compiled OpenFGA model.
func ValidateModelAndRulesFS(fsys fs.FS, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	logger.Info("Compiling modular OpenFGA authorization model")
	authModel, _, modFile, err := compileModularModelWithManifestFromFS(fsys)
	if err != nil {
		return err
	}
	logger.Info("OpenFGA authorization model compiled successfully", "type_count", len(authModel.GetTypeDefinitions()))

	var allErrs []error

	orphans, err := FindOrphanFGAFiles(fsys, modFile)
	if err != nil {
		return err
	}
	for _, orphan := range orphans {
		logger.Error("Orphan .fga module not listed in fga.mod", "path", orphan)
		allErrs = append(allErrs, fmt.Errorf("orphan .fga module file %q is not listed in fga.mod", orphan))
	}

	var seedFiles []modelrules.SeedFile
	if _, statErr := fs.Stat(fsys, "services"); statErr == nil {
		seedFiles, err = rules.LoadSeedFilesFromFS(fsys, "services")
		if err != nil {
			logger.Error("Failed to load rules.yaml files", "error", err)
			allErrs = append(allErrs, err)
		}
	} else if !errors.Is(statErr, fs.ErrNotExist) {
		allErrs = append(allErrs, fmt.Errorf("failed to stat services directory: %w", statErr))
	}

	for _, sf := range seedFiles {
		logger.Info("Validating rules file", "path", sf.FilePath, "service", sf.Service, "revision", sf.Revision)
		if err := rules.ValidateSeedFile(sf); err != nil {
			logger.Error("Rules validation failed", "path", sf.FilePath, "service", sf.Service, "error", err)
			var ve *rules.ValidationErrors
			if errors.As(err, &ve) {
				allErrs = append(allErrs, ve.Errors...)
			} else {
				allErrs = append(allErrs, err)
			}
		}
	}

	if len(seedFiles) > 0 {
		logger.Info("Cross-checking route rules against compiled OpenFGA model", "files", len(seedFiles))
		if err := CrossValidateRulesWithModel(authModel, seedFiles); err != nil {
			logger.Error("Model/rules cross-check failed", "error", err)
			var ve *rules.ValidationErrors
			if errors.As(err, &ve) {
				allErrs = append(allErrs, ve.Errors...)
			} else {
				allErrs = append(allErrs, err)
			}
		}

		logger.Info("Checking cross-file backfill ownership", "files", len(seedFiles))
		if err := rules.ValidateCrossFileBackfillOwnership(seedFiles); err != nil {
			logger.Error("Cross-file backfill ownership validation failed", "error", err)
			var ve *rules.ValidationErrors
			if errors.As(err, &ve) {
				allErrs = append(allErrs, ve.Errors...)
			} else {
				allErrs = append(allErrs, err)
			}
		}
	}

	if len(allErrs) > 0 {
		return &rules.ValidationErrors{Errors: allErrs}
	}

	logger.Info("Authorization model and route rules validation succeeded")
	return nil
}

func protoUsersetToModelUserset(us *openfgav1.Userset) *rules.ModelUserset {
	if us == nil {
		return nil
	}
	switch {
	case us.GetThis() != nil:
		return &rules.ModelUserset{Direct: true}
	case us.GetComputedUserset() != nil:
		return &rules.ModelUserset{ComputedRelation: us.GetComputedUserset().GetRelation()}
	case us.GetTupleToUserset() != nil:
		return &rules.ModelUserset{
			TupleToUserset: &rules.ModelTupleToUserset{
				TuplesetRelation: us.GetTupleToUserset().GetTupleset().GetRelation(),
				ComputedRelation: us.GetTupleToUserset().GetComputedUserset().GetRelation(),
			},
		}
	case us.GetUnion() != nil:
		children := make([]*rules.ModelUserset, 0, len(us.GetUnion().GetChild()))
		for _, c := range us.GetUnion().GetChild() {
			children = append(children, protoUsersetToModelUserset(c))
		}
		return &rules.ModelUserset{Union: children}
	case us.GetIntersection() != nil:
		children := make([]*rules.ModelUserset, 0, len(us.GetIntersection().GetChild()))
		for _, c := range us.GetIntersection().GetChild() {
			children = append(children, protoUsersetToModelUserset(c))
		}
		return &rules.ModelUserset{Intersection: children}
	case us.GetDifference() != nil:
		return &rules.ModelUserset{
			Difference: &rules.ModelDifference{
				Base:     protoUsersetToModelUserset(us.GetDifference().GetBase()),
				Subtract: protoUsersetToModelUserset(us.GetDifference().GetSubtract()),
			},
		}
	default:
		return nil
	}
}
