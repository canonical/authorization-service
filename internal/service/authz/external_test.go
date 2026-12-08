// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

//go:generate mockgen -source=../../../client/v1/sts/sts_grpc.pb.go -destination=mocks/mock_sts.go -package=authz
//go:generate mockgen -source=../rules/interfaces.go -destination=mocks/mock_rules.go -package=authz
//go:generate mockgen -source=../../integration/openfga/interfaces.go -destination=mocks/mock_openfga_client.go -package=authz
//go:generate mockgen -source=./external.go -destination=mocks/mock_provider.go -package=authz oidcProvider
//go:generate mockgen -source=./metrics.go -destination=mocks/mock_metrics.go -package=authz

package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"github.com/coreos/go-oidc/v3/oidc"
	envoyAuth "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	envoyType "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/model/rules"
	authz "github.com/canonical/authorization-service/internal/service/authz/mocks"
	"github.com/canonical/authorization-service/internal/testutil"
)

func testLoggerExternal(t *testing.T) *slog.Logger {
	t.Helper()
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// debugCapturingLogger is like testutil.CapturingLogger but captures Debug
// level too, so tests can assert a removed Debug line no longer appears.
func debugCapturingLogger(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()
	var buf bytes.Buffer
	handler := logging.NewTraceHandler(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return slog.New(handler), &buf
}

// decodeLogLines decodes every JSON log line captured in buf.
func decodeLogLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("failed to decode log line %q: %v", line, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

// decodeAuthzDecisionLine asserts that exactly one "Authorization decision"
// log line was captured in buf and returns its decoded fields.
func decodeAuthzDecisionLine(t *testing.T, buf *bytes.Buffer) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, entry := range decodeLogLines(t, buf) {
		if entry["msg"] == "Authorization decision" {
			found = append(found, entry)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 \"Authorization decision\" log line, got %d", len(found))
	}
	return found[0]
}

// newTestIDToken creates an *oidc.IDToken with the given claims JSON set via reflection,
// since oidc.IDToken.claims is an unexported field.
func newTestIDToken(t *testing.T, claimsJSON []byte) *oidc.IDToken {
	t.Helper()
	token := &oidc.IDToken{}
	rv := reflect.ValueOf(token).Elem()
	f := rv.FieldByName("claims")
	// Use unsafe to write to an unexported field.
	f = reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem()
	f.Set(reflect.ValueOf(claimsJSON))
	return token
}

// mockBatchCheckRequest is a simple hand-written mock for client.SdkClientBatchCheckRequestInterface
// that allows controlling what Execute() returns without requiring mockgen.
type mockBatchCheckRequest struct {
	response *openfga.BatchCheckResponse
	err      error
	body     *client.ClientBatchCheckRequest
}

func (m *mockBatchCheckRequest) Body(body client.ClientBatchCheckRequest) client.SdkClientBatchCheckRequestInterface {
	b := body
	m.body = &b
	return m
}
func (m *mockBatchCheckRequest) Options(_ client.BatchCheckOptions) client.SdkClientBatchCheckRequestInterface {
	return m
}
func (m *mockBatchCheckRequest) Execute() (*openfga.BatchCheckResponse, error) {
	return m.response, m.err
}
func (m *mockBatchCheckRequest) GetContext() context.Context { return context.Background() }
func (m *mockBatchCheckRequest) GetBody() *client.ClientBatchCheckRequest {
	return m.body
}
func (m *mockBatchCheckRequest) GetOptions() *client.BatchCheckOptions { return nil }

// boolPtr returns a pointer to the given bool — useful when constructing BatchCheckSingleResult.
func boolPtr(b bool) *bool { return &b }

// buildCheckRequest builds a minimal envoy CheckRequest with the given headers, method and path.
func buildCheckRequest(headers map[string]string, method, path string) *envoyAuth.CheckRequest {
	return &envoyAuth.CheckRequest{
		Attributes: &envoyAuth.AttributeContext{
			Request: &envoyAuth.AttributeContext_Request{
				Http: &envoyAuth.AttributeContext_HttpRequest{
					Headers: headers,
					Method:  method,
					Path:    path,
				},
			},
		},
	}
}

// newMockCheckMetrics returns a generated MockMetrics expecting the given
// observer call counts and exactly one terminal RecordCheck. authType is
// matched exactly when provided.
func newMockCheckMetrics(ctrl *gomock.Controller, stsExchanges, resourceMaps, openFGAChecks int, result, reason string, authType ...string) *authz.MockMetrics {
	m := authz.NewMockMetrics(ctrl)
	m.EXPECT().ObserveSTSExchange(gomock.Any(), gomock.Any()).Times(stsExchanges)
	m.EXPECT().ObserveResourceMap(gomock.Any()).Times(resourceMaps)
	m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(openFGAChecks)
	wantAuthType := any(gomock.Any())
	if len(authType) > 0 {
		wantAuthType = authType[0]
	}
	m.EXPECT().RecordCheck(result, reason, wantAuthType, gomock.Any())
	return m
}

// newPermissiveMockMetrics returns a generated MockMetrics that accepts any
// calls, for tests asserting on logs rather than metrics.
func newPermissiveMockMetrics(ctrl *gomock.Controller) *authz.MockMetrics {
	m := authz.NewMockMetrics(ctrl)
	m.EXPECT().RecordCheck(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).AnyTimes()
	m.EXPECT().ObserveSTSExchange(gomock.Any(), gomock.Any()).AnyTimes()
	m.EXPECT().ObserveResourceMap(gomock.Any()).AnyTimes()
	m.EXPECT().ObserveOpenFGACheck(gomock.Any()).AnyTimes()
	return m
}

// --- Check: early-exit paths --------------------------------------------------

// TestExternalAuthzService_Check_NoSubjectEarlyReturn verifies that when the JWT
// does not contain a "sub" claim (or verification fails), the service returns 401
// Unauthorized — no resource mapping or FGA call is made.
func TestExternalAuthzService_Check_NoSubjectEarlyReturn(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	expectedToken := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.e30.fQ9GIVLJmrq7sVyxP7l1q0R-u5Qlm1EL5nqPWlV2Ydg"

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "abc123xyz"}).
		Return(&stsv1.ExchangeResponse{AccessToken: expectedToken, ExpiresIn: 3600}, nil).
		Times(1)

	// Verify fails — no sub extractable.
	mockVerifier.EXPECT().
		Verify(gomock.Any(), expectedToken).
		Return(nil, fmt.Errorf("token does not contain a 'sub' claim")).
		Times(1)

	// Neither resource mapper nor FGA should be called.
	mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=abc123xyz"}, "GET", "/api/resource",
	))

	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Unauthorized {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Unauthorized, deniedResp.Status.Code)
	}
}

func TestExternalAuthzService_Check_NoCookieHeader(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockSTS.EXPECT().ExchangeSession(gomock.Any(), gomock.Any()).Times(0)
	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 0, 0, 0, "deny", "no_credentials", "none")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(map[string]string{}, "GET", "/api"))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Unauthorized {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Unauthorized, deniedResp.Status.Code)
	}
	if deniedResp.Body != "no credentials provided" {
		t.Errorf("expected body %q, got %q", "no credentials provided", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_NoSessionCookie(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockSTS.EXPECT().ExchangeSession(gomock.Any(), gomock.Any()).Times(0)
	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 0, 0, 0, "deny", "no_credentials", "none")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "other-cookie=value123; another=value456"}, "GET", "/api",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Body != "no credentials provided" {
		t.Errorf("expected body %q, got %q", "no credentials provided", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_ExchangeSessionError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	expectedError := errors.New("invalid session")

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "invalid-session"}).
		Return(nil, expectedError).
		Times(1)
	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "sts_exchange_failed")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=invalid-session"}, "GET", "/api",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.PermissionDenied) {
		t.Errorf("expected status code %d, got %d", codes.PermissionDenied, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	if deniedResp.Body != expectedError.Error() {
		t.Errorf("expected body %q, got %q", expectedError.Error(), deniedResp.Body)
	}
}

// --- Check: resource-mapper paths --------------------------------------------

func TestExternalAuthzService_Check_ResourceMapperError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "mysession"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(nil, nil, errors.New("mapping failed")).
		Times(1)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 0, "error", "internal_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=mysession"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	if deniedResp.Body != "internal error during authorization" {
		t.Errorf("expected body %q, got %q", "internal error during authorization", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_NoMatchingRules(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "mysession"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	// Mapper returns empty slice — no matching rule.
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "DELETE", "/api/resource").
		Return([]client.ClientBatchCheckItem{}, nil, nil).
		Times(1)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 0, "deny", "no_rule_matched")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=mysession"}, "DELETE", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	expectedBody := fmt.Sprintf("No authorization rule matched method %s path %s", "DELETE", "/api/resource")
	if deniedResp.Body != expectedBody {
		t.Errorf("expected body %q, got %q", expectedBody, deniedResp.Body)
	}
}

// TestExternalAuthzService_Check_QueryStringStripped verifies that a query string
// in the path is stripped before the resource mapper is consulted.
func TestExternalAuthzService_Check_QueryStringStripped(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	// Mapper must receive path WITHOUT the query string.
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return([]client.ClientBatchCheckItem{}, nil, nil).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 0, "deny", "no_rule_matched")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	// Path contains a query string that should be stripped.
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource?foo=bar&baz=qux",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	// Result is forbidden because no rules matched — but the important assertion is
	// that Map was called with the stripped path (enforced by the gomock expectation above).
	if resp.GetDeniedResponse() == nil {
		t.Error("expected a denied response")
	}
}

// --- Check: OpenFGA batch-check paths ----------------------------------------

func TestExternalAuthzService_Check_FGABatchCheckError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	batchReqMock := &mockBatchCheckRequest{
		response: nil,
		err:      errors.New("fga unavailable"),
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "error", "openfga_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	if deniedResp.Body != "authorization check failed" {
		t.Errorf("expected body %q, got %q", "authorization check failed", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_FGAResultNotOK(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	// Response with nil Result — GetResultOk() returns false.
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: nil},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "error", "openfga_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	if deniedResp.Body != "access denied" {
		t.Errorf("expected body %q, got %q", "access denied", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_FGAResultHasError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	checkErr := openfga.CheckError{Message: openfga.PtrString("model evaluation error")}
	resultMap := map[string]openfga.BatchCheckSingleResult{
		"correlation-1": {Error: &checkErr},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "error", "openfga_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	expectedBody := fmt.Sprintf("access denied for user %s", userSub)
	if deniedResp.Body != expectedBody {
		t.Errorf("expected body %q, got %q", expectedBody, deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_FGAAccessDenied(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"correlation-1": {Allowed: boolPtr(false)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "deny", "openfga_denied")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	expectedBody := fmt.Sprintf("access denied for user %s", userSub)
	if deniedResp.Body != expectedBody {
		t.Errorf("expected body %q, got %q", expectedBody, deniedResp.Body)
	}
}

// --- Check: full success path ------------------------------------------------

// TestExternalAuthzService_Check_FullSuccess exercises the entire happy path:
// valid session cookie → STS exchange → JWT verification → resource mapping →
// OpenFGA batch check returns allowed → 200 with Bearer token.
func TestExternalAuthzService_Check_FullSuccess(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "valid-session"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"correlation-1": {Allowed: boolPtr(true)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "allow", "ok")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected status code %d, got %d", codes.OK, resp.Status.Code)
	}
	okResp := resp.GetOkResponse()
	if okResp == nil {
		t.Fatal("expected OkResponse, got nil")
	}
	if len(okResp.Headers) != 1 {
		t.Fatalf("expected 1 header, got %d", len(okResp.Headers))
	}
	authHeader := okResp.Headers[0].Header
	if authHeader.Key != "authorization" {
		t.Errorf("expected header key 'authorization', got %q", authHeader.Key)
	}
	if authHeader.Value != "Bearer "+accessToken {
		t.Errorf("expected header value %q, got %q", "Bearer "+accessToken, authHeader.Value)
	}
}

// --- Check: "Authorization decision" log line --------------------------------

// TestExternalAuthzService_Check_LogsAuthorizationDecision_Allow mirrors
// TestExternalAuthzService_Check_FullSuccess but asserts on the captured log
// output rather than the response.
func TestExternalAuthzService_Check_LogsAuthorizationDecision_Allow(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "valid-session"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"correlation-1": {Allowed: boolPtr(true)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	logger, buf := testutil.CapturingLogger(t)
	metrics := newPermissiveMockMetrics(ctrl)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, logger, noop.NewTracerProvider().Tracer("test"))

	ctx := logging.ContextWithRequestID(context.Background(), "req-allow-1")
	_, err := svc.Check(ctx, buildCheckRequest(
		map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource?foo=bar",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}

	entry := decodeAuthzDecisionLine(t, buf)
	wantFields := map[string]any{
		"request_id": "req-allow-1",
		"result":     "allow",
		"reason":     "ok",
		"method":     "GET",
		"path":       "/api/resource",
		"subject":    userSub,
		"tenant":     "",
	}
	for field, want := range wantFields {
		if got := entry[field]; got != want {
			t.Errorf("field %q: expected %v, got %v", field, want, got)
		}
	}
	if _, ok := entry["duration_ms"]; !ok {
		t.Error("expected \"duration_ms\" field in log entry")
	}
	if _, ok := entry["error"]; ok {
		t.Errorf("expected no \"error\" field on the success path, got %v", entry["error"])
	}
}

// TestExternalAuthzService_Check_LogsAuthorizationDecision_Deny mirrors
// TestExternalAuthzService_Check_FGAAccessDenied but asserts on the captured
// log output rather than the response.
func TestExternalAuthzService_Check_LogsAuthorizationDecision_Deny(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"correlation-1": {Allowed: boolPtr(false)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
		err:      nil,
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	logger, buf := testutil.CapturingLogger(t)
	metrics := newPermissiveMockMetrics(ctrl)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, logger, noop.NewTracerProvider().Tracer("test"))

	ctx := logging.ContextWithRequestID(context.Background(), "req-deny-1")
	_, err := svc.Check(ctx, buildCheckRequest(
		map[string]string{"cookie": "session_id=s"}, "GET", "/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}

	entry := decodeAuthzDecisionLine(t, buf)
	wantFields := map[string]any{
		"request_id": "req-deny-1",
		"result":     "deny",
		"reason":     "openfga_denied",
		"method":     "GET",
		"path":       "/api/resource",
		"subject":    userSub,
	}
	for field, want := range wantFields {
		if got := entry[field]; got != want {
			t.Errorf("field %q: expected %v, got %v", field, want, got)
		}
	}
	if _, ok := entry["error"]; ok {
		t.Errorf("expected no \"error\" field on the deny path, got %v", entry["error"])
	}
}

// TestExternalAuthzService_Check_LogsAuthorizationDecision_Error mirrors
// TestExternalAuthzService_Check_MissingMatchedRule but asserts on the
// captured log output rather than the response. This is the one internal_error
// branch where check() returns a non-nil error (a nil matchedRule despite
// non-empty tuples is a resourceMapper/rule-data bug, not just a denial),
// which is what makes the "error" field on the log line non-empty.
func TestExternalAuthzService_Check_LogsAuthorizationDecision_Error(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	// Return non-empty tuples but nil matchedRule.
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, nil, nil).
		Times(1)

	logger, buf := testutil.CapturingLogger(t)
	metrics := newPermissiveMockMetrics(ctrl)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, logger, noop.NewTracerProvider().Tracer("test"))

	ctx := logging.ContextWithRequestID(context.Background(), "req-error-1")
	_, err := svc.Check(ctx, buildCheckRequest(
		map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource",
	))
	if err == nil {
		t.Fatal("expected error, got nil")
	}

	entry := decodeAuthzDecisionLine(t, buf)
	wantFields := map[string]any{
		"request_id": "req-error-1",
		"result":     "error",
		"reason":     "internal_error",
		"method":     "GET",
		"path":       "/api/resource",
		"subject":    userSub,
	}
	for field, want := range wantFields {
		if got := entry[field]; got != want {
			t.Errorf("field %q: expected %v, got %v", field, want, got)
		}
	}
	if entry["error"] == nil || entry["error"] == "" {
		t.Errorf("expected non-empty \"error\" field on the error path, got %v", entry["error"])
	}
}

// TestExternalAuthzService_Check_NoDuplicateDebugLogOnExchangeSessionError
// guards against the previously-removed
// "Failed to exchange session cookie" Debug duplicate reappearing on the
// sts_exchange_failed path — internal/integration/sts/client.go already logs
// the same error at Error level with more detail.
func TestExternalAuthzService_Check_NoDuplicateDebugLogOnExchangeSessionError(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "invalid-session"}).
		Return(nil, errors.New("invalid session")).
		Times(1)
	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	logger, buf := debugCapturingLogger(t)
	metrics := newPermissiveMockMetrics(ctrl)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, logger, noop.NewTracerProvider().Tracer("test"))

	_, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=invalid-session"}, "GET", "/api",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}

	for _, entry := range decodeLogLines(t, buf) {
		if entry["msg"] == "Failed to exchange session cookie" {
			t.Fatalf("unexpected duplicate log line %q found: %v", entry["msg"], entry)
		}
	}
	decodeAuthzDecisionLine(t, buf)
}

// --- Check: cookie-parsing edge cases ----------------------------------------

func TestExternalAuthzService_Check_MultipleCookies(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	expectedToken := "test.jwt.token"

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "mysessionvalue"}).
		Return(&stsv1.ExchangeResponse{AccessToken: expectedToken, ExpiresIn: 1800}, nil).
		Times(1)
	// Token verification fails — returns unauthorized.
	mockVerifier.EXPECT().
		Verify(gomock.Any(), expectedToken).
		Return(nil, fmt.Errorf("token does not contain a 'sub' claim")).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "foo=bar; session_id=mysessionvalue; baz=qux"}, "GET", "/api",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_Unauthorized {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Unauthorized, deniedResp.Status.Code)
	}
}

func TestExternalAuthzService_Check_CookieWithSpaces(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	expectedToken := "jwt.with.spaces"

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "spaced-value"}).
		Return(&stsv1.ExchangeResponse{AccessToken: expectedToken, ExpiresIn: 7200}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), expectedToken).
		Return(nil, fmt.Errorf("token does not contain a 'sub' claim")).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "  foo=bar  ;  session_id=spaced-value  ;  baz=qux  "}, "GET", "/api",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
}

// --- Register ----------------------------------------------------------------

func TestExternalAuthzService_Register(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	// Verify the service implements the interface — compile-time check suffices.
	var _ ExternalAuthzServiceInterface = svc
}

// --- Unit tests for helper functions -----------------------------------------

func TestExtractSessionCookie(t *testing.T) {
	tests := []struct {
		name          string
		cookieHeader  string
		expectedValue string
	}{
		{
			name:          "single session cookie",
			cookieHeader:  "session_id=abc123",
			expectedValue: "abc123",
		},
		{
			name:          "session cookie with multiple cookies",
			cookieHeader:  "foo=bar; session_id=xyz789; baz=qux",
			expectedValue: "xyz789",
		},
		{
			name:          "session cookie at start",
			cookieHeader:  "session_id=first; other=value",
			expectedValue: "first",
		},
		{
			name:          "session cookie at end",
			cookieHeader:  "other=value; session_id=last",
			expectedValue: "last",
		},
		{
			name:          "no session cookie",
			cookieHeader:  "foo=bar; baz=qux",
			expectedValue: "",
		},
		{
			name:          "empty cookie header",
			cookieHeader:  "",
			expectedValue: "",
		},
		{
			name:          "session cookie with spaces",
			cookieHeader:  "  session_id=spaced  ",
			expectedValue: "spaced",
		},
		{
			name:          "session cookie with complex value",
			cookieHeader:  "session_id=value-with-dashes_and_underscores.and.dots",
			expectedValue: "value-with-dashes_and_underscores.and.dots",
		},
		{
			name:          "similar cookie name",
			cookieHeader:  "session-id=wrong; session_id=correct",
			expectedValue: "correct",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractSessionCookie(tt.cookieHeader)
			if result != tt.expectedValue {
				t.Errorf("expected %q, got %q", tt.expectedValue, result)
			}
		})
	}
}

func TestSplitCookies(t *testing.T) {
	tests := []struct {
		name          string
		cookieHeader  string
		expectedCount int
		expectedFirst string
	}{
		{
			name:          "single cookie",
			cookieHeader:  "session_id=abc123",
			expectedCount: 1,
			expectedFirst: "session_id=abc123",
		},
		{
			name:          "multiple cookies",
			cookieHeader:  "foo=bar; baz=qux; session_id=xyz",
			expectedCount: 3,
			expectedFirst: "foo=bar",
		},
		{
			name:          "empty string",
			cookieHeader:  "",
			expectedCount: 0,
			expectedFirst: "",
		},
		{
			name:          "cookies with spaces",
			cookieHeader:  "  foo=bar  ;  baz=qux  ",
			expectedCount: 2,
			expectedFirst: "foo=bar",
		},
		{
			name:          "trailing semicolon",
			cookieHeader:  "foo=bar;",
			expectedCount: 1,
			expectedFirst: "foo=bar",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := splitCookies(tt.cookieHeader)
			if len(result) != tt.expectedCount {
				t.Errorf("expected %d cookies, got %d", tt.expectedCount, len(result))
			}
			if len(result) > 0 && tt.expectedFirst != "" && result[0] != tt.expectedFirst {
				t.Errorf("expected first cookie %q, got %q", tt.expectedFirst, result[0])
			}
		})
	}
}

func TestExtractBearerToken(t *testing.T) {
	tests := []struct {
		name       string
		authHeader string
		expected   string
	}{
		{
			name:       "standard bearer token",
			authHeader: "Bearer eyJhbGciOi...",
			expected:   "eyJhbGciOi...",
		},
		{
			name:       "lowercase bearer",
			authHeader: "bearer token-123",
			expected:   "token-123",
		},
		{
			name:       "uppercase bearer",
			authHeader: "BEARER token-456",
			expected:   "token-456",
		},
		{
			name:       "bearer with extra spaces",
			authHeader: "Bearer   token-789   ",
			expected:   "token-789",
		},
		{
			name:       "empty bearer value",
			authHeader: "Bearer ",
			expected:   "",
		},
		{
			name:       "only bearer without space",
			authHeader: "Bearer",
			expected:   "",
		},
		{
			name:       "basic auth header",
			authHeader: "Basic dXNlcjpwYXNz",
			expected:   "",
		},
		{
			name:       "empty string",
			authHeader: "",
			expected:   "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractBearerToken(tt.authHeader)
			if result != tt.expected {
				t.Errorf("extractBearerToken(%q) = %q, want %q", tt.authHeader, result, tt.expected)
			}
		})
	}
}

func TestGetHeader(t *testing.T) {
	headers := map[string]string{
		"Authorization": "Bearer token123",
		"cookie":        "session_id=abc",
		"X-Custom":      "value",
	}

	tests := []struct {
		name     string
		headers  map[string]string
		key      string
		expected string
	}{
		{
			name:     "exact case match",
			headers:  headers,
			key:      "Authorization",
			expected: "Bearer token123",
		},
		{
			name:     "lowercase lookup matching lowercase",
			headers:  headers,
			key:      "cookie",
			expected: "session_id=abc",
		},
		{
			name:     "lowercase lookup matching title case",
			headers:  headers,
			key:      "authorization",
			expected: "Bearer token123",
		},
		{
			name:     "uppercase lookup",
			headers:  headers,
			key:      "COOKIE",
			expected: "session_id=abc",
		},
		{
			name:     "missing header",
			headers:  headers,
			key:      "content-type",
			expected: "",
		},
		{
			name:     "nil headers map",
			headers:  nil,
			key:      "authorization",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := getHeader(tt.headers, tt.key)
			if result != tt.expected {
				t.Errorf("getHeader(%v, %q) = %q, want %q", tt.headers, tt.key, result, tt.expected)
			}
		})
	}
}

func TestUnauthorized(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "standard unauthorized message", body: "Unauthorized access"},
		{name: "no session cookie provided", body: "No session cookie provided"},
		{name: "empty message", body: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := unauthorized(tt.body)
			if resp == nil {
				t.Fatal("unauthorized returned nil")
			}
			if resp.Status.Code != int32(codes.Unauthenticated) {
				t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
			}
			deniedResp := resp.GetDeniedResponse()
			if deniedResp == nil {
				t.Fatal("expected DeniedResponse, got nil")
			}
			if deniedResp.Status.Code != envoyType.StatusCode_Unauthorized {
				t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Unauthorized, deniedResp.Status.Code)
			}
			if deniedResp.Body != tt.body {
				t.Errorf("expected body %q, got %q", tt.body, deniedResp.Body)
			}
		})
	}
}

func TestForbidden(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "standard forbidden message", body: "Access forbidden"},
		{name: "invalid session error", body: "invalid session"},
		{name: "empty message", body: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := forbidden(tt.body)
			if resp == nil {
				t.Fatal("forbidden returned nil")
			}
			if resp.Status.Code != int32(codes.PermissionDenied) {
				t.Errorf("expected status code %d, got %d", codes.PermissionDenied, resp.Status.Code)
			}
			deniedResp := resp.GetDeniedResponse()
			if deniedResp == nil {
				t.Fatal("expected DeniedResponse, got nil")
			}
			if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
				t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
			}
			if deniedResp.Body != tt.body {
				t.Errorf("expected body %q, got %q", tt.body, deniedResp.Body)
			}
		})
	}
}

func TestDenyResponse(t *testing.T) {
	tests := []struct {
		name             string
		body             string
		expectedStatus   envoyType.StatusCode
		expectedGRPCCode codes.Code
	}{
		{name: "unauthorized error", body: "Unauthorized", expectedStatus: envoyType.StatusCode_Unauthorized, expectedGRPCCode: codes.Unauthenticated},
		{name: "forbidden error", body: "Forbidden", expectedStatus: envoyType.StatusCode_Forbidden, expectedGRPCCode: codes.PermissionDenied},
		{name: "bad request error", body: "Bad Request", expectedStatus: envoyType.StatusCode_BadRequest, expectedGRPCCode: codes.InvalidArgument},
		{name: "custom error message", body: "Invalid session", expectedStatus: envoyType.StatusCode_Forbidden, expectedGRPCCode: codes.PermissionDenied},
		{name: "empty message", body: "", expectedStatus: envoyType.StatusCode_Unauthorized, expectedGRPCCode: codes.Unauthenticated},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := denyResponse(tt.body, tt.expectedStatus)
			if resp == nil {
				t.Fatal("denyResponse returned nil")
			}
			if resp.Status.Code != int32(tt.expectedGRPCCode) {
				t.Errorf("expected status code %d, got %d", tt.expectedGRPCCode, resp.Status.Code)
			}
			deniedResp := resp.GetDeniedResponse()
			if deniedResp == nil {
				t.Fatal("expected DeniedResponse, got nil")
			}
			if deniedResp.Status.Code != tt.expectedStatus {
				t.Errorf("expected HTTP status %d, got %d", tt.expectedStatus, deniedResp.Status.Code)
			}
			if deniedResp.Body != tt.body {
				t.Errorf("expected body %q, got %q", tt.body, deniedResp.Body)
			}
		})
	}
}

func TestBadRequest(t *testing.T) {
	resp := badRequest("test error")
	if resp == nil {
		t.Fatal("badRequest returned nil")
	}
	if resp.Status.Code != int32(codes.InvalidArgument) {
		t.Errorf("expected status code %d, got %d", codes.InvalidArgument, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_BadRequest {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_BadRequest, deniedResp.Status.Code)
	}
	if deniedResp.Body != "test error" {
		t.Errorf("expected body %q, got %q", "test error", deniedResp.Body)
	}
}

func TestNewExternalAuthzService(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)
	logger := testLoggerExternal(t)
	tracer := noop.NewTracerProvider().Tracer("test")

	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, logger, tracer)

	if svc == nil {
		t.Fatal("NewExternalAuthzService returned nil")
	}
	if svc.sts == nil {
		t.Error("sts client is nil")
	}
	if svc.logger == nil {
		t.Error("logger is nil")
	}
	if svc.tracer == nil {
		t.Error("tracer is nil")
	}
}

func TestExternalAuthzService_Check_Multitenancy(t *testing.T) {
	tests := []struct {
		name                string
		multitenancyEnabled bool
		claims              map[string]string
		ruleTenant          string
	}{
		{
			name:                "token tenant_id differs from rule tenant",
			multitenancyEnabled: true,
			claims:              map[string]string{"sub": "alice@example.com", "tenant_id": "tenant-b"},
			ruleTenant:          "tenant-a",
		},
		{
			name:                "multitenancy enabled with absent token tenant_id",
			multitenancyEnabled: true,
			claims:              map[string]string{"sub": "alice@example.com"},
			ruleTenant:          "tenant-a",
		},
		{
			name:                "multitenancy disabled",
			multitenancyEnabled: false,
			claims:              map[string]string{"sub": "alice@example.com", "tenant_id": "Canonical"},
			ruleTenant:          "Canonical",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
			mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
			mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
			mockVerifier := authz.NewMockoidcVerifier(ctrl)

			accessToken := "test.access.token"
			userSub := tc.claims["sub"]
			claimsJSON, _ := json.Marshal(tc.claims)
			idToken := newTestIDToken(t, claimsJSON)

			tuples := []client.ClientBatchCheckItem{
				{User: "user:alice", Relation: "reader", Object: "document:1"},
			}

			mockSTS.EXPECT().
				ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "valid-session"}).
				Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
				Times(1)
			mockVerifier.EXPECT().
				Verify(gomock.Any(), accessToken).
				Return(idToken, nil).
				Times(1)
			tenantVal := tc.ruleTenant
			mockResourceMapper.EXPECT().
				Map(gomock.Any(), userSub, "GET", "/api/resource").
				Return(tuples, &rules.RuleWithTuples{Id: "rule-1", Tenant: &tenantVal}, nil).
				Times(1)

			resultMap := map[string]openfga.BatchCheckSingleResult{
				"correlation-1": {Allowed: boolPtr(true)},
			}
			batchReqMock := &mockBatchCheckRequest{
				response: &openfga.BatchCheckResponse{Result: &resultMap},
				err:      nil,
			}

			// BatchCheck is invoked once with the mapped tuples and no Context.
			mockOpenFGA.EXPECT().
				BatchCheck(gomock.Any()).
				Do(func(ctx context.Context) {
					// We can check that the context has been set on tuples
					if len(tuples) != 1 {
						t.Fatalf("expected 1 tuple, got %d", len(tuples))
					}
					if tuples[0].Context == nil {
						t.Fatal("expected Context on tuple but got nil")
					}
					ctxMap := *tuples[0].Context
					if ctxMap["tenant_enabled"] != tc.expectedEnabled {
						t.Errorf("expected tenant_enabled to be %t, got %v", tc.expectedEnabled, ctxMap["tenant_enabled"])
					}
					if ctxMap["user_tenant"] != orgID {
						t.Errorf("expected user_tenant to be %q, got %v", orgID, ctxMap["user_tenant"])
					}
				}).
				Return(batchReqMock).
				Times(1)

			metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "allow", "ok")
			svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, tc.multitenancyEnabled, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

			resp, err := svc.Check(context.Background(), buildCheckRequest(
				map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource",
			))
			if err != nil {
				t.Fatalf("Check failed: %v", err)
			}
			if resp.Status.Code != int32(codes.OK) {
				t.Errorf("expected status code %d, got %d", codes.OK, resp.Status.Code)
			}
			reqBody := batchReqMock.GetBody()
			if reqBody == nil || len(reqBody.Checks) != 1 {
				t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
			}
			if reqBody.Checks[0].Context != nil {
				t.Errorf("expected nil Context on BatchCheck item, got %#v", reqBody.Checks[0].Context)
			}
		})
	}
}

func TestExternalAuthzService_Check_Multitenancy_MissingTenant(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub, "tenant_id": "Canonical"})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	// Return matched rule with nil/empty tenant
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-1", Tenant: nil}, nil).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 0, "error", "internal_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, true, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource",
	))

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if resp != nil {
		t.Errorf("expected nil response, got %v", resp)
	}
}

func TestExternalAuthzService_Check_MissingMatchedRule(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "test.access.token"
	userSub := "alice@example.com"
	claimsJSON, _ := json.Marshal(map[string]string{"sub": userSub, "tenant_id": "Canonical"})
	idToken := newTestIDToken(t, claimsJSON)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:alice", Relation: "reader", Object: "document:1"},
	}

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), gomock.Any()).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(idToken, nil).
		Times(1)
	// Return non-empty tuples but nil matchedRule
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/resource").
		Return(tuples, nil, nil).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 0, "error", "internal_error")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=valid-session"}, "GET", "/api/resource",
	))

	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "no matching rule found") {
		t.Errorf("expected error message to contain 'no matching rule found', got %v", err)
	}
	if resp != nil {
		t.Errorf("expected nil response, got %v", resp)
	}
}

// --- Dual Authentication & Machine Token (M2M) Tests -------------------------

func TestExternalAuthzService_Check_ConflictingCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	// Neither STS nor verifiers should be invoked when credentials conflict
	mockSTS.EXPECT().ExchangeSession(gomock.Any(), gomock.Any()).Times(0)
	mockSTS.EXPECT().ExchangeToken(gomock.Any(), gomock.Any()).Times(0)
	mockVerifier.EXPECT().Verify(gomock.Any(), gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 0, 0, 0, "deny", "conflicting_credentials", "none")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{
			"cookie":        "session_id=user-session-123",
			"authorization": "Bearer hydra-machine-token-456",
		},
		"GET",
		"/api/data",
	))

	if err != nil {
		t.Fatalf("Check returned unexpected error: %v", err)
	}
	if resp.Status.Code != int32(codes.InvalidArgument) {
		t.Errorf("expected gRPC status code %d (InvalidArgument), got %d", codes.InvalidArgument, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp == nil {
		t.Fatal("expected DeniedResponse, got nil")
	}
	if deniedResp.Status.Code != envoyType.StatusCode_BadRequest {
		t.Errorf("expected HTTP status %d (BadRequest), got %d", envoyType.StatusCode_BadRequest, deniedResp.Status.Code)
	}
	if deniedResp.Body != "conflicting credentials provided" {
		t.Errorf("expected body %q, got %q", "conflicting credentials provided", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_MachineBearerToken_Success(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "raw-bearer-token"
	stsAccessToken := "sts-internal-jwt"
	clientID := "m2m-service-client-id"

	// 1. STS ExchangeToken exchanges raw bearer token for internal STS JWT (delegated validation)
	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(&stsv1.ExchangeResponse{AccessToken: stsAccessToken, ExpiresIn: 3600}, nil).
		Times(1)

	// 2. Verifier parses STS JWT claims
	claimsJSON, _ := json.Marshal(map[string]string{"sub": clientID, "tenant_id": "Canonical"})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), stsAccessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	// 3. Resource mapper maps client ID to OpenFGA check tuples (subject formatted as user:<client_id>)
	mappedTuples := []client.ClientBatchCheckItem{
		{User: "user:" + clientID, Relation: "viewer", Object: "resource:api-data"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), clientID, "GET", "/api/data").
		Return(mappedTuples, &rules.RuleWithTuples{Id: "rule-123"}, nil).
		Times(1)

	// 4. OpenFGA evaluates tuples
	batchCheckResult := openfga.BatchCheckResponse{
		Result: &map[string]openfga.BatchCheckSingleResult{
			"0": {Allowed: boolPtr(true)},
		},
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(&mockBatchCheckRequest{response: &batchCheckResult, err: nil}).
		Times(1)

	metrics := authz.NewMockMetrics(ctrl)
	metrics.EXPECT().ObserveSTSExchange("token", gomock.Any()).Times(1)
	metrics.EXPECT().ObserveResourceMap(gomock.Any()).Times(1)
	metrics.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
	metrics.EXPECT().RecordCheck("allow", "ok", "client_credentials", gomock.Any()).Times(1)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer " + rawBearerToken},
		"GET",
		"/api/data",
	))

	if err != nil {
		t.Fatalf("Check returned error: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected status code %d (OK), got %d", codes.OK, resp.Status.Code)
	}

	// Verify internal STS JWT is injected into Envoy OkResponse
	okResp := resp.GetOkResponse()
	if okResp == nil {
		t.Fatal("expected OkResponse, got nil")
	}
	if len(okResp.Headers) != 1 {
		t.Fatalf("expected 1 header, got %d", len(okResp.Headers))
	}
	if okResp.Headers[0].Header.Key != "authorization" {
		t.Errorf("expected header key 'authorization', got %q", okResp.Headers[0].Header.Key)
	}
	expectedAuthHeader := "Bearer " + stsAccessToken
	if okResp.Headers[0].Header.Value != expectedAuthHeader {
		t.Errorf("expected header value %q, got %q", expectedAuthHeader, okResp.Headers[0].Header.Value)
	}

}

func TestExternalAuthzService_Check_MachineBearerToken_STSExchangeFailed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "valid-bearer-token"

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(nil, errors.New("sts unavailable")).
		Times(1)

	metrics := authz.NewMockMetrics(ctrl)
	metrics.EXPECT().ObserveSTSExchange("token", gomock.Any()).Times(1)
	metrics.EXPECT().RecordCheck("deny", "sts_exchange_failed", "client_credentials", gomock.Any()).Times(1)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer " + rawBearerToken},
		"GET",
		"/api/data",
	))

	if err != nil {
		t.Fatalf("Check returned unexpected error: %v", err)
	}
	if resp.Status.Code != int32(codes.PermissionDenied) {
		t.Errorf("expected status code %d (PermissionDenied), got %d", codes.PermissionDenied, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d (Forbidden), got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
	if deniedResp.Body != "sts unavailable" {
		t.Errorf("expected body %q, got %q", "sts unavailable", deniedResp.Body)
	}
}

func TestExternalAuthzService_Check_MachineBearerToken_InvalidSTSJWT(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "valid-bearer-token"
	stsAccessToken := "sts-token-without-sub"

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(&stsv1.ExchangeResponse{AccessToken: stsAccessToken}, nil).
		Times(1)

	// STS JWT verification fails or returns no sub
	mockVerifier.EXPECT().
		Verify(gomock.Any(), stsAccessToken).
		Return(newTestIDToken(t, []byte(`{}`)), nil).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid", "client_credentials")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer " + rawBearerToken},
		"GET",
		"/api/data",
	))

	if err != nil {
		t.Fatalf("Check returned unexpected error: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected status code %d, got %d", codes.Unauthenticated, resp.Status.Code)
	}
}

func TestExternalAuthzService_Check_MachineBearerToken_OpenFGADenied(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "valid-bearer-token"
	stsAccessToken := "sts-jwt"
	clientID := "unauthorized-client"

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(&stsv1.ExchangeResponse{AccessToken: stsAccessToken}, nil).
		Times(1)

	claimsJSON, _ := json.Marshal(map[string]string{"sub": clientID})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), stsAccessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	mockResourceMapper.EXPECT().
		Map(gomock.Any(), clientID, "POST", "/api/restricted").
		Return([]client.ClientBatchCheckItem{
			{User: "user:" + clientID, Relation: "editor", Object: "resource:restricted"},
		}, &rules.RuleWithTuples{Id: "rule-admin"}, nil).
		Times(1)

	// OpenFGA check denies access
	batchCheckResult := openfga.BatchCheckResponse{
		Result: &map[string]openfga.BatchCheckSingleResult{
			"0": {Allowed: boolPtr(false)},
		},
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(&mockBatchCheckRequest{response: &batchCheckResult, err: nil}).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "deny", "openfga_denied", "client_credentials")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer " + rawBearerToken},
		"POST",
		"/api/restricted",
	))

	if err != nil {
		t.Fatalf("Check returned unexpected error: %v", err)
	}
	if resp.Status.Code != int32(codes.PermissionDenied) {
		t.Errorf("expected status code %d (PermissionDenied), got %d", codes.PermissionDenied, resp.Status.Code)
	}
	deniedResp := resp.GetDeniedResponse()
	if deniedResp.Status.Code != envoyType.StatusCode_Forbidden {
		t.Errorf("expected HTTP status %d, got %d", envoyType.StatusCode_Forbidden, deniedResp.Status.Code)
	}
}

func TestExternalAuthzService_Check_MachineBearerToken_CaseInsensitiveAuthorizationHeader(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "case-test-token"
	stsAccessToken := "sts-jwt-case"
	clientID := "case-client"

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(&stsv1.ExchangeResponse{AccessToken: stsAccessToken}, nil).
		Times(1)

	claimsJSON, _ := json.Marshal(map[string]string{"sub": clientID})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), stsAccessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	mockResourceMapper.EXPECT().
		Map(gomock.Any(), clientID, "GET", "/api/data").
		Return([]client.ClientBatchCheckItem{
			{User: "user:" + clientID, Relation: "viewer", Object: "resource:api-data"},
		}, &rules.RuleWithTuples{Id: "rule-case"}, nil).
		Times(1)

	batchCheckResult := openfga.BatchCheckResponse{
		Result: &map[string]openfga.BatchCheckSingleResult{
			"0": {Allowed: boolPtr(true)},
		},
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(&mockBatchCheckRequest{response: &batchCheckResult, err: nil}).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "allow", "ok", "client_credentials")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	// Note uppercase "AUTHORIZATION" and lowercase "bearer "
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"AUTHORIZATION": "bearer " + rawBearerToken},
		"GET",
		"/api/data",
	))

	if err != nil {
		t.Fatalf("Check returned error: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected status code %d, got %d", codes.OK, resp.Status.Code)
	}
}

func TestExternalAuthzService_Check_LogsAuthorizationDecision_ClientCredentials(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawBearerToken := "bearer-token-log-test"
	stsAccessToken := "sts-jwt-log"
	clientID := "logged-m2m-client"

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: rawBearerToken}).
		Return(&stsv1.ExchangeResponse{AccessToken: stsAccessToken}, nil).
		Times(1)

	claimsJSON, _ := json.Marshal(map[string]string{"sub": clientID, "tenant_id": "my-tenant"})
	mockVerifier.EXPECT().
		Verify(gomock.Any(), stsAccessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tenantStr := "my-tenant"
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), clientID, "GET", "/api/resource").
		Return([]client.ClientBatchCheckItem{
			{User: "user:" + clientID, Relation: "viewer", Object: "resource:1"},
		}, &rules.RuleWithTuples{Id: "rule-1", Tenant: &tenantStr}, nil).
		Times(1)

	batchCheckResult := openfga.BatchCheckResponse{
		Result: &map[string]openfga.BatchCheckSingleResult{
			"0": {Allowed: boolPtr(true)},
		},
	}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(&mockBatchCheckRequest{response: &batchCheckResult, err: nil}).
		Times(1)

	logger, buf := debugCapturingLogger(t)
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, true, nil, logger, noop.NewTracerProvider().Tracer("test"))

	_, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer " + rawBearerToken},
		"GET",
		"/api/resource",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}

	entry := decodeAuthzDecisionLine(t, buf)
	if entry["auth_type"] != "client_credentials" {
		t.Errorf("log auth_type = %v, want %q", entry["auth_type"], "client_credentials")
	}
	if entry["subject"] != clientID {
		t.Errorf("log subject = %v, want %q", entry["subject"], clientID)
	}
	if entry["tenant"] != "my-tenant" {
		t.Errorf("log tenant = %v, want %q", entry["tenant"], "my-tenant")
	}
	if entry["result"] != "allow" {
		t.Errorf("log result = %v, want %q", entry["result"], "allow")
	}
}

// --- Contextual Groups (sts.v1.TokenClaims) Tests -----------------------------

func TestExternalAuthzService_Check_ContextualGroups(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "sts.jwt.groups"
	userSub := "u-alice-123"
	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":          userSub,
		"tenant_id":    "canonical",
		"groups":       []string{"g-eng", "", "g-ops", "g-eng"},
		"future_claim": "ignored",
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-1"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:" + userSub, Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
		{User: "user:" + userSub, Relation: "can_edit", Object: "generic-asset:2", CorrelationId: "1"},
	}
	tenant := "canonical"
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets", Tenant: &tenant}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"0": {Allowed: boolPtr(true)},
		"1": {Allowed: boolPtr(true)},
	}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "allow", "ok", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, true, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-1"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected status OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != len(tuples) {
		t.Fatalf("expected captured BatchCheck body with %d checks, got %#v", len(tuples), reqBody)
	}
	wantContextual := []client.ClientContextualTupleKey{
		{User: "user:" + userSub, Relation: "member", Object: "group:g-eng"},
		{User: "user:" + userSub, Relation: "member", Object: "group:g-ops"},
	}
	for i, chk := range reqBody.Checks {
		if chk.Context != nil {
			t.Errorf("Checks[%d].Context = %#v, want nil", i, chk.Context)
		}
		if !reflect.DeepEqual(chk.ContextualTuples, wantContextual) {
			t.Errorf("Checks[%d].ContextualTuples = %#v, want %#v", i, chk.ContextualTuples, wantContextual)
		}
	}
}

func TestExternalAuthzService_Check_NoGroupsOmitsContextualTuples(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	accessToken := "sts.jwt.no-groups"
	userSub := "u-bob-456"
	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":    userSub,
		"groups": []string{},
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-2"}).
		Return(&stsv1.ExchangeResponse{AccessToken: accessToken}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), accessToken).
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:" + userSub, Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), userSub, "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-2"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected status OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	if reqBody.Checks[0].ContextualTuples != nil {
		t.Errorf("expected nil ContextualTuples, got %#v", reqBody.Checks[0].ContextualTuples)
	}
}

func TestExternalAuthzService_Check_InvalidGroupsDeniedBeforeOpenFGA(t *testing.T) {
	excessGroups := make([]string, 101)
	for i := range excessGroups {
		excessGroups[i] = fmt.Sprintf("g-%03d", i)
	}

	tests := []struct {
		name   string
		groups []string
	}{
		{name: "contains hash", groups: []string{"g-eng#member"}},
		{name: "contains colon", groups: []string{"g:eng"}},
		{name: "wildcard star", groups: []string{"*"}},
		{name: "contains space", groups: []string{"g eng"}},
		{name: "contains control char", groups: []string{"g\x00eng"}},
		{name: "whitespace only", groups: []string{"   "}},
		{name: "exceeds 250 bytes", groups: []string{strings.Repeat("a", 251)}},
		{name: "exceeds 100 unique groups", groups: excessGroups},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
			mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
			mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
			mockVerifier := authz.NewMockoidcVerifier(ctrl)

			claimsJSON, _ := json.Marshal(map[string]any{
				"sub":    "u-alice",
				"groups": tc.groups,
			})

			mockSTS.EXPECT().
				ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-bad"}).
				Return(&stsv1.ExchangeResponse{AccessToken: "jwt-bad"}, nil).
				Times(1)
			mockVerifier.EXPECT().
				Verify(gomock.Any(), "jwt-bad").
				Return(newTestIDToken(t, claimsJSON), nil).
				Times(1)
			mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
			mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

			metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "invalid_groups_claim", "cookie")
			svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

			resp, err := svc.Check(context.Background(), buildCheckRequest(
				map[string]string{"cookie": "session_id=sess-bad"}, "GET", "/api/assets",
			))
			if err != nil {
				t.Fatalf("Check returned error: %v", err)
			}
			if resp.Status.Code != int32(codes.PermissionDenied) {
				t.Errorf("expected PermissionDenied, got %d", resp.Status.Code)
			}
			if denied := resp.GetDeniedResponse(); denied == nil || denied.GetStatus().GetCode() != envoyType.StatusCode_Forbidden {
				t.Errorf("expected HTTP 403 Forbidden, got %#v", denied)
			}
		})
	}
}

func TestExternalAuthzService_Check_Exactly100GroupsAllowed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	groups := make([]string, 100)
	for i := range groups {
		groups[i] = fmt.Sprintf("g-%03d", i)
	}
	// Append a duplicate to confirm deduplication happens before the 100-item cap.
	groups = append(groups, "g-000")

	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":    "u-alice",
		"groups": groups,
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-100"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-100"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-100").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:u-alice", Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "u-alice", "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-100"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	if len(reqBody.Checks[0].ContextualTuples) != 100 {
		t.Errorf("expected 100 deduplicated ContextualTuples, got %d", len(reqBody.Checks[0].ContextualTuples))
	}
}

func TestExternalAuthzService_Check_AllEmptyGroupsOmitsContextualTuples(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":    "u-empty",
		"groups": []string{"", ""},
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-empty"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-empty"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-empty").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:u-empty", Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "u-empty", "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-empty"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	if reqBody.Checks[0].ContextualTuples != nil {
		t.Errorf("expected nil ContextualTuples, got %#v", reqBody.Checks[0].ContextualTuples)
	}
}

func TestExternalAuthzService_Check_RFC7519ArrayAudAndFractionalIat(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	claimsJSON := []byte(`{
		"sub": "u-rfc",
		"aud": ["internal-services", "secondary"],
		"iat": 1700000000.5,
		"exp": 1700003600.25,
		"tenant_id": "canonical",
		"groups": ["g-eng"]
	}`)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-rfc"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-rfc"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-rfc").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:u-rfc", Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	tenant := "canonical"
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "u-rfc", "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets", Tenant: &tenant}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, true, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-rfc"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	want := []client.ClientContextualTupleKey{
		{User: "user:u-rfc", Relation: "member", Object: "group:g-eng"},
	}
	if !reflect.DeepEqual(reqBody.Checks[0].ContextualTuples, want) {
		t.Errorf("ContextualTuples = %#v, want %#v", reqBody.Checks[0].ContextualTuples, want)
	}
}

func TestExternalAuthzService_Check_InvalidGroupsJSONTypeDenied(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-badtype"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-badtype"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-badtype").
		Return(newTestIDToken(t, []byte(`{"sub":"u-1","groups":"not-an-array"}`)), nil).
		Times(1)
	mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	logger, buf := debugCapturingLogger(t)
	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, logger, noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-badtype"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected Unauthenticated, got %d", resp.Status.Code)
	}
	if strings.Contains(buf.String(), "not-an-array") {
		t.Errorf("expected raw claim value not to be logged, got %s", buf.String())
	}
}

func TestExternalAuthzService_Check_MachineBearerToken_WithGroups(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	clientID := "svc-worker"
	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":       clientID,
		"client_id": clientID,
		"groups":    []string{"g-service"},
	})

	mockSTS.EXPECT().
		ExchangeToken(gomock.Any(), &stsv1.ExchangeTokenRequest{Token: "raw-m2m"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "sts-m2m"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "sts-m2m").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:" + clientID, Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), clientID, "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"authorization": "Bearer raw-m2m"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	want := []client.ClientContextualTupleKey{
		{User: "user:" + clientID, Relation: "member", Object: "group:g-service"},
	}
	if !reflect.DeepEqual(reqBody.Checks[0].ContextualTuples, want) {
		t.Errorf("ContextualTuples = %#v, want %#v", reqBody.Checks[0].ContextualTuples, want)
	}
}

func TestExternalAuthzService_Check_GroupIDMaxBoundaryAccepted(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	maxID := strings.Repeat("a", 250)
	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":    "u-boundary",
		"groups": []string{maxID},
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-250"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-250"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-250").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)

	tuples := []client.ClientBatchCheckItem{
		{User: "user:u-boundary", Relation: "can_view", Object: "generic-asset:1", CorrelationId: "0"},
	}
	mockResourceMapper.EXPECT().
		Map(gomock.Any(), "u-boundary", "GET", "/api/assets").
		Return(tuples, &rules.RuleWithTuples{Id: "rule-assets"}, nil).
		Times(1)

	resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
	batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
	mockOpenFGA.EXPECT().
		BatchCheck(gomock.Any()).
		Return(batchReqMock).
		Times(1)

	metrics := newMockCheckMetrics(ctrl, 1, 1, 1, "allow", "ok", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-250"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.OK) {
		t.Errorf("expected OK, got %d", resp.Status.Code)
	}
	reqBody := batchReqMock.GetBody()
	if reqBody == nil || len(reqBody.Checks) != 1 {
		t.Fatalf("expected captured BatchCheck body with 1 check, got %#v", reqBody)
	}
	if reqBody.Checks[0].Context != nil {
		t.Errorf("expected nil Context, got %#v", reqBody.Checks[0].Context)
	}
	want := []client.ClientContextualTupleKey{
		{User: "user:u-boundary", Relation: "member", Object: "group:" + maxID},
	}
	if !reflect.DeepEqual(reqBody.Checks[0].ContextualTuples, want) {
		t.Errorf("ContextualTuples = %#v, want %#v", reqBody.Checks[0].ContextualTuples, want)
	}
}

func TestExternalAuthzService_Check_InvalidGroupsLogsWarnWithSubjectAndRedactsGroup(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	claimsJSON, _ := json.Marshal(map[string]any{
		"sub":       "u-alice",
		"tenant_id": "canonical",
		"groups":    []string{"Cloud Admins"},
	})

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-warn"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-warn"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-warn").
		Return(newTestIDToken(t, claimsJSON), nil).
		Times(1)
	mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	logger, buf := testutil.CapturingLogger(t)
	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "invalid_groups_claim", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, true, metrics, logger, noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-warn"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.PermissionDenied) {
		t.Errorf("expected PermissionDenied, got %d", resp.Status.Code)
	}
	if strings.Contains(buf.String(), "Cloud Admins") {
		t.Errorf("expected raw group name to be redacted from logs, got %s", buf.String())
	}
	entries := decodeLogLines(t, buf)
	var sawWarn, sawDecision bool
	for _, e := range entries {
		if e["msg"] == "Invalid groups claim in STS JWT" && e["level"] == "WARN" {
			sawWarn = true
			if e["subject"] != "u-alice" || e["tenant"] != "canonical" {
				t.Errorf("unexpected warn attributes: %+v", e)
			}
		}
		if e["msg"] == "Authorization decision" && e["reason"] == "invalid_groups_claim" && e["subject"] == "u-alice" && e["tenant"] == "canonical" {
			sawDecision = true
		}
	}
	if !sawWarn || !sawDecision {
		t.Errorf("expected both WARN log and Authorization decision log with subject/tenant, got %+v", entries)
	}
}

func TestExternalAuthzService_Check_DuplicateJSONKeyRejectedWithRFC7519Claims(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	rawDup := []byte(`{"sub":"u-1","aud":["internal"],"groups":["g-safe"],"groups":["g-other"]}`)
	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-dup"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-dup"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-dup").
		Return(newTestIDToken(t, rawDup), nil).
		Times(1)
	mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-dup"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected Unauthenticated on duplicate key, got %d", resp.Status.Code)
	}
}

func TestExternalAuthzService_Check_EmptySubClaimDenied(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockSTS := authz.NewMockSecurityTokenServiceClient(ctrl)
	mockResourceMapper := authz.NewMockResourceMapperInterface(ctrl)
	mockOpenFGA := authz.NewMockOpenFGAClientInterface(ctrl)
	mockVerifier := authz.NewMockoidcVerifier(ctrl)

	mockSTS.EXPECT().
		ExchangeSession(gomock.Any(), &stsv1.ExchangeRequest{SessionCookie: "sess-nosub"}).
		Return(&stsv1.ExchangeResponse{AccessToken: "jwt-nosub"}, nil).
		Times(1)
	mockVerifier.EXPECT().
		Verify(gomock.Any(), "jwt-nosub").
		Return(newTestIDToken(t, []byte(`{"sub":"","tenant_id":"canonical"}`)), nil).
		Times(1)
	mockResourceMapper.EXPECT().Map(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Times(0)
	mockOpenFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)

	metrics := newMockCheckMetrics(ctrl, 1, 0, 0, "deny", "jwt_invalid", "cookie")
	svc := NewExternalAuthzService(mockVerifier, mockSTS, mockResourceMapper, mockOpenFGA, false, metrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.Check(context.Background(), buildCheckRequest(
		map[string]string{"cookie": "session_id=sess-nosub"}, "GET", "/api/assets",
	))
	if err != nil {
		t.Fatalf("Check failed: %v", err)
	}
	if resp.Status.Code != int32(codes.Unauthenticated) {
		t.Errorf("expected Unauthenticated on empty sub, got %d", resp.Status.Code)
	}
}
