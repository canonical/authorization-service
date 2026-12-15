// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestNormalizeAsyncResponses(t *testing.T) {
	input := []byte(`{
		"paths": {
			"/api/v1/roles/{roleId}": {
				"delete": {
					"operationId": "DeleteRole",
					"responses": {
						"200": {"description": "A successful response.", "schema": {"$ref": "#/definitions/v1MutationAccepted"}},
						"default": {"description": "Error"}
					}
				}
			},
			"/api/v1/roles": {
				"get": {
					"operationId": "ListRoles",
					"responses": {
						"200": {"description": "A successful response."}
					}
				}
			}
		}
	}`)

	output, err := normalizeAsyncResponses(input)
	if err != nil {
		t.Fatalf("normalizeAsyncResponses: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal(output, &doc); err != nil {
		t.Fatalf("unmarshal output: %v", err)
	}
	paths := doc["paths"].(map[string]any)

	deleteResponses := paths["/api/v1/roles/{roleId}"].(map[string]any)["delete"].(map[string]any)["responses"].(map[string]any)
	if _, ok := deleteResponses["200"]; ok {
		t.Error("async operation still has a 200 response")
	}
	accepted, ok := deleteResponses["202"].(map[string]any)
	if !ok {
		t.Fatal("async operation is missing a 202 response")
	}
	headers, _ := accepted["headers"].(map[string]any)
	if _, ok := headers["Location"]; !ok {
		t.Error("202 response is missing the Location header")
	}

	listResponses := paths["/api/v1/roles"].(map[string]any)["get"].(map[string]any)["responses"].(map[string]any)
	if _, ok := listResponses["200"]; !ok {
		t.Error("synchronous operation lost its 200 response")
	}
}

func TestGeneratedOpenAPIContract(t *testing.T) {
	rawSwagger, err := os.ReadFile("api.swagger.json")
	if err != nil {
		t.Fatalf("read api.swagger.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawSwagger, &doc); err != nil {
		t.Fatalf("unmarshal api.swagger.json: %v", err)
	}

	secDefs, _ := doc["securityDefinitions"].(map[string]any)
	if _, ok := secDefs["Bearer"]; !ok {
		t.Fatal("api.swagger.json missing Bearer security definition")
	}
	sec, _ := doc["security"].([]any)
	if len(sec) == 0 {
		t.Fatal("api.swagger.json missing top-level security requirement")
	}

	paths, _ := doc["paths"].(map[string]any)
	roleUsers, ok := paths["/api/v1/roles/{roleId}/users"].(map[string]any)
	if !ok {
		t.Fatal("api.swagger.json missing /api/v1/roles/{roleId}/users")
	}
	getUsers := roleUsers["get"].(map[string]any)
	if _, ok := getUsers["responses"].(map[string]any)["200"]; !ok {
		t.Error("ListRoleUsers missing 200 response")
	}

	for path, rawItem := range paths {
		if !strings.HasPrefix(path, "/api/v1/") {
			continue
		}
		item, _ := rawItem.(map[string]any)
		for method, rawOp := range item {
			op, ok := rawOp.(map[string]any)
			if !ok {
				continue
			}
			opID, _ := op["operationId"].(string)
			responses, _ := op["responses"].(map[string]any)
			if asynchronousOperations[opID] {
				if _, has200 := responses["200"]; has200 {
					t.Errorf("%s %s (%s) must not declare 200", method, path, opID)
				}
				resp202, ok := responses["202"].(map[string]any)
				if !ok {
					t.Errorf("%s %s (%s) missing 202 response", method, path, opID)
					continue
				}
				headers, _ := resp202["headers"].(map[string]any)
				if _, ok := headers["Location"]; !ok {
					t.Errorf("%s %s (%s) 202 response missing Location header", method, path, opID)
				}
				hasIdem := false
				for _, rawParam := range op["parameters"].([]any) {
					param, _ := rawParam.(map[string]any)
					if param["in"] == "header" && param["name"] == "Idempotency-Key" {
						hasIdem = true
					}
				}
				if !hasIdem {
					t.Errorf("%s %s (%s) missing Idempotency-Key header parameter", method, path, opID)
				}
			} else {
				if _, has200 := responses["200"]; !has200 {
					t.Errorf("%s %s (%s) missing 200 response", method, path, opID)
				}
			}
		}
	}

	rawYAML, err := os.ReadFile("api.yaml")
	if err != nil {
		t.Fatalf("read api.yaml: %v", err)
	}
	yamlStr := string(rawYAML)
	for _, needle := range []string{"/api/v1/roles/{roleId}/users:", "Bearer:", "Idempotency-Key", "Location:"} {
		if !strings.Contains(yamlStr, needle) {
			t.Errorf("api.yaml missing expected contract entry %q", needle)
		}
	}
}
