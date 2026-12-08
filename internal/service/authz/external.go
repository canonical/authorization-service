// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	envoyAuth "github.com/envoyproxy/go-control-plane/envoy/service/auth/v3"
	envoyType "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"github.com/openfga/go-sdk/client"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/protobuf/encoding/protojson"

	stsv1 "github.com/canonical/authorization-service/client/v1/sts"
	"github.com/canonical/authorization-service/internal/integration/openfga"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/service/rules"
)

const (
	sessionCookieName             = "session_id"
	sessionCookieNamePrefix       = sessionCookieName + "="
	sessionCookieNamePrefixLength = len(sessionCookieNamePrefix)
	maxContextualGroups           = 100
	maxGroupIDLength              = 250 // "group:" (6 bytes) + 250 <= OpenFGA 256-byte object limit
)

type ExternalAuthzServiceInterface interface {
	Register(grpcServer *grpc.Server)
	Check(ctx context.Context, req *envoyAuth.CheckRequest) (*envoyAuth.CheckResponse, error)
}

type oidcVerifier interface {
	Verify(ctx context.Context, token string) (*oidc.IDToken, error)
}

// OidcVerifier is the exported interface alias for OIDC IDToken verification.
type OidcVerifier = oidcVerifier

// Compile-time check to ensure ExternalAuthzService implements ExternalAuthzServiceInterface
var _ ExternalAuthzServiceInterface = (*ExternalAuthzService)(nil)

type ExternalAuthzService struct {
	envoyAuth.UnimplementedAuthorizationServer

	verifier            oidcVerifier
	sts                 stsv1.SecurityTokenServiceClient
	resourceMapper      rules.ResourceMapperInterface
	fga                 openfga.OpenFGAClientInterface
	multitenancyEnabled bool
	metrics             Metrics

	logger *slog.Logger
	tracer trace.Tracer
}

// NewExternalAuthzService constructs an ExternalAuthzService. If metrics is
// nil a no-op is used.
func NewExternalAuthzService(
	verifier oidcVerifier,
	sts stsv1.SecurityTokenServiceClient,
	resourceMapper rules.ResourceMapperInterface,
	fga openfga.OpenFGAClientInterface,
	multitenancyEnabled bool,
	metrics Metrics,
	logger *slog.Logger,
	tracer trace.Tracer,
) *ExternalAuthzService {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &ExternalAuthzService{
		verifier:            verifier,
		sts:                 sts,
		resourceMapper:      resourceMapper,
		fga:                 fga,
		multitenancyEnabled: multitenancyEnabled,
		metrics:             metrics,
		logger:              logger,
		tracer:              tracer,
	}
}

// Register registers the service with the gRPC server
func (s *ExternalAuthzService) Register(grpcServer *grpc.Server) {
	envoyAuth.RegisterAuthorizationServer(grpcServer, s)
}

func (s *ExternalAuthzService) Check(ctx context.Context, req *envoyAuth.CheckRequest) (*envoyAuth.CheckResponse, error) {
	ctx, span := s.tracer.Start(ctx, "authz.ExternalAuthzService.Check")
	defer span.End()

	httpReq := req.GetAttributes().GetRequest().GetHttp()
	method := httpReq.GetMethod()
	path := httpReq.GetPath()
	if idx := strings.Index(path, "?"); idx != -1 {
		path = path[:idx]
	}

	start := time.Now()
	resp, outcome, err := s.check(ctx, req)
	duration := time.Since(start)
	s.metrics.RecordCheck(outcome.result, outcome.reason, outcome.authType, duration)

	args := []any{
		"request_id", logging.RequestIDFromContext(ctx),
		"result", outcome.result,
		"reason", outcome.reason,
		"auth_type", outcome.authType,
		"method", method,
		"path", path,
		"subject", outcome.subject,
		"tenant", outcome.tenant,
		"duration_ms", duration.Milliseconds(),
	}
	if err != nil {
		args = append(args, "error", err)
	}
	s.logger.InfoContext(ctx, "Authorization decision", args...)

	return resp, err
}

// checkOutcome carries the result of check() beyond the envoy
// response/error pair: result/reason (used for metrics, at fixed
// cardinality) and subject/tenant (used for the "Authorization decision"
// log line emitted once by Check).
type checkOutcome struct {
	result   string
	reason   string
	authType string
	subject  string
	tenant   string
}

// check performs the actual authorization decision.
func (s *ExternalAuthzService) check(ctx context.Context, req *envoyAuth.CheckRequest) (*envoyAuth.CheckResponse, checkOutcome, error) {
	httpReq := req.GetAttributes().GetRequest().GetHttp()
	method := httpReq.GetMethod()
	path := httpReq.GetPath()

	// Strip query string if present.
	if idx := strings.Index(path, "?"); idx != -1 {
		path = path[:idx]
	}

	s.logger.Debug("Check request received", "method", method, "path", path)

	headers := httpReq.GetHeaders()
	cookieHeader := getHeader(headers, "cookie")
	sessionValue := extractSessionCookie(cookieHeader)

	authHeader := getHeader(headers, "authorization")
	bearerToken := extractBearerToken(authHeader)

	if sessionValue != "" && bearerToken != "" {
		s.logger.Debug("Conflicting credentials provided")
		return badRequest("conflicting credentials provided"), checkOutcome{result: "deny", reason: "conflicting_credentials", authType: "none"}, nil
	}

	if sessionValue == "" && bearerToken == "" {
		s.logger.Debug("No credentials provided")
		return unauthorized("no credentials provided"), checkOutcome{result: "deny", reason: "no_credentials", authType: "none"}, nil
	}

	var authType string
	var exchangeResp *stsv1.ExchangeResponse

	if bearerToken != "" {
		authType = "client_credentials"
		stsStart := time.Now()
		var errSTS error
		exchangeResp, errSTS = s.sts.ExchangeToken(ctx, &stsv1.ExchangeTokenRequest{
			Token: bearerToken,
		})
		s.metrics.ObserveSTSExchange("token", time.Since(stsStart))
		if errSTS != nil {
			s.logger.Debug("Failed to exchange token with STS", "error", errSTS)
			return forbidden(errSTS.Error()), checkOutcome{result: "deny", reason: "sts_exchange_failed", authType: authType}, nil
		}
	} else {
		authType = "cookie"
		stsStart := time.Now()
		var errSTS error
		exchangeResp, errSTS = s.sts.ExchangeSession(ctx, &stsv1.ExchangeRequest{
			SessionCookie: sessionValue,
		})
		s.metrics.ObserveSTSExchange("session", time.Since(stsStart))
		if errSTS != nil {
			s.logger.Debug("Failed to exchange session with STS", "error", errSTS)
			return forbidden(errSTS.Error()), checkOutcome{result: "deny", reason: "sts_exchange_failed", authType: authType}, nil
		}
	}

	claims, err := s.extractJWTClaims(ctx, exchangeResp.GetAccessToken())
	if err != nil {
		s.logger.DebugContext(ctx, "Failed to extract claims from JWT", "error", err)
		// If there is no explicit subject, we can't perform an authz check.
		return unauthorized("issue with STS JWT"), checkOutcome{result: "deny", reason: "jwt_invalid", authType: authType}, nil
	}
	userIdentity := claims.GetSub()
	tenant := ""
	if s.multitenancyEnabled {
		tenant = claims.GetTenantId()
	}

	contextualTuples, err := buildGroupContextualTuples(userIdentity, claims.GetGroups())
	if err != nil {
		s.logger.WarnContext(ctx, "Invalid groups claim in STS JWT", "subject", userIdentity, "tenant", tenant, "error", err)
		return forbidden("invalid groups claim"), checkOutcome{
			result:   "deny",
			reason:   "invalid_groups_claim",
			authType: authType,
			subject:  userIdentity,
			tenant:   tenant,
		}, nil
	}

	mapStart := time.Now()
	tuples, matchedRule, err := s.resourceMapper.Map(ctx, userIdentity, method, path)
	s.metrics.ObserveResourceMap(time.Since(mapStart))
	if err != nil {
		s.logger.ErrorContext(ctx, "Failed to map resource", "method", method, "path", path, "error", err)
		return forbidden("internal error during authorization"), checkOutcome{result: "error", reason: "internal_error", authType: authType, subject: userIdentity, tenant: tenant}, nil
	}

	// No matching rule found — forbidden (if istio invoked the extAuthz then rules must be present, or something is wrong)
	if len(tuples) == 0 {
		s.logger.DebugContext(ctx, "No authorization rule matched", "method", method, "path", path)
		return forbidden(fmt.Sprintf("No authorization rule matched method %s path %s", method, path)), checkOutcome{result: "deny", reason: "no_rule_matched", authType: authType, subject: userIdentity, tenant: tenant}, nil
	}

	// if no matched rule then return an error, if it's going through Authorization-service then it needs a rule.
	// Public endpoints must be ALLOWed via AuthorizationPolicy
	if matchedRule == nil {
		s.logger.ErrorContext(ctx, "No matching rule was returned found")
		return nil, checkOutcome{result: "error", reason: "internal_error", authType: authType, subject: userIdentity, tenant: tenant}, fmt.Errorf("no matching rule found")
	}

	if s.multitenancyEnabled {
		if matchedRule.Tenant == nil || *matchedRule.Tenant == "" {
			s.logger.ErrorContext(ctx, "Rule does not have an associated tenant, but multitenancy is enabled", "rule_id", matchedRule.Id)
			return nil, checkOutcome{result: "error", reason: "internal_error", authType: authType, subject: userIdentity, tenant: tenant}, fmt.Errorf("rule %s has no tenant but multitenancy is enabled", matchedRule.Id)
		}
	}

	// Always populate check context and contextual group tuples for each item.
	for i := range tuples {
		checkCtx := map[string]interface{}{
			"tenant_enabled": s.multitenancyEnabled,
			"user_tenant":    claims.GetTenantId(),
		}
		tuples[i].Context = &checkCtx
		if len(contextualTuples) > 0 {
			tuples[i].ContextualTuples = contextualTuples
		}
	}

	// [4] Query OpenFGA.
	fgaStart := time.Now()
	batchCheckResp, err := s.fga.
		BatchCheck(ctx).
		Body(client.ClientBatchCheckRequest{
			Checks: tuples,
		}).
		Execute()
	s.metrics.ObserveOpenFGACheck(time.Since(fgaStart))
	if err != nil {
		s.logger.ErrorContext(ctx, "OpenFGA check failed", "error", err)
		return forbidden("authorization check failed"), checkOutcome{result: "error", reason: "openfga_error", authType: authType, subject: userIdentity, tenant: tenant}, nil
	}

	results, ok := batchCheckResp.GetResultOk()
	if !ok {
		s.logger.ErrorContext(ctx, "OpenFGA check failed, batch check result is not OK")
		return forbidden("access denied"), checkOutcome{result: "error", reason: "openfga_error", authType: authType, subject: userIdentity, tenant: tenant}, nil
	}

	for _, result := range *results {
		if result.HasError() {
			s.logger.ErrorContext(ctx, "OpenFGA check failed", "error", result.GetError())
			return forbidden(fmt.Sprintf("access denied for user %s", userIdentity)), checkOutcome{result: "error", reason: "openfga_error", authType: authType, subject: userIdentity, tenant: tenant}, nil
		}
		allowed, ok := result.GetAllowedOk()
		if !ok {
			s.logger.Debug("Access denied for user", "user", userIdentity, "error", result.GetError())
			return forbidden(fmt.Sprintf("access denied for user %s", userIdentity)), checkOutcome{result: "error", reason: "openfga_error", authType: authType, subject: userIdentity, tenant: tenant}, nil
		}

		if !*allowed {
			s.logger.Debug("Access denied for user", "user", userIdentity)
			return forbidden(fmt.Sprintf("access denied for user %s", userIdentity)), checkOutcome{result: "deny", reason: "openfga_denied", authType: authType, subject: userIdentity, tenant: tenant}, nil
		}
	}

	return okResponse(exchangeResp.AccessToken), checkOutcome{result: "allow", reason: "ok", authType: authType, subject: userIdentity, tenant: tenant}, nil
}

// extractJWTClaims validates the JWT using the OIDC key set and returns the normalized TokenClaims.
func (s *ExternalAuthzService) extractJWTClaims(ctx context.Context, token string) (*stsv1.TokenClaims, error) {
	// Verify and parse the token
	idToken, err := s.verifier.Verify(ctx, token)
	if err != nil {
		return nil, fmt.Errorf("failed to verify token: %w", err)
	}

	var rawClaims json.RawMessage
	if err := idToken.Claims(&rawClaims); err != nil {
		return nil, fmt.Errorf("failed to extract claims: %w", err)
	}

	var claims stsv1.TokenClaims
	unmarshalOpts := protojson.UnmarshalOptions{DiscardUnknown: true}
	if err := unmarshalOpts.Unmarshal(rawClaims, &claims); err != nil {
		// go-oidc already verified aud, iat, and exp; tolerate RFC 7519 array aud
		// or fractional NumericDate values that strict scalar protojson rejects,
		// while still rejecting duplicate top-level keys and non-RFC7519 errors.
		cleaned, shouldRetry, normErr := normalizeRFC7519Claims(rawClaims)
		if normErr != nil || !shouldRetry {
			return nil, errors.New("invalid token claims")
		}
		if err2 := unmarshalOpts.Unmarshal(cleaned, &claims); err2 != nil {
			return nil, errors.New("invalid token claims")
		}
	}

	if claims.GetSub() == "" {
		return nil, fmt.Errorf("token does not contain a 'sub' claim")
	}

	return &claims, nil
}

func buildGroupContextualTuples(userSub string, groups []string) ([]client.ClientContextualTupleKey, error) {
	if len(groups) == 0 {
		return nil, nil
	}

	var (
		user       string
		seen       map[string]struct{}
		contextual []client.ClientContextualTupleKey
	)

	for _, g := range groups {
		if g == "" {
			continue
		}
		if !isValidGroupID(g) {
			return nil, fmt.Errorf("invalid group identifier")
		}
		if seen == nil {
			capHint := min(len(groups), maxContextualGroups)
			user = "user:" + userSub
			seen = make(map[string]struct{}, capHint)
			contextual = make([]client.ClientContextualTupleKey, 0, capHint)
		}
		if _, exists := seen[g]; exists {
			continue
		}
		if len(contextual) >= maxContextualGroups {
			return nil, fmt.Errorf("group count exceeds maximum of %d", maxContextualGroups)
		}
		seen[g] = struct{}{}
		contextual = append(contextual, client.ClientContextualTupleKey{
			User:     user,
			Relation: "member",
			Object:   "group:" + g,
		})
	}

	return contextual, nil
}

func isValidGroupID(id string) bool {
	if len(id) > maxGroupIDLength || id == "*" {
		return false
	}
	for _, r := range id {
		if r == '#' || r == ':' || unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// normalizeRFC7519Claims walks the top-level JSON object strictly (rejecting
// duplicate keys and trailing tokens) and strips only array-typed "aud" or
// fractional/exponent "iat"/"exp" NumericDate fields so protojson can decode
// verified RFC 7519 JWT payloads without relaxing duplicate-key rejection.
func normalizeRFC7519Claims(rawClaims json.RawMessage) ([]byte, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(rawClaims))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false, errors.New("claims must be a JSON object")
	}

	seen := make(map[string]struct{})
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	stripped := false

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false, errors.New("invalid JSON key")
		}
		if _, dup := seen[key]; dup {
			return nil, false, errors.New("duplicate claim key")
		}
		seen[key] = struct{}{}

		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false, err
		}
		trimmed := bytes.TrimSpace(val)
		if (key == "aud" && len(trimmed) > 0 && trimmed[0] == '[') ||
			((key == "iat" || key == "exp") && isFractionalJSONNumber(trimmed)) {
			stripped = true
			continue
		}

		if !first {
			out.WriteByte(',')
		}
		first = false
		keyBytes, err := json.Marshal(key)
		if err != nil {
			return nil, false, err
		}
		out.Write(keyBytes)
		out.WriteByte(':')
		out.Write(trimmed)
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, false, errors.New("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, errors.New("unexpected trailing data")
	}

	out.WriteByte('}')
	return out.Bytes(), stripped, nil
}

func isFractionalJSONNumber(raw []byte) bool {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return false
	}
	return bytes.ContainsAny(raw, ".eE")
}

// okResponse builds a successful CheckResponse that forwards the JWT as a bearer token.
func okResponse(accessToken string) *envoyAuth.CheckResponse {
	return &envoyAuth.CheckResponse{
		Status: &status.Status{
			Code: int32(codes.OK),
		},
		HttpResponse: &envoyAuth.CheckResponse_OkResponse{
			OkResponse: &envoyAuth.OkHttpResponse{
				Headers: []*corev3.HeaderValueOption{
					{
						Header: &corev3.HeaderValue{
							Key:   "authorization",
							Value: fmt.Sprintf("Bearer %s", accessToken),
						},
					},
				},
			},
		},
	}
}

// getHeader retrieves the value of a header from the request headers map in a case-insensitive manner.
func getHeader(headers map[string]string, key string) string {
	if val, ok := headers[key]; ok {
		return val
	}
	keyLower := strings.ToLower(key)
	for k, v := range headers {
		if strings.ToLower(k) == keyLower {
			return v
		}
	}
	return ""
}

// extractBearerToken extracts the bearer token from the Authorization header value.
func extractBearerToken(authHeader string) string {
	if len(authHeader) >= 7 && strings.EqualFold(authHeader[:7], "bearer ") {
		return strings.TrimSpace(authHeader[7:])
	}
	return ""
}

// extractSessionCookie parses the Cookie header string and extracts the "session" cookie value
func extractSessionCookie(cookieHeader string) string {
	// Cookie header format: "cookie1=value1; cookie2=value2; session=sessionvalue"
	cookies := splitCookies(cookieHeader)
	for _, cookie := range cookies {
		if len(cookie) >= sessionCookieNamePrefixLength && cookie[:sessionCookieNamePrefixLength] == sessionCookieNamePrefix {
			return cookie[sessionCookieNamePrefixLength:]
		}
	}

	return ""
}

// splitCookies splits a cookie header into individual cookie strings
func splitCookies(cookieHeader string) []string {
	if cookieHeader == "" {
		return []string{}
	}

	var cookies []string
	start := 0

	for i := 0; i < len(cookieHeader); i++ {
		if cookieHeader[i] == ';' {
			trimmed := strings.TrimSpace(cookieHeader[start:i])
			if trimmed != "" {
				cookies = append(cookies, trimmed)
			}
			start = i + 1
		}
	}

	if start < len(cookieHeader) {
		trimmed := strings.TrimSpace(cookieHeader[start:])
		if trimmed != "" {
			cookies = append(cookies, trimmed)
		}
	}

	return cookies
}

func badRequest(body string) *envoyAuth.CheckResponse {
	return denyResponse(body, envoyType.StatusCode_BadRequest)
}

func unauthorized(body string) *envoyAuth.CheckResponse {
	return denyResponse(body, envoyType.StatusCode_Unauthorized)
}

func forbidden(body string) *envoyAuth.CheckResponse {
	return denyResponse(body, envoyType.StatusCode_Forbidden)
}

func denyResponse(body string, code envoyType.StatusCode) *envoyAuth.CheckResponse {
	var statusCode codes.Code
	switch code {
	case envoyType.StatusCode_BadRequest:
		statusCode = codes.InvalidArgument
	case envoyType.StatusCode_Unauthorized:
		statusCode = codes.Unauthenticated
	case envoyType.StatusCode_Forbidden:
		statusCode = codes.PermissionDenied
	default:
		statusCode = codes.PermissionDenied
	}

	return &envoyAuth.CheckResponse{
		Status: &status.Status{
			Code: int32(statusCode),
		},
		HttpResponse: &envoyAuth.CheckResponse_DeniedResponse{
			DeniedResponse: &envoyAuth.DeniedHttpResponse{
				Status: &envoyType.HttpStatus{
					Code: code,
				},
				Body: body,
			},
		},
	}
}
