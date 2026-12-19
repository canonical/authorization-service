// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package rules

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
	"gopkg.in/yaml.v3"

	"github.com/canonical/authorization-service/internal/integration/postgres"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/model/rules"
)

// RuleSeedRepository defines the persistence operations required by RuleSeeder.
type RuleSeedRepository interface {
	UpsertFederatedService(ctx context.Context, tx pgx.Tx, slug, description string) (string, error)
	GetCurrentRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error)
	GetCurrentBackfillRevision(ctx context.Context, tx pgx.Tx, serviceID string) (string, bool, error)
	ReplaceServiceRules(ctx context.Context, tx pgx.Tx, serviceID, revision string, compiledRules []rules.CompiledRuleWithTuples) error
	DeleteBackfillMappings(ctx context.Context, tx pgx.Tx, serviceID string) error
	InsertBackfillMappings(ctx context.Context, tx pgx.Tx, serviceID, revision string, mappings []rules.CompiledBackfillMapping) error
	PruneBackfillMappingsExcept(ctx context.Context, tx pgx.Tx, keepServiceIDs []string) error
	VerifyBackfillOwnership(ctx context.Context, tx pgx.Tx) error
}

// SkippedSeedService records a service skipped during SeedAll because its file
// revision did not advance past the stored revision.
type SkippedSeedService struct {
	Service                string
	FileRevision           string
	ActiveRuleRevision     string
	ActiveBackfillRevision string
}

// SeedAllResult summarizes a multi-file SeedAll transaction.
type SeedAllResult struct {
	Succeeded       int
	Skipped         int
	SkippedServices []SkippedSeedService
}

type RuleSeeder struct {
	db   postgres.DBClientInterface
	repo RuleSeedRepository
}

func NewRuleSeeder(db postgres.DBClientInterface, repo RuleSeedRepository) *RuleSeeder {
	return &RuleSeeder{
		db:   db,
		repo: repo,
	}
}

// LoadSeedFiles recursively scans the root directory for any rules.yaml files.
func LoadSeedFiles(root string) ([]rules.SeedFile, error) {
	return LoadSeedFilesFromFS(os.DirFS(root), ".")
}

// LoadSeedFilesFromFS recursively scans the given fs.FS starting at root for any rules.yaml files.
func LoadSeedFilesFromFS(fsys fs.FS, root string) ([]rules.SeedFile, error) {
	var files []rules.SeedFile
	err := fs.WalkDir(fsys, root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == "rules.yaml" {
			content, err := fs.ReadFile(fsys, path)
			if err != nil {
				return fmt.Errorf("failed to read seed file %s: %w", path, err)
			}
			var sf rules.SeedFile
			dec := yaml.NewDecoder(bytes.NewReader(content))
			dec.KnownFields(true)
			if err := dec.Decode(&sf); err != nil && !errors.Is(err, io.EOF) {
				return fmt.Errorf("failed to parse YAML in %s: %w", path, err)
			}
			sf.FilePath = path
			files = append(files, sf)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// ValidationErrors aggregates multiple validation errors from a single pass.
type ValidationErrors struct {
	Errors []error
}

func (e *ValidationErrors) Error() string {
	msgs := make([]string, len(e.Errors))
	for i, err := range e.Errors {
		msgs[i] = err.Error()
	}
	return strings.Join(msgs, "; ")
}

func (e *ValidationErrors) Unwrap() []error {
	return e.Errors
}

var rePlaceholder = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

// ValidateSeedFile validates the content of a SeedFile against structural and semantic requirements,
// collecting all detected issues in a single pass.
func ValidateSeedFile(f rules.SeedFile) error {
	var errs []error

	loc := inFileSuffix(f.FilePath)
	if f.Version != "1" {
		errs = append(errs, fmt.Errorf("invalid version %q (must be \"1\")%s", f.Version, loc))
	}
	if f.Service == "" {
		errs = append(errs, fmt.Errorf("service slug cannot be empty%s", loc))
	} else if err := validateServiceSlug(f.Service); err != nil {
		errs = append(errs, fmt.Errorf("invalid service slug %q%s: %w", f.Service, loc, err))
	}
	if f.Revision == "" {
		errs = append(errs, fmt.Errorf("revision cannot be empty%s", loc))
	}
	if len(f.Rules) == 0 {
		if f.FilePath != "" {
			errs = append(errs, fmt.Errorf("file %s must contain at least one rule", f.FilePath))
		} else {
			errs = append(errs, fmt.Errorf("rule set must contain at least one rule"))
		}
	}

	seenRules := make(map[string]bool)
	validMethods := map[string]bool{
		"GET":     true,
		"POST":    true,
		"PUT":     true,
		"PATCH":   true,
		"DELETE":  true,
		"HEAD":    true,
		"OPTIONS": true,
	}

	for idx, r := range f.Rules {
		if !validMethods[r.Method] {
			errs = append(errs, fmt.Errorf("invalid HTTP method %q at rule %d%s", r.Method, idx, loc))
		}
		if r.Match == "" {
			errs = append(errs, fmt.Errorf("match path cannot be empty at rule %d%s", idx, loc))
		} else {
			if !strings.HasPrefix(r.Match, "/") {
				errs = append(errs, fmt.Errorf("match path %q at rule %d must start with '/'%s", r.Match, idx, loc))
			}
			if strings.ContainsFunc(r.Match, unicode.IsSpace) {
				errs = append(errs, fmt.Errorf("rule match %q at rule %d is invalid: whitespace is not allowed%s", r.Match, idx, loc))
			}
		}
		if r.Priority < -32768 || r.Priority > 32767 {
			errs = append(errs, fmt.Errorf("priority %d at rule %d must be between -32768 and 32767%s", r.Priority, idx, loc))
		}
		if len(r.Tuples) == 0 {
			errs = append(errs, fmt.Errorf("rule %d (%s %s)%s must contain at least one tuple", idx, r.Method, r.Match, loc))
		}

		// Check well-formed and balanced placeholders
		if err := checkWellFormedPlaceholders(r.Match); err != nil {
			errs = append(errs, fmt.Errorf("rule match %q is invalid: %w", r.Match, err))
		}

		// Check duplicate rules (method + match)
		ruleKey := fmt.Sprintf("%s:%s", r.Method, r.Match)
		if seenRules[ruleKey] {
			errs = append(errs, fmt.Errorf("duplicate rule %s at rule %d%s", ruleKey, idx, loc))
		}
		seenRules[ruleKey] = true

		// Check wildcard position (must only appear at the end of the path)
		if strings.Contains(r.Match, "**") && !strings.HasSuffix(r.Match, "**") {
			errs = append(errs, fmt.Errorf("rule match %q is invalid: wildcard '**' must be terminal", r.Match))
		}

		// Find path placeholders and check duplicates
		pathPlaceholders := make(map[string]bool)
		pathPlaceholderMatches := rePlaceholder.FindAllStringSubmatch(r.Match, -1)
		for _, m := range pathPlaceholderMatches {
			name := m[1]
			if pathPlaceholders[name] {
				errs = append(errs, fmt.Errorf("rule match %q is invalid: duplicate placeholder name %q", r.Match, name))
			}
			pathPlaceholders[name] = true
		}

		// Check duplicate tuples in the same rule
		type tupleKey struct {
			userType string
			perm     string
			objType  string
			objId    string
		}
		seenTuples := make(map[tupleKey]bool)

		for tIdx, t := range r.Tuples {
			if t.UserResourceType == "" {
				errs = append(errs, fmt.Errorf("userResourceType cannot be empty at rule %d, tuple %d%s", idx, tIdx, loc))
			} else if f.Service != "" {
				if err := validateResourceTypeScope(f.Service, t.UserResourceType); err != nil {
					errs = append(errs, fmt.Errorf("invalid userResourceType %q at rule %d, tuple %d%s: %w", t.UserResourceType, idx, tIdx, loc, err))
				}
			}
			if t.Permission == "" {
				errs = append(errs, fmt.Errorf("permission cannot be empty at rule %d, tuple %d%s", idx, tIdx, loc))
			}
			if t.ObjectResourceType == "" {
				errs = append(errs, fmt.Errorf("objectResourceType cannot be empty at rule %d, tuple %d%s", idx, tIdx, loc))
			} else if f.Service != "" {
				if err := validateResourceTypeScope(f.Service, t.ObjectResourceType); err != nil {
					errs = append(errs, fmt.Errorf("invalid objectResourceType %q at rule %d, tuple %d%s: %w", t.ObjectResourceType, idx, tIdx, loc, err))
				}
			}
			if t.ObjectResourceId == "" {
				errs = append(errs, fmt.Errorf("objectResourceId cannot be empty at rule %d, tuple %d%s", idx, tIdx, loc))
			}

			tKey := tupleKey{
				userType: t.UserResourceType,
				perm:     t.Permission,
				objType:  t.ObjectResourceType,
				objId:    t.ObjectResourceId,
			}
			if seenTuples[tKey] {
				errs = append(errs, fmt.Errorf("duplicate tuple %v at rule %d, tuple %d%s", tKey, idx, tIdx, loc))
			}
			seenTuples[tKey] = true

			paramName, isDynamic := classifyObjectID(t.ObjectResourceId)

			if isDynamic {
				if strings.Contains(r.Match, "**") && len(pathPlaceholders) == 0 {
					errs = append(errs, fmt.Errorf("tuple objectResourceId %q is invalid for match %q: dynamic objectResourceId requires at least one named placeholder in the path", t.ObjectResourceId, r.Match))
				} else if !pathPlaceholders[paramName] {
					errs = append(errs, fmt.Errorf("tuple objectResourceId %q is invalid for match %q: no such capture group", t.ObjectResourceId, r.Match))
				}
			}
		}
	}

	disallowedBackfillTypes := map[string]bool{
		"tenant":  true,
		"user":    true,
		"service": true,
	}
	seenBackfillTypes := make(map[string]bool)
	for bIdx, b := range f.Backfill {
		if b.ObjectResourceType == "" {
			errs = append(errs, fmt.Errorf("objectResourceType cannot be empty at backfill[%d] in file %s", bIdx, f.FilePath))
		} else {
			if seenBackfillTypes[b.ObjectResourceType] {
				errs = append(errs, fmt.Errorf("duplicate backfill objectResourceType %q at backfill[%d] in file %s", b.ObjectResourceType, bIdx, f.FilePath))
			}
			seenBackfillTypes[b.ObjectResourceType] = true

			if disallowedBackfillTypes[b.ObjectResourceType] {
				errs = append(errs, fmt.Errorf("backfill objectResourceType %q at backfill[%d] in file %s is a reserved container or core type and cannot be backfilled", b.ObjectResourceType, bIdx, f.FilePath))
			} else if f.Service != "" {
				if err := validateBackfillResourceTypeScope(f.Service, b.ObjectResourceType); err != nil {
					errs = append(errs, fmt.Errorf("invalid backfill objectResourceType %q at backfill[%d] in file %s: %w", b.ObjectResourceType, bIdx, f.FilePath, err))
				}
			}
		}

		if len(b.RoleTypes) == 0 {
			errs = append(errs, fmt.Errorf("backfill[%d] (%q) in file %s must define at least one role_types entry", bIdx, b.ObjectResourceType, f.FilePath))
			continue
		}

		roleTypeKeys := make([]string, 0, len(b.RoleTypes))
		for rt := range b.RoleTypes {
			roleTypeKeys = append(roleTypeKeys, rt)
		}
		sort.Strings(roleTypeKeys)

		for _, roleType := range roleTypeKeys {
			if !permissions.IsBuiltinRoleType(roleType) {
				errs = append(errs, fmt.Errorf("invalid role_type %q at backfill[%d] (%q) in file %s: must be one of %s", roleType, bIdx, b.ObjectResourceType, f.FilePath, strings.Join(permissions.BuiltinRoleTypes, ", ")))
			}

			relations := b.RoleTypes[roleType]
			if len(relations) == 0 {
				errs = append(errs, fmt.Errorf("role_type %q at backfill[%d] (%q) in file %s must define at least one relation", roleType, bIdx, b.ObjectResourceType, f.FilePath))
				continue
			}

			seenRelations := make(map[string]bool)
			for rIdx, rel := range relations {
				if strings.TrimSpace(rel) == "" {
					errs = append(errs, fmt.Errorf("relation at index %d for role_type %q in backfill[%d] (%q) in file %s cannot be empty", rIdx, roleType, bIdx, b.ObjectResourceType, f.FilePath))
					continue
				}
				if strings.ContainsFunc(rel, unicode.IsSpace) {
					errs = append(errs, fmt.Errorf("relation %q for role_type %q in backfill[%d] (%q) in file %s cannot contain whitespace", rel, roleType, bIdx, b.ObjectResourceType, f.FilePath))
				}
				if permissions.IsEphemeralRelation(b.ObjectResourceType, rel) {
					errs = append(errs, fmt.Errorf("relation %q for role_type %q in backfill[%d] (%q) in file %s is contextual-only and cannot be backfilled", rel, roleType, bIdx, b.ObjectResourceType, f.FilePath))
				} else if permissions.IsReservedMembershipRelation(b.ObjectResourceType, rel) {
					errs = append(errs, fmt.Errorf("relation %q for role_type %q in backfill[%d] (%q) in file %s is a reserved membership relation and cannot be backfilled", rel, roleType, bIdx, b.ObjectResourceType, f.FilePath))
				}
				if seenRelations[rel] {
					errs = append(errs, fmt.Errorf("duplicate relation %q for role_type %q at backfill[%d] (%q) in file %s", rel, roleType, bIdx, b.ObjectResourceType, f.FilePath))
				}
				seenRelations[rel] = true
			}
		}
	}

	if len(errs) > 0 {
		return &ValidationErrors{Errors: errs}
	}
	return nil
}

// ValidateCrossFileBackfillOwnership verifies that no two services declare backfill mappings
// for the same object_resource_type across seedFiles.
func ValidateCrossFileBackfillOwnership(seedFiles []rules.SeedFile) error {
	type ownerInfo struct {
		service  string
		filePath string
	}

	owners := make(map[string]ownerInfo)
	var errs []error

	for _, sf := range seedFiles {
		for _, b := range sf.Backfill {
			if b.ObjectResourceType == "" {
				continue
			}
			prev, exists := owners[b.ObjectResourceType]
			if !exists {
				owners[b.ObjectResourceType] = ownerInfo{
					service:  sf.Service,
					filePath: sf.FilePath,
				}
				continue
			}
			if prev.service != sf.Service {
				errs = append(errs, fmt.Errorf(
					"backfill objectResourceType %q is declared by multiple services: %q (%s) and %q (%s)",
					b.ObjectResourceType, prev.service, prev.filePath, sf.Service, sf.FilePath,
				))
			}
		}
	}

	if len(errs) > 0 {
		return &ValidationErrors{Errors: errs}
	}
	return nil
}

func inFileSuffix(filePath string) string {
	if filePath == "" {
		return ""
	}
	return " in file " + filePath
}

func validateServiceSlug(slug string) error {
	if slug == "" {
		return fmt.Errorf("must not be empty")
	}
	if len(slug) > 128 {
		return fmt.Errorf("must be at most 128 characters")
	}
	for i, r := range slug {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 && !isAlnum {
			return fmt.Errorf("must start with an ASCII letter or digit")
		}
		if !isAlnum && r != '-' && r != '_' && r != '.' {
			return fmt.Errorf("must contain only ASCII letters, digits, '.', '_', or '-'")
		}
	}
	return nil
}

func isValidResourceTypeSegment(seg string) bool {
	if seg == "" {
		return false
	}
	return !strings.ContainsFunc(seg, func(r rune) bool {
		return unicode.IsSpace(r) || r == ':' || r == '#'
	})
}

// validateResourceTypeScope checks that a scoped resource type belongs to serviceSlug.
// Allowed forms:
//   - "type" (unscoped global/core type)
//   - "<serviceSlug>/<type>" (2-segment service-scoped type)
func validateResourceTypeScope(serviceSlug, resourceType string) error {
	parts := strings.Split(resourceType, "/")
	for _, part := range parts {
		if !isValidResourceTypeSegment(part) {
			return fmt.Errorf("malformed scoped resource type %q", resourceType)
		}
	}

	switch len(parts) {
	case 1:
		return nil
	case 2:
		if parts[0] != serviceSlug {
			return fmt.Errorf("scoped namespace %q does not match service %q", parts[0], serviceSlug)
		}
		return nil
	default:
		return fmt.Errorf("malformed scoped resource type %q: must be <type> or <service>/<type>", resourceType)
	}
}

func validateBackfillResourceTypeScope(serviceSlug, resourceType string) error {
	parts := strings.Split(resourceType, "/")
	for _, part := range parts {
		if !isValidResourceTypeSegment(part) {
			return fmt.Errorf("malformed scoped resource type %q", resourceType)
		}
	}

	switch len(parts) {
	case 1:
		return nil
	case 2:
		if parts[0] != serviceSlug {
			return fmt.Errorf("scoped namespace %q does not match service %q", parts[0], serviceSlug)
		}
		return nil
	default:
		return fmt.Errorf("backfill resource type %q must be <type> or <service>/<type>", resourceType)
	}
}

func checkWellFormedPlaceholders(match string) error {
	inBrace := false
	var currentName strings.Builder
	for i, r := range match {
		if r == '{' {
			if inBrace {
				return fmt.Errorf("nested curly braces are not allowed at index %d", i)
			}
			inBrace = true
			currentName.Reset()
		} else if r == '}' {
			if !inBrace {
				return fmt.Errorf("unmatched closing curly brace at index %d", i)
			}
			inBrace = false
			name := currentName.String()
			if name == "" {
				return fmt.Errorf("empty placeholder name is not allowed")
			}
			for _, ch := range name {
				if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_') {
					return fmt.Errorf("invalid character %q in placeholder name %q", ch, name)
				}
			}
		} else {
			if inBrace {
				currentName.WriteRune(r)
			}
		}
	}
	if inBrace {
		return fmt.Errorf("unclosed curly brace at the end of path")
	}
	return nil
}

func classifyObjectID(id string) (string, bool) {
	if strings.HasPrefix(id, "{") && strings.HasSuffix(id, "}") {
		return id[1 : len(id)-1], true
	}
	return id, false
}

// SeedAll seeds all provided SeedFiles atomically in a single PostgreSQL
// transaction. Outgoing backfill mappings and mappings belonging to services
// absent from files are cleared before new mappings are inserted so moving a
// resource type from one service to another never fails mid-loop. Cross-service
// ownership is verified once at the end of the transaction before commit.
func (s *RuleSeeder) SeedAll(ctx context.Context, files []rules.SeedFile) (SeedAllResult, error) {
	if err := ValidateCrossFileBackfillOwnership(files); err != nil {
		return SeedAllResult{}, fmt.Errorf("validation failed: %w", err)
	}

	ordered := append([]rules.SeedFile(nil), files...)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].Service < ordered[j].Service
	})

	for _, f := range ordered {
		if err := ValidateSeedFile(f); err != nil {
			return SeedAllResult{}, fmt.Errorf("validation failed for service %s: %w", f.Service, err)
		}
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return SeedAllResult{}, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	type pendingBackfill struct {
		service   string
		serviceID string
		revision  string
		mappings  []rules.CompiledBackfillMapping
	}

	var res SeedAllResult
	seededServiceIDs := make([]string, 0, len(ordered))
	var pendingInserts []pendingBackfill

	// Pass 1: Upsert services, replace updated route rules, and clear outgoing
	// backfill mappings for every service whose backfill revision advances.
	for _, file := range ordered {
		serviceID, err := s.repo.UpsertFederatedService(ctx, tx, file.Service, file.Description)
		if err != nil {
			return SeedAllResult{}, fmt.Errorf("failed to upsert service %s: %w", file.Service, err)
		}
		seededServiceIDs = append(seededServiceIDs, serviceID)

		ruleRev, hasRules, err := s.repo.GetCurrentRevision(ctx, tx, serviceID)
		if err != nil {
			return SeedAllResult{}, fmt.Errorf("failed to get current revision for %s: %w", file.Service, err)
		}
		backfillRev, hasBackfill, err := s.repo.GetCurrentBackfillRevision(ctx, tx, serviceID)
		if err != nil {
			return SeedAllResult{}, fmt.Errorf("failed to get current backfill revision for %s: %w", file.Service, err)
		}

		updateRules := !hasRules || CompareRevision(file.Revision, ruleRev) > 0
		var updateBackfill bool
		if hasBackfill {
			updateBackfill = CompareRevision(file.Revision, backfillRev) > 0
		} else if len(file.Backfill) > 0 {
			updateBackfill = !hasRules || CompareRevision(file.Revision, ruleRev) >= 0
		}

		if !updateRules && !updateBackfill {
			res.Skipped++
			res.SkippedServices = append(res.SkippedServices, SkippedSeedService{
				Service:                file.Service,
				FileRevision:           file.Revision,
				ActiveRuleRevision:     ruleRev,
				ActiveBackfillRevision: backfillRev,
			})
			continue
		}

		if updateRules {
			compiledRules, err := compileSeedRules(file)
			if err != nil {
				return SeedAllResult{}, fmt.Errorf("service %s: %w", file.Service, err)
			}
			if err := s.repo.ReplaceServiceRules(ctx, tx, serviceID, file.Revision, compiledRules); err != nil {
				return SeedAllResult{}, fmt.Errorf("failed to replace service rules for %s: %w", file.Service, err)
			}
		}

		if updateBackfill {
			if err := s.repo.DeleteBackfillMappings(ctx, tx, serviceID); err != nil {
				return SeedAllResult{}, fmt.Errorf("failed to clear backfill mappings for %s: %w", file.Service, err)
			}
			if compiled := compileSeedBackfill(file); len(compiled) > 0 {
				pendingInserts = append(pendingInserts, pendingBackfill{
					service:   file.Service,
					serviceID: serviceID,
					revision:  file.Revision,
					mappings:  compiled,
				})
			}
		}

		res.Succeeded++
	}

	// Reconcile removed services before inserting new mappings so types vacated
	// by a deleted rules.yaml can be claimed cleanly in Pass 2.
	if err := s.repo.PruneBackfillMappingsExcept(ctx, tx, seededServiceIDs); err != nil {
		return SeedAllResult{}, fmt.Errorf("failed to prune removed services' backfill mappings: %w", err)
	}

	// Pass 2: Insert new backfill mappings after all outgoing rows are cleared.
	for _, p := range pendingInserts {
		if err := s.repo.InsertBackfillMappings(ctx, tx, p.serviceID, p.revision, p.mappings); err != nil {
			return SeedAllResult{}, fmt.Errorf("failed to insert backfill mappings for %s: %w", p.service, err)
		}
	}

	// Pass 3: Verify single-service ownership across the entire table once.
	if err := s.repo.VerifyBackfillOwnership(ctx, tx); err != nil {
		return SeedAllResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return SeedAllResult{}, fmt.Errorf("failed to commit transaction: %w", err)
	}
	return res, nil
}

func compileSeedRules(file rules.SeedFile) ([]rules.CompiledRuleWithTuples, error) {
	compiledRules := make([]rules.CompiledRuleWithTuples, 0, len(file.Rules))
	for _, r := range file.Rules {
		cp, err := CompileMatch(r.Match)
		if err != nil {
			return nil, fmt.Errorf("failed to compile match %q: %w", r.Match, err)
		}

		tuples := make([]rules.CompiledRuleTuple, 0, len(r.Tuples))
		for _, t := range r.Tuples {
			paramName, isDynamic := classifyObjectID(t.ObjectResourceId)
			dbObjID := t.ObjectResourceId
			if isDynamic {
				dbObjID = "{" + paramName + "}"
			}

			tuples = append(tuples, rules.CompiledRuleTuple{
				UserResourceType:   t.UserResourceType,
				Permission:         t.Permission,
				ObjectResourceType: t.ObjectResourceType,
				ObjectResourceId:   dbObjID,
			})
		}

		compiledRules = append(compiledRules, rules.CompiledRuleWithTuples{
			Match:        r.Match,
			Method:       r.Method,
			SegmentCount: cp.SegmentCount,
			StaticPrefix: cp.StaticPrefix,
			PathRegex:    cp.PathRegex,
			Priority:     r.Priority,
			Tuples:       tuples,
		})
	}
	return compiledRules, nil
}

func compileSeedBackfill(file rules.SeedFile) []rules.CompiledBackfillMapping {
	var compiledBackfill []rules.CompiledBackfillMapping
	for _, b := range file.Backfill {
		roleTypeKeys := make([]string, 0, len(b.RoleTypes))
		for rt := range b.RoleTypes {
			roleTypeKeys = append(roleTypeKeys, rt)
		}
		sort.Strings(roleTypeKeys)
		for _, rt := range roleTypeKeys {
			for _, rel := range b.RoleTypes[rt] {
				compiledBackfill = append(compiledBackfill, rules.CompiledBackfillMapping{
					ObjectResourceType: b.ObjectResourceType,
					RoleTypeSlug:       rt,
					Relation:           rel,
				})
			}
		}
	}
	return compiledBackfill
}

type revisionTokenKind int

const (
	tokenLetters revisionTokenKind = iota
	tokenDigits
)

type revisionToken struct {
	Kind revisionTokenKind
	Text string
}

// TokenizeRevision splits a revision string into its constituent numeric or letter tokens,
// treating any non-alphanumeric character as a boundary separator.
func TokenizeRevision(s string) []revisionToken {
	var tokens []revisionToken
	var current []rune
	var currentKind revisionTokenKind
	inToken := false

	for _, r := range s {
		var isDigit, isLetter bool
		if r >= '0' && r <= '9' {
			isDigit = true
		} else if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			isLetter = true
		}

		if isDigit {
			if inToken && currentKind == tokenDigits {
				current = append(current, r)
			} else {
				if inToken {
					tokens = append(tokens, revisionToken{
						Kind: currentKind,
						Text: string(current),
					})
				}
				current = []rune{r}
				currentKind = tokenDigits
				inToken = true
			}
		} else if isLetter {
			if inToken && currentKind == tokenLetters {
				current = append(current, r)
			} else {
				if inToken {
					tokens = append(tokens, revisionToken{
						Kind: currentKind,
						Text: string(current),
					})
				}
				current = []rune{r}
				currentKind = tokenLetters
				inToken = true
			}
		} else {
			// Separator boundary character
			if inToken {
				tokens = append(tokens, revisionToken{
					Kind: currentKind,
					Text: string(current),
				})
				inToken = false
				current = nil
			}
		}
	}

	if inToken {
		tokens = append(tokens, revisionToken{
			Kind: currentKind,
			Text: string(current),
		})
	}

	return tokens
}

func compareDigits(da, db string) int {
	trimmedA := strings.TrimLeft(da, "0")
	trimmedB := strings.TrimLeft(db, "0")
	if trimmedA == "" {
		trimmedA = "0"
	}
	if trimmedB == "" {
		trimmedB = "0"
	}
	if len(trimmedA) < len(trimmedB) {
		return -1
	}
	if len(trimmedA) > len(trimmedB) {
		return 1
	}
	return strings.Compare(trimmedA, trimmedB)
}

func compareLetters(la, lb string) int {
	return strings.Compare(strings.ToLower(la), strings.ToLower(lb))
}

func isRemainingAllZeroes(tokens []revisionToken) bool {
	for _, t := range tokens {
		if t.Kind == tokenLetters {
			return false
		}
		if strings.TrimLeft(t.Text, "0") != "" {
			return false
		}
	}
	return true
}

// CompareRevision compares two revision strings using a natural-order comparator.
// Returns -1 if a < b, 0 if a == b, and 1 if a > b.
func CompareRevision(a, b string) int {
	tokensA := TokenizeRevision(a)
	tokensB := TokenizeRevision(b)

	minLen := len(tokensA)
	if len(tokensB) < minLen {
		minLen = len(tokensB)
	}

	for i := 0; i < minLen; i++ {
		ta := tokensA[i]
		tb := tokensB[i]

		if ta.Kind == tokenDigits && tb.Kind == tokenDigits {
			cmp := compareDigits(ta.Text, tb.Text)
			if cmp != 0 {
				return cmp
			}
		} else if ta.Kind == tokenLetters && tb.Kind == tokenLetters {
			cmp := compareLetters(ta.Text, tb.Text)
			if cmp != 0 {
				return cmp
			}
		} else {
			// letter token < numeric token
			if ta.Kind == tokenLetters {
				return -1
			} else {
				return 1
			}
		}
	}

	if len(tokensA) > len(tokensB) {
		if isRemainingAllZeroes(tokensA[minLen:]) {
			return 0
		}
		return 1
	} else if len(tokensB) > len(tokensA) {
		if isRemainingAllZeroes(tokensB[minLen:]) {
			return 0
		}
		return -1
	}

	return 0
}
