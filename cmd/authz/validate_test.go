// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestAuthzCmd() *cobra.Command {
	root := &cobra.Command{Use: "authz"}
	root.PersistentFlags().String("log-level", "info", "")
	root.PersistentFlags().String("log-format", "json", "")

	val := &cobra.Command{
		Use:  "validate",
		Args: cobra.NoArgs,
		RunE: runAuthzValidate,
	}
	val.Flags().StringP("dir", "d", "", "")

	wm := &cobra.Command{
		Use:  "write-model [store-id]",
		Args: cobra.MaximumNArgs(1),
		RunE: writeModel,
	}
	wm.Flags().Bool("dry-run", false, "")
	wm.Flags().StringP("dir", "d", "", "")

	root.AddCommand(val)
	root.AddCommand(wm)
	return root
}

func writeValidPhysicalModelDir(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "core"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "services", "demo"), 0o755))

	require.NoError(t, os.WriteFile(filepath.Join(dir, "fga.mod"), []byte(
		"schema: \"1.2\"\ncontents:\n  - core/core.fga\n  - services/demo/demo.fga\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "core", "core.fga"), []byte(
		"module core\n\ntype user\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "demo", "demo.fga"), []byte(
		"module demo\n\ntype demo/item\n  relations\n    define viewer: [user]\n",
	), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "demo", "rules.yaml"), []byte(
		"version: \"1\"\nservice: demo\nrevision: \"1.0.0\"\nrules:\n  - method: GET\n    match: /demo/items/{id}\n    tuples:\n      - user_resource_type: user\n        permission: viewer\n        object_resource_type: demo/item\n        object_resource_id: \"{id}\"\n",
	), 0o644))
}

func TestAuthzValidate_EmbeddedSuccess(t *testing.T) {
	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"validate"})
	assert.NoError(t, cmd.Execute())
}

func TestAuthzValidate_PhysicalDirSuccess(t *testing.T) {
	dir := t.TempDir()
	writeValidPhysicalModelDir(t, dir)

	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"validate", "--dir", dir})
	assert.NoError(t, cmd.Execute())
}

func TestAuthzValidate_PhysicalDirCrossCheckFailure(t *testing.T) {
	dir := t.TempDir()
	writeValidPhysicalModelDir(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "demo", "rules.yaml"), []byte(
		"version: \"1\"\nservice: demo\nrevision: \"1.0.0\"\nrules:\n  - method: GET\n    match: /demo/items/{id}\n    tuples:\n      - user_resource_type: user\n        permission: missing_perm\n        object_resource_type: demo/item\n        object_resource_id: \"{id}\"\n",
	), 0o644))

	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"validate", "--dir", dir})
	err := cmd.Execute()
	require.Error(t, err)
	assert.ErrorContains(t, err, `permission "missing_perm" is not defined on type "demo/item"`)
}

func TestWriteModel_DryRunEmbeddedSuccess(t *testing.T) {
	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"write-model", "--dry-run"})
	assert.NoError(t, cmd.Execute())
}

func TestWriteModel_DryRunPhysicalDirSuccess(t *testing.T) {
	dir := t.TempDir()
	writeValidPhysicalModelDir(t, dir)

	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"write-model", "--dry-run", "--dir", dir})
	assert.NoError(t, cmd.Execute())
}

func TestWriteModel_DirWithoutDryRunErrors(t *testing.T) {
	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"write-model", "store-123", "--dir", "/tmp"})
	err := cmd.Execute()
	assert.ErrorContains(t, err, "the --dir / -d flag can only be used during dry-run validation")
}

func TestWriteModel_MissingStoreIDWithoutDryRunErrors(t *testing.T) {
	cmd := newTestAuthzCmd()
	cmd.SetArgs([]string{"write-model"})
	err := cmd.Execute()
	assert.ErrorContains(t, err, "store-id is required")
}
