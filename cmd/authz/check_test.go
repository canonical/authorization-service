// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"bytes"
	"context"
	"testing"
	"time"

	authv3 "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
)

func TestBuildCheckRequest(t *testing.T) {
	t.Run("cookie only", func(t *testing.T) {
		req, err := buildCheckRequest("GET", "/api/test", "example.com", "session_id=abc", "")
		require.NoError(t, err)
		headers := req.GetAttributes().GetRequest().GetHttp().GetHeaders()
		assert.Equal(t, "session_id=abc", headers["cookie"])
		assert.NotContains(t, headers, "authorization")
	})

	t.Run("token only", func(t *testing.T) {
		req, err := buildCheckRequest("POST", "/api/test", "example.com", "", "raw-token-123")
		require.NoError(t, err)
		headers := req.GetAttributes().GetRequest().GetHttp().GetHeaders()
		assert.Equal(t, "Bearer raw-token-123", headers["authorization"])
		assert.NotContains(t, headers, "cookie")
	})

	t.Run("both cookie and token sent without precedence", func(t *testing.T) {
		req, err := buildCheckRequest("GET", "/api/test", "example.com", "session_id=abc", "raw-token-123")
		require.NoError(t, err)
		headers := req.GetAttributes().GetRequest().GetHttp().GetHeaders()
		assert.Equal(t, "session_id=abc", headers["cookie"])
		assert.Equal(t, "Bearer raw-token-123", headers["authorization"])
	})

	t.Run("missing or whitespace credentials fail", func(t *testing.T) {
		_, err := buildCheckRequest("GET", "/api/test", "example.com", "  ", " \t ")
		require.ErrorContains(t, err, "at least one of --cookie or --token")
	})
}

func TestFormatCheckResponse_RedactsCredentialsAndHandlesShapes(t *testing.T) {
	t.Run("allowed response redacts authorization and cookie headers", func(t *testing.T) {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)

		resp := &authv3.CheckResponse{
			Status: &statuspb.Status{Code: 0, Message: "OK"},
			HttpResponse: &authv3.CheckResponse_OkResponse{
				OkResponse: &authv3.OkHttpResponse{
					Headers: []*corev3.HeaderValueOption{
						{Header: &corev3.HeaderValue{Key: "Authorization", Value: "Bearer secret-jwt"}},
						{Header: &corev3.HeaderValue{Key: "X-Custom", Value: "visible"}},
					},
				},
			},
		}

		require.NoError(t, formatCheckResponse(cmd, resp))
		assert.NotContains(t, out.String(), "secret-jwt")
		assert.Contains(t, out.String(), "Authorization: [redacted]")
		assert.Contains(t, out.String(), "X-Custom: visible")
	})

	t.Run("denied response renders status and body", func(t *testing.T) {
		cmd := &cobra.Command{}
		var out bytes.Buffer
		cmd.SetOut(&out)

		resp := &authv3.CheckResponse{
			Status: &statuspb.Status{Code: 3},
			HttpResponse: &authv3.CheckResponse_DeniedResponse{
				DeniedResponse: &authv3.DeniedHttpResponse{
					Status: &typev3.HttpStatus{Code: typev3.StatusCode_BadRequest},
					Body:   "conflicting credentials",
				},
			},
		}

		require.NoError(t, formatCheckResponse(cmd, resp))
		assert.Contains(t, out.String(), "Request DENIED")
		assert.Contains(t, out.String(), "400 (BadRequest)")
		assert.Contains(t, out.String(), "conflicting credentials")
	})

	t.Run("nil response returns error instead of panicking", func(t *testing.T) {
		require.ErrorContains(t, formatCheckResponse(&cobra.Command{}, nil), "nil check response")
	})
}

func TestRunCheck_MissingCredentialsFailsBeforeConfigOrBackends(t *testing.T) {
	oldCookie, oldToken := checkCookie, checkToken
	t.Cleanup(func() { checkCookie, checkToken = oldCookie, oldToken })
	checkCookie, checkToken = "", "  "

	err := runCheck(checkCmd, nil)
	require.ErrorContains(t, err, "at least one of --cookie or --token")
}

func TestRunCheck_CancelledContextFailsFast(t *testing.T) {
	oldCookie, oldToken := checkCookie, checkToken
	t.Cleanup(func() { checkCookie, checkToken = oldCookie, oldToken })
	checkCookie, checkToken = "", "token-value"

	t.Setenv("OPENFGA_STORE_ID", "01J00000000000000000000000")
	t.Setenv("OPENFGA_AUTHORIZATION_MODEL_ID", "01J00000000000000000000001")
	t.Setenv("OPENFGA_API_KEY", "key")
	t.Setenv("EXTAUTHZ_JWK_SET_URL", "http://localhost:8080/jwks.json")
	t.Setenv("KAFKA_BROKERS", "")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	checkCmd.SetContext(ctx)
	t.Cleanup(func() { checkCmd.SetContext(context.Background()) })

	start := time.Now()
	err := runCheck(checkCmd, nil)
	require.Error(t, err)
	assert.Less(t, time.Since(start), 2*time.Second)
}
