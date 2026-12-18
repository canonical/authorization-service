// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"gopkg.in/yaml.v3"

	rulesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/rules"
	rulesvc "github.com/canonical/authorization-service/internal/service/rules"
)

var (
	rulesFile     string
	rulesService  string
	rulesDryRun   bool
	rulesForce    bool
	rulesGRPCAddr string
)

var rulesCmd = &cobra.Command{
	Use:   "rules",
	Short: "Manage dynamic service route rules over gRPC",
	Long:  `Validate, apply, and inspect federated service route rules against a running Authorization Service gRPC endpoint.`,
}

var rulesApplyCmd = &cobra.Command{
	Use:   "apply",
	Short: "Validate and apply a rules.yaml file over gRPC",
	Args:  cobra.NoArgs,
	RunE:  runRulesApply,
}

var rulesGetCmd = &cobra.Command{
	Use:   "get [service-slug]",
	Short: "Inspect active route rules for a service slug over gRPC",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runRulesGet,
}

func init() {
	rulesCmd.PersistentFlags().StringVar(&rulesGRPCAddr, "grpc-addr", "localhost:9091", "Authorization Service gRPC address")
	rulesCmd.PersistentFlags().StringVar(&rulesService, "service", "", "Federated service slug (overrides empty YAML service on apply; alternative to positional arg on get)")

	rulesApplyCmd.Flags().StringVarP(&rulesFile, "file", "f", "", "Path to rules.yaml file")
	rulesApplyCmd.Flags().BoolVar(&rulesDryRun, "dry-run", false, "Validate against the remote OpenFGA model without applying changes")
	rulesApplyCmd.Flags().BoolVar(&rulesForce, "force", false, "Overwrite the active rule set even when its revision is newer or equal")
	_ = rulesApplyCmd.MarkFlagRequired("file")

	rulesCmd.AddCommand(rulesApplyCmd)
	rulesCmd.AddCommand(rulesGetCmd)
}

func dialRulesClient(addr string) (rulesv1.RuleIngestionServiceClient, *grpc.ClientConn, error) {
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, nil, fmt.Errorf("failed to connect to gRPC server %q: %w", addr, err)
	}
	return rulesv1.NewRuleIngestionServiceClient(conn), conn, nil
}

func runRulesApply(cmd *cobra.Command, _ []string) error {
	data, err := os.ReadFile(rulesFile)
	if err != nil {
		return fmt.Errorf("failed to read rules file %q: %w", rulesFile, err)
	}

	var sf rules.SeedFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&sf); err != nil {
		return fmt.Errorf("failed to parse rules YAML %q: %w", rulesFile, err)
	}
	sf.FilePath = rulesFile

	if svcFlag := strings.TrimSpace(rulesService); svcFlag != "" {
		if sf.Service != "" && sf.Service != svcFlag {
			return fmt.Errorf("service mismatch: --service %q does not match file service %q", svcFlag, sf.Service)
		}
		sf.Service = svcFlag
	}

	if err := rulesvc.ValidateSeedFile(sf); err != nil {
		return fmt.Errorf("local validation failed: %w", err)
	}

	if len(sf.Backfill) > 0 {
		return fmt.Errorf("backfill mappings are applied only by 'seed'; remove the backfill section or use 'seed' instead of 'authz rules apply'")
	}

	client, conn, err := dialRulesClient(rulesGRPCAddr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	return executeRulesApply(cmd.Context(), client, sf, rulesDryRun, rulesForce, cmd.OutOrStdout())
}

func executeRulesApply(
	ctx context.Context,
	client rulesv1.RuleIngestionServiceClient,
	sf rules.SeedFile,
	dryRun bool,
	force bool,
	out interface{ Write([]byte) (int, error) },
) error {
	req := seedFileToProto(sf, dryRun, force)
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp, err := client.IngestServiceRules(callCtx, req)
	if err != nil {
		return fmt.Errorf("IngestServiceRules failed: %w", err)
	}

	_, _ = fmt.Fprintf(out, "service=%s status=%s active_revision=%s\n", sf.Service, resp.GetStatus().String(), resp.GetActiveRevision())
	for _, warning := range resp.GetWarnings() {
		_, _ = fmt.Fprintf(out, "warning: %s\n", warning)
	}
	return nil
}

func resolveGetServiceSlug(flagVal string, args []string) (string, error) {
	flagSlug := strings.TrimSpace(flagVal)
	var argSlug string
	if len(args) == 1 {
		argSlug = strings.TrimSpace(args[0])
	}
	if flagSlug != "" && argSlug != "" && flagSlug != argSlug {
		return "", fmt.Errorf("conflicting service slugs: --service %q and positional argument %q", flagSlug, argSlug)
	}
	slug := flagSlug
	if slug == "" {
		slug = argSlug
	}
	if slug == "" {
		return "", fmt.Errorf("service slug is required (pass --service <slug> or <service-slug>)")
	}
	return slug, nil
}

func runRulesGet(cmd *cobra.Command, args []string) error {
	serviceSlug, err := resolveGetServiceSlug(rulesService, args)
	if err != nil {
		return err
	}

	client, conn, err := dialRulesClient(rulesGRPCAddr)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()

	return executeRulesGet(cmd.Context(), client, serviceSlug, cmd.OutOrStdout())
}

func executeRulesGet(
	ctx context.Context,
	client rulesv1.RuleIngestionServiceClient,
	serviceSlug string,
	out interface{ Write([]byte) (int, error) },
) error {
	callCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	resp, err := client.GetServiceRules(callCtx, &rulesv1.GetServiceRulesRequest{Service: serviceSlug})
	if err != nil {
		return fmt.Errorf("GetServiceRules failed: %w", err)
	}

	sf := protoToSeedFile(resp)
	encoded, err := yaml.Marshal(sf)
	if err != nil {
		return fmt.Errorf("failed to marshal rules YAML: %w", err)
	}
	_, _ = out.Write(encoded)
	return nil
}

func seedFileToProto(sf rules.SeedFile, dryRun, force bool) *rulesv1.IngestServiceRulesRequest {
	routeRules := make([]*rulesv1.RouteRule, 0, len(sf.Rules))
	for _, r := range sf.Rules {
		tuples := make([]*rulesv1.RuleTuple, 0, len(r.Tuples))
		for _, t := range r.Tuples {
			tuples = append(tuples, &rulesv1.RuleTuple{
				UserResourceType:   t.UserResourceType,
				Permission:         t.Permission,
				ObjectResourceType: t.ObjectResourceType,
				ObjectResourceId:   t.ObjectResourceId,
			})
		}
		routeRules = append(routeRules, &rulesv1.RouteRule{
			Method:   r.Method,
			Match:    r.Match,
			Priority: int32(r.Priority),
			Tuples:   tuples,
		})
	}
	return &rulesv1.IngestServiceRulesRequest{
		Version:     sf.Version,
		Service:     sf.Service,
		Revision:    sf.Revision,
		Description: sf.Description,
		Rules:       routeRules,
		DryRun:      dryRun,
		Force:       force,
	}
}

func protoToSeedFile(resp *rulesv1.GetServiceRulesResponse) rules.SeedFile {
	seedRules := make([]rules.SeedRule, 0, len(resp.GetRules()))
	for _, rr := range resp.GetRules() {
		tuples := make([]rules.SeedTuple, 0, len(rr.GetTuples()))
		for _, rt := range rr.GetTuples() {
			tuples = append(tuples, rules.SeedTuple{
				UserResourceType:   rt.GetUserResourceType(),
				Permission:         rt.GetPermission(),
				ObjectResourceType: rt.GetObjectResourceType(),
				ObjectResourceId:   rt.GetObjectResourceId(),
			})
		}
		seedRules = append(seedRules, rules.SeedRule{
			Method:   rr.GetMethod(),
			Match:    rr.GetMatch(),
			Priority: int(rr.GetPriority()),
			Tuples:   tuples,
		})
	}
	return rules.SeedFile{
		Version:     resp.GetVersion(),
		Service:     resp.GetService(),
		Revision:    resp.GetRevision(),
		Description: resp.GetDescription(),
		Rules:       seedRules,
	}
}
