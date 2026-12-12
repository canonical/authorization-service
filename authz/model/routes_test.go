// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package model_test

import (
	"os"
	"regexp"
	"testing"

	"github.com/canonical/authorization-service/authz/model"
)

func TestManagementRoutesMatchRules(t *testing.T) {
	protoBytes, err := os.ReadFile("../../api/proto/v1/management.proto")
	if err != nil {
		t.Fatalf("read management.proto: %v", err)
	}
	rulesBytes, err := model.ModelFS.ReadFile("services/authorization-service/rules.yaml")
	if err != nil {
		t.Fatalf("read authorization-service rules: %v", err)
	}

	protoRoutes := map[string]bool{}
	protoPattern := regexp.MustCompile(`(?:get|post|put|delete): "([^"]+)"`)
	for _, match := range protoPattern.FindAllStringSubmatch(string(protoBytes), -1) {
		protoRoutes[match[1]] = true
	}

	ruleRoutes := map[string]bool{}
	rulePattern := regexp.MustCompile(`match: '([^']+)'`)
	for _, match := range rulePattern.FindAllStringSubmatch(string(rulesBytes), -1) {
		ruleRoutes[match[1]] = true
	}

	for route := range protoRoutes {
		if !ruleRoutes[route] {
			t.Errorf("management.proto route %q has no authorization-service rule", route)
		}
	}
	for route := range ruleRoutes {
		if !protoRoutes[route] {
			t.Errorf("authorization-service rule %q has no management.proto route", route)
		}
	}
}
