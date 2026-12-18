// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package authz

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace/noop"
	"go.uber.org/mock/gomock"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	authz "github.com/canonical/authorization-service/internal/service/authz/mocks"
)

func TestBatchCheckService_Register(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := NewBatchCheckService(authz.NewMockOpenFGAClientInterface(ctrl), 5*time.Second, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	srv := grpc.NewServer()
	svc.Register(srv)

	info := srv.GetServiceInfo()
	_, ok := info["authorization.service.api.v1.AuthorizationCheckService"]
	assert.True(t, ok, "AuthorizationCheckService must be registered")
}

func TestBatchCheckService_BatchCheck(t *testing.T) {
	checks50 := make([]*v1.BatchCheckItem, MaxBatchCheckItems)
	resultMap50 := make(map[string]openfga.BatchCheckSingleResult, MaxBatchCheckItems)
	wantResults50 := make([]*v1.BatchCheckSingleResult, MaxBatchCheckItems)
	for i := range checks50 {
		checks50[i] = &v1.BatchCheckItem{
			Subject:  "user:u1",
			Relation: "viewer",
			Object:   fmt.Sprintf("document:doc-%d", i),
		}
		allowed := i%2 == 0
		resultMap50[strconv.Itoa(i)] = openfga.BatchCheckSingleResult{Allowed: boolPtr(allowed)}
		wantResults50[i] = &v1.BatchCheckSingleResult{Allowed: allowed}
	}

	checks51 := append(append([]*v1.BatchCheckItem(nil), checks50...), &v1.BatchCheckItem{
		Subject: "user:u1", Relation: "viewer", Object: "document:extra",
	})

	contextual100PlusDupes := make([]*v1.TupleKey, 0, MaxBatchCheckContextualTuples+2)
	for i := range MaxBatchCheckContextualTuples {
		contextual100PlusDupes = append(contextual100PlusDupes, &v1.TupleKey{
			Subject:  "user:u1",
			Relation: "member",
			Object:   fmt.Sprintf("group:g-%d", i),
		})
	}
	contextual100PlusDupes = append(contextual100PlusDupes,
		&v1.TupleKey{Subject: "user:u1", Relation: "member", Object: "group:g-0"},
		&v1.TupleKey{Subject: "user:u1", Relation: "member", Object: "group:g-1"},
	)

	contextual101 := append(append([]*v1.TupleKey(nil), contextual100PlusDupes[:MaxBatchCheckContextualTuples]...), &v1.TupleKey{
		Subject: "user:u1", Relation: "member", Object: "group:g-overflow",
	})

	tooLongSubject := "user:" + strings.Repeat("a", maxSubjectBytes)
	tooLongObject := "document:" + strings.Repeat("a", maxObjectBytes)
	tooLongRelation := strings.Repeat("r", maxRelationChars+1)

	errMsg := "relation 'unknown_rel' not found on type 'document'"
	internalErrMsg := "storage timeout"
	inputCode := openfga.ERRORCODE_VALIDATION_ERROR
	internalCode := openfga.INTERNALERRORCODE_INTERNAL_ERROR

	type testCase struct {
		name       string
		fgaTimeout time.Duration
		nilFGA     bool
		req        *v1.BatchCheckRequest
		setupMocks func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics)
		wantCode   codes.Code
		wantResp   *v1.BatchCheckResponse
	}

	cases := []testCase{
		{
			name:       "happy path positional reassembly and configured timeout",
			fgaTimeout: 2 * time.Second,
			req: &v1.BatchCheckRequest{
				Checks: []*v1.BatchCheckItem{
					{Subject: "user:u1", Relation: "viewer", Object: "document:d1"},
					{Subject: "user:u1", Relation: "editor", Object: "document:d1"},
					{Subject: "group:g1#member", Relation: "assignee", Object: "role:r1"},
				},
			},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				resultMap := map[string]openfga.BatchCheckSingleResult{
					"2": {Allowed: boolPtr(true)},
					"0": {Allowed: boolPtr(true)},
					"1": {Allowed: boolPtr(false)},
				}
				reqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
				fga.EXPECT().BatchCheck(gomock.Any()).DoAndReturn(func(ctx context.Context) client.SdkClientBatchCheckRequestInterface {
					deadline, ok := ctx.Deadline()
					require.True(t, ok, "expected deadline on OpenFGA context")
					remaining := time.Until(deadline)
					assert.Greater(t, remaining, 1500*time.Millisecond)
					assert.LessOrEqual(t, remaining, 2100*time.Millisecond)
					return reqMock
				}).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().RecordBatchItems(2, 1, 0).Times(1)
				t.Cleanup(func() {
					require.NotNil(t, reqMock.body)
					require.Len(t, reqMock.body.Checks, 3)
					assert.Equal(t, "0", reqMock.body.Checks[0].CorrelationId)
					assert.Equal(t, "1", reqMock.body.Checks[1].CorrelationId)
					assert.Equal(t, "2", reqMock.body.Checks[2].CorrelationId)
					assert.Equal(t, "group:g1#member", reqMock.body.Checks[2].User)
				})
			},
			wantCode: codes.OK,
			wantResp: &v1.BatchCheckResponse{
				Results: []*v1.BatchCheckSingleResult{
					{Allowed: true},
					{Allowed: false},
					{Allowed: true},
				},
			},
		},
		{
			name:       "50 checks allowed",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: checks50},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap50}}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().RecordBatchItems(25, 25, 0).Times(1)
			},
			wantCode: codes.OK,
			wantResp: &v1.BatchCheckResponse{Results: wantResults50},
		},
		{
			name:       "contextual tuples deduplicated before 100 cap",
			fgaTimeout: 5 * time.Second,
			req: &v1.BatchCheckRequest{
				Checks: []*v1.BatchCheckItem{
					{
						Subject:          "user:u1",
						Relation:         "viewer",
						Object:           "document:d1",
						ContextualTuples: contextual100PlusDupes,
					},
				},
			},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				resultMap := map[string]openfga.BatchCheckSingleResult{"0": {Allowed: boolPtr(true)}}
				reqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().RecordBatchItems(1, 0, 0).Times(1)
				t.Cleanup(func() {
					require.NotNil(t, reqMock.body)
					require.Len(t, reqMock.body.Checks, 1)
					assert.Len(t, reqMock.body.Checks[0].ContextualTuples, MaxBatchCheckContextualTuples)
					assert.Equal(t, "group:g-0", reqMock.body.Checks[0].ContextualTuples[0].Object)
					assert.Equal(t, "group:g-99", reqMock.body.Checks[0].ContextualTuples[99].Object)
				})
			},
			wantCode: codes.OK,
			wantResp: &v1.BatchCheckResponse{Results: []*v1.BatchCheckSingleResult{{Allowed: true}}},
		},
		{
			name:       "partial per-item error isolation and missing decision",
			fgaTimeout: 5 * time.Second,
			req: &v1.BatchCheckRequest{
				Checks: []*v1.BatchCheckItem{
					{Subject: "user:u1", Relation: "viewer", Object: "document:d1"},
					{Subject: "user:u1", Relation: "unknown_rel", Object: "document:d1"},
					{Subject: "user:u1", Relation: "bad_rel", Object: "document:d1"},
					{Subject: "user:u1", Relation: "err_rel", Object: "document:d1"},
					{Subject: "user:u1", Relation: "viewer", Object: "document:d2"},
					{Subject: "user:u1", Relation: "viewer", Object: "document:d3"},
				},
			},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				resultMap := map[string]openfga.BatchCheckSingleResult{
					"0": {Allowed: boolPtr(true)},
					"1": {
						Allowed: boolPtr(true),
						Error:   &openfga.CheckError{InputError: &inputCode, Message: &errMsg},
					},
					"2": {
						Error: &openfga.CheckError{InputError: &inputCode},
					},
					"3": {
						Error: &openfga.CheckError{InternalError: &internalCode, Message: &internalErrMsg},
					},
					// "4" omitted from response map
					"5": {}, // Allowed nil and Error nil
				}
				reqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: &resultMap}}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().RecordBatchItems(1, 0, 5).Times(1)
			},
			wantCode: codes.OK,
			wantResp: &v1.BatchCheckResponse{
				Results: []*v1.BatchCheckSingleResult{
					{Allowed: true},
					{Allowed: false, Error: errMsg, ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INPUT_ERROR},
					{Allowed: false, Error: "input error: validation_error", ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INPUT_ERROR},
					{Allowed: false, Error: internalErrMsg, ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_INTERNAL_ERROR},
					{Allowed: false, Error: "missing result from authorization backend", ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNKNOWN},
					{Allowed: false, Error: "missing decision from authorization backend", ErrorCode: v1.BatchCheckErrorCode_BATCH_CHECK_ERROR_CODE_UNKNOWN},
				},
			},
		},
		{
			name:       "OpenFGA validation error maps to InvalidArgument",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				apiErr := openfga.NewFgaApiValidationError("BatchCheck", nil, &http.Response{StatusCode: http.StatusBadRequest, Request: httptest.NewRequest(http.MethodPost, "http://localhost:8081/stores/01TESTSTORE/batch-check", nil)}, []byte(`{"message":"validation error"}`), "01TESTSTORE")
				reqMock := &mockBatchCheckRequest{err: apiErr}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("invalid_argument").Times(1)
			},
			wantCode: codes.InvalidArgument,
		},
		{
			name:       "OpenFGA transport error maps to Unavailable",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{err: errors.New("connection refused")}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("openfga_error").Times(1)
			},
			wantCode: codes.Unavailable,
		},
		{
			name:       "OpenFGA deadline exceeded error maps to DeadlineExceeded",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{err: context.DeadlineExceeded}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("timeout").Times(1)
			},
			wantCode: codes.DeadlineExceeded,
		},
		{
			name:       "opaque SDK error after fgaCtx timeout maps to DeadlineExceeded",
			fgaTimeout: 15 * time.Millisecond,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				fga.EXPECT().BatchCheck(gomock.Any()).DoAndReturn(func(ctx context.Context) client.SdkClientBatchCheckRequestInterface {
					<-ctx.Done()
					return &mockBatchCheckRequest{err: errors.New("http2: stream closed")}
				}).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("timeout").Times(1)
			},
			wantCode: codes.DeadlineExceeded,
		},
		{
			name:       "context canceled maps to Canceled and canceled metric",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{err: context.Canceled}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("canceled").Times(1)
			},
			wantCode: codes.Canceled,
		},
		{
			name:       "nil OpenFGA response maps to Internal",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{response: nil}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("openfga_error").Times(1)
			},
			wantCode: codes.Internal,
		},
		{
			name:       "nil OpenFGA result map maps to Internal",
			fgaTimeout: 5 * time.Second,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				reqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: nil}}
				fga.EXPECT().BatchCheck(gomock.Any()).Return(reqMock).Times(1)
				m.EXPECT().ObserveOpenFGACheck(gomock.Any()).Times(1)
				m.EXPECT().IncBackendError("openfga_error").Times(1)
			},
			wantCode: codes.Internal,
		},
		{
			name:       "nil OpenFGA client fails closed with Internal",
			fgaTimeout: 5 * time.Second,
			nilFGA:     true,
			req:        &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1"}}},
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				m.EXPECT().IncBackendError("openfga_error").Times(1)
			},
			wantCode: codes.Internal,
		},
	}

	validationCases := []struct {
		name string
		req  *v1.BatchCheckRequest
	}{
		{name: "nil request", req: nil},
		{name: "empty checks", req: &v1.BatchCheckRequest{}},
		{name: "51 checks exceeds limit", req: &v1.BatchCheckRequest{Checks: checks51}},
		{name: "nil check item", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{nil}}},
		{name: "empty subject", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "", Relation: "viewer", Object: "document:d1"}}}},
		{name: "subject exceeds 512 bytes", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: tooLongSubject, Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed subject missing colon", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "u1", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed subject empty userset relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "group:g1#", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed subject userset relation with @", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "group:g1#mem@ber", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed subject whitespace", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u 1", Relation: "viewer", Object: "document:d1"}}}},
		{name: "empty relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "", Object: "document:d1"}}}},
		{name: "whitespace relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: " ", Object: "document:d1"}}}},
		{name: "relation exceeds 50 chars", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: tooLongRelation, Object: "document:d1"}}}},
		{name: "relation with @", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "view@er", Object: "document:d1"}}}},
		{name: "relation with hash", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer#1", Object: "document:d1"}}}},
		{name: "empty object", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: ""}}}},
		{name: "object exceeds 256 bytes", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: tooLongObject}}}},
		{name: "malformed object missing id", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:"}}}},
		{name: "malformed object with userset hash", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{Subject: "user:u1", Relation: "viewer", Object: "document:d1#viewer"}}}},
		{name: "nil contextual tuple", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			Subject: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: []*v1.TupleKey{nil},
		}}}},
		{name: "malformed contextual tuple object", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			Subject: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: []*v1.TupleKey{{Subject: "user:u1", Relation: "member", Object: "bad-object"}},
		}}}},
		{name: "101 unique contextual tuples", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			Subject: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: contextual101,
		}}}},
	}

	for _, vc := range validationCases {
		cases = append(cases, testCase{
			name:       "validation rejects " + vc.name,
			fgaTimeout: 5 * time.Second,
			req:        vc.req,
			setupMocks: func(t *testing.T, fga *authz.MockOpenFGAClientInterface, m *authz.MockBatchCheckMetrics) {
				fga.EXPECT().BatchCheck(gomock.Any()).Times(0)
			},
			wantCode: codes.InvalidArgument,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockFGA := authz.NewMockOpenFGAClientInterface(ctrl)
			mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)
			if tc.setupMocks != nil {
				tc.setupMocks(t, mockFGA, mockMetrics)
			}

			var fgaClient BatchCheckFGAClient = mockFGA
			if tc.nilFGA {
				fgaClient = nil
			}
			svc := NewBatchCheckService(fgaClient, tc.fgaTimeout, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

			resp, err := svc.BatchCheck(context.Background(), tc.req)
			if tc.wantCode == codes.OK {
				require.NoError(t, err)
				assert.Equal(t, tc.wantResp, resp)
			} else {
				assert.Nil(t, resp)
				require.Error(t, err)
				assert.Equal(t, tc.wantCode, status.Code(err))
			}
		})
	}
}
