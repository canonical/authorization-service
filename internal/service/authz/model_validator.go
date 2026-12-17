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
	"unicode"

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
// defined in authModel. For 3-segment multitenant types (<tenant>/<serviceSlug>/<type>), it checks
// an exact match first and falls back to <serviceSlug>/<type>.
func CrossValidateRulesWithModel(authModel *openfgav1.AuthorizationModel, seedFiles []modelrules.SeedFile) error {
	if authModel == nil {
		return fmt.Errorf("compiled authorization model cannot be nil")
	}

	typeRelations := make(map[string]map[string]bool, len(authModel.GetTypeDefinitions()))
	for _, td := range authModel.GetTypeDefinitions() {
		rels := make(map[string]bool, len(td.GetRelations()))
		meta := td.GetMetadata().GetRelations()
		for relName := range td.GetRelations() {
			acceptsRoleAssignee := false
			if rm, ok := meta[relName]; ok {
				for _, drut := range rm.GetDirectlyRelatedUserTypes() {
					if drut.GetType() == "role" && drut.GetRelation() == "assignee" {
						acceptsRoleAssignee = true
						break
					}
				}
			}
			rels[relName] = acceptsRoleAssignee
		}
		typeRelations[td.GetType()] = rels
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
							"cross-check failed in %s (service %q, rule %d %s %s, tuple %d): userResourceType %q is not defined in the OpenFGA model",
							sf.FilePath, sf.Service, idx, r.Method, r.Match, tIdx, t.UserResourceType,
						))
					}
				}

				if t.ObjectResourceType != "" {
					resolvedObjType, ok := resolveType(t.ObjectResourceType)
					if !ok {
						errs = append(errs, fmt.Errorf(
							"cross-check failed in %s (service %q, rule %d %s %s, tuple %d): objectResourceType %q is not defined in the OpenFGA model",
							sf.FilePath, sf.Service, idx, r.Method, r.Match, tIdx, t.ObjectResourceType,
						))
					} else if t.Permission != "" {
						if _, relOK := typeRelations[resolvedObjType][t.Permission]; !relOK {
							errs = append(errs, fmt.Errorf(
								"cross-check failed in %s (service %q, rule %d %s %s, tuple %d): permission %q is not defined on type %q in the OpenFGA model",
								sf.FilePath, sf.Service, idx, r.Method, r.Match, tIdx, t.Permission, resolvedObjType,
							))
						}
					}
				}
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
					acceptsRoleAssignee, relOK := typeRelations[resolvedObjType][rel]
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
