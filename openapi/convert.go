// Copyright 2025 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"encoding/json"
	"flag"
	"os"

	"github.com/getkin/kin-openapi/openapi2"
	"github.com/getkin/kin-openapi/openapi2conv"
	"github.com/oasdiff/yaml"
)

var (
	srcFile = flag.String("swagger-file", "./api.swagger.json", "Swagger file path")
	dstFile = flag.String("openapiv3-file", "./api.yaml", "destination OpenAPI v3 file path")
)

// asynchronousOperations lists management mutations that return 202 Accepted.
var asynchronousOperations = map[string]bool{
	"DeleteRole":            true,
	"GrantRolePermissions":  true,
	"RevokeRolePermissions": true,
	"GrantUserPermissions":  true,
	"RevokeUserPermissions": true,
	"AssignUserRole":        true,
	"RemoveUserRole":        true,
	"AssignGroupRole":       true,
	"RemoveGroupRole":       true,
}

func main() {
	input, err := os.ReadFile(*srcFile)
	if err != nil {
		panic(err)
	}

	normalized, err := normalizeAsyncResponses(input)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(*srcFile, normalized, 0644); err != nil {
		panic(err)
	}

	var doc2 openapi2.T
	if err := json.Unmarshal(normalized, &doc2); err != nil {
		panic(err)
	}

	doc3, err := openapi2conv.ToV3(&doc2)
	if err != nil {
		panic(err)
	}

	yml, err := doc3.MarshalYAML()
	if err != nil {
		panic(err)
	}

	output, err := yaml.Marshal(yml)
	if err != nil {
		panic(err)
	}

	if err = os.WriteFile(*dstFile, output, 0644); err != nil {
		panic(err)
	}
}

// normalizeAsyncResponses replaces the generated 200 response with 202 and a
// Location header for asynchronous management mutations.
func normalizeAsyncResponses(input []byte) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(input, &doc); err != nil {
		return nil, err
	}

	paths, _ := doc["paths"].(map[string]any)
	for _, rawPath := range paths {
		pathItem, _ := rawPath.(map[string]any)
		for _, rawOperation := range pathItem {
			operation, _ := rawOperation.(map[string]any)
			operationID, _ := operation["operationId"].(string)
			if !asynchronousOperations[operationID] {
				continue
			}

			responses, _ := operation["responses"].(map[string]any)
			if responses == nil {
				responses = map[string]any{}
				operation["responses"] = responses
			}

			response, _ := responses["200"].(map[string]any)
			if response == nil {
				response = map[string]any{
					"schema": map[string]any{
						"$ref": "#/definitions/v1MutationAccepted",
					},
				}
			}
			delete(responses, "200")

			response["description"] = "Accepted for asynchronous processing."
			response["headers"] = map[string]any{
				"Location": map[string]any{
					"description": "URL of the operation status resource.",
					"type":        "string",
				},
			}
			responses["202"] = response
		}
	}

	return json.MarshalIndent(doc, "", "  ")
}
