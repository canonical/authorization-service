// Copyright 2025 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"github.com/spf13/cobra"
)

// AuthzCmd represents the authz command group
var AuthzCmd = &cobra.Command{
	Use:   "authz",
	Short: "OpenFGA authorization model management commands",
	Long: `OpenFGA authorization model management commands.
This command group provides utilities for managing authorization models
in the OpenFGA authorization system.`,
}

func init() {
	AuthzCmd.AddCommand(checkCmd)
	AuthzCmd.AddCommand(writeModelCmd)
	AuthzCmd.AddCommand(validateCmd)
	AuthzCmd.AddCommand(rulesCmd)
}
