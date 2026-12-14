// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

//go:generate mockgen -source=./batch_check.go -destination=mocks/mock_batch_check.go -package=authz BatchCheckFGAClient,BatchCheckMetrics

package authz

import (
	"context"
	"errors"
	"fmt"
	"strconv"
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
	"google.golang.org/protobuf/types/known/structpb"

	v1 "github.com/canonical/authorization-service/api/v1"
	authz "github.com/canonical/authorization-service/internal/service/authz/mocks"
)

func TestBatchCheckService_Register(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	svc := NewBatchCheckService(authz.NewMockBatchCheckFGAClient(ctrl), 5*time.Second, nil, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	srv := grpc.NewServer()
	svc.Register(srv)

	info := srv.GetServiceInfo()
	_, ok := info["authorization.service.api.v1.AuthorizationCheckService"]
	assert.True(t, ok, "AuthorizationCheckService must be registered")
}

func TestBatchCheckService_HappyPathAndPositionalReassembly(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
	mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"2": {Allowed: boolPtr(true)},
		"0": {Allowed: boolPtr(true)},
		"1": {Allowed: boolPtr(false)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
	}

	var capturedDeadline bool
	mockFGA.EXPECT().
		BatchCheck(gomock.Any()).
		DoAndReturn(func(ctx context.Context) client.SdkClientBatchCheckRequestInterface {
			_, capturedDeadline = ctx.Deadline()
			return batchReqMock
		}).
		Times(1)
	mockMetrics.EXPECT().RecordBatchCheck("ok", 3, gomock.Any()).Times(1)

	svc := NewBatchCheckService(mockFGA, 2*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))

	resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
		Checks: []*v1.BatchCheckItem{
			{User: "user:u1", Relation: "viewer", Object: "document:d1"},
			{User: "user:u1", Relation: "editor", Object: "document:d1"},
			{User: "group:g1#member", Relation: "assignee", Object: "role:r1"},
		},
	})
	require.NoError(t, err)
	assert.True(t, capturedDeadline, "expected explicit OpenFGA timeout deadline on context")
	require.Len(t, resp.GetResults(), 3)

	assert.Equal(t, &v1.BatchCheckSingleResult{Allowed: true}, resp.GetResults()[0])
	assert.Equal(t, &v1.BatchCheckSingleResult{Allowed: false}, resp.GetResults()[1])
	assert.Equal(t, &v1.BatchCheckSingleResult{Allowed: true}, resp.GetResults()[2])

	require.NotNil(t, batchReqMock.body)
	require.Len(t, batchReqMock.body.Checks, 3)
	assert.Equal(t, "0", batchReqMock.body.Checks[0].CorrelationId)
	assert.Equal(t, "1", batchReqMock.body.Checks[1].CorrelationId)
	assert.Equal(t, "2", batchReqMock.body.Checks[2].CorrelationId)
	assert.Equal(t, "group:g1#member", batchReqMock.body.Checks[2].User)
}

func TestBatchCheckService_Max50ItemsAllowed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
	mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

	checks := make([]*v1.BatchCheckItem, MaxBatchCheckItems)
	resultMap := make(map[string]openfga.BatchCheckSingleResult, MaxBatchCheckItems)
	for i := range checks {
		checks[i] = &v1.BatchCheckItem{
			User:     "user:u1",
			Relation: "viewer",
			Object:   fmt.Sprintf("document:doc-%d", i),
		}
		resultMap[strconv.Itoa(i)] = openfga.BatchCheckSingleResult{Allowed: boolPtr(i%2 == 0)}
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
	}

	mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
	mockMetrics.EXPECT().RecordBatchCheck("ok", MaxBatchCheckItems, gomock.Any()).Times(1)

	svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{Checks: checks})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), MaxBatchCheckItems)
	for i, res := range resp.GetResults() {
		assert.Equal(t, i%2 == 0, res.GetAllowed())
		assert.Empty(t, res.GetError())
	}
}

func TestBatchCheckService_ContextualTuplesDedupAndConditionContext(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
	mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"0": {Allowed: boolPtr(true)},
		"1": {Allowed: boolPtr(false)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
	}

	mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
	mockMetrics.EXPECT().RecordBatchCheck("ok", 2, gomock.Any()).Times(1)

	condCtx, err := structpb.NewStruct(map[string]any{
		"email":      "alice@example.com",
		"ip_allowed": true,
	})
	require.NoError(t, err)
	emptyCtx, err := structpb.NewStruct(map[string]any{})
	require.NoError(t, err)

	svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
		Checks: []*v1.BatchCheckItem{
			{
				User:     "user:u1",
				Relation: "viewer",
				Object:   "document:d1",
				ContextualTuples: []*v1.TupleKey{
					{User: "user:u1", Relation: "member", Object: "group:g1"},
					{User: "user:u1", Relation: "member", Object: "group:g2"},
					{User: "user:u1", Relation: "member", Object: "group:g1"}, // duplicate
				},
				Context: condCtx,
			},
			{
				User:     "user:u2",
				Relation: "viewer",
				Object:   "document:d2",
				Context:  emptyCtx,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 2)
	assert.True(t, resp.GetResults()[0].GetAllowed())
	assert.False(t, resp.GetResults()[1].GetAllowed())

	require.NotNil(t, batchReqMock.body)
	require.Len(t, batchReqMock.body.Checks, 2)

	// Verify deduplication preserved first-seen order and forwarded condition context.
	item0 := batchReqMock.body.Checks[0]
	assert.Equal(t, []client.ClientContextualTupleKey{
		{User: "user:u1", Relation: "member", Object: "group:g1"},
		{User: "user:u1", Relation: "member", Object: "group:g2"},
	}, item0.ContextualTuples)
	require.NotNil(t, item0.Context)
	assert.Equal(t, "alice@example.com", (*item0.Context)["email"])
	assert.Equal(t, true, (*item0.Context)["ip_allowed"])

	// Empty Struct leaves Context nil.
	assert.Nil(t, batchReqMock.body.Checks[1].Context)
}

func TestBatchCheckService_100UniqueAfterDeduplicationAllowed(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
	mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

	contextual := make([]*v1.TupleKey, 0, MaxBatchCheckContextualTuples+2)
	for i := range MaxBatchCheckContextualTuples {
		contextual = append(contextual, &v1.TupleKey{
			User:     "user:u1",
			Relation: "member",
			Object:   fmt.Sprintf("group:g-%d", i),
		})
	}
	// Duplicate entries should be deduplicated before checking the 100-tuple cap.
	contextual = append(contextual,
		&v1.TupleKey{User: "user:u1", Relation: "member", Object: "group:g-0"},
		&v1.TupleKey{User: "user:u1", Relation: "member", Object: "group:g-1"},
	)

	resultMap := map[string]openfga.BatchCheckSingleResult{
		"0": {Allowed: boolPtr(true)},
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
	}

	mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
	mockMetrics.EXPECT().RecordBatchCheck("ok", 1, gomock.Any()).Times(1)

	svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
		Checks: []*v1.BatchCheckItem{
			{
				User:             "user:u1",
				Relation:         "viewer",
				Object:           "document:d1",
				ContextualTuples: contextual,
			},
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 1)
	assert.True(t, resp.GetResults()[0].GetAllowed())
	assert.Len(t, batchReqMock.body.Checks[0].ContextualTuples, MaxBatchCheckContextualTuples)
}

func TestBatchCheckService_PartialItemErrorIsolation(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
	mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

	errMsg := "relation 'unknown_rel' not found on type 'document'"
	inputCode := openfga.ERRORCODE_VALIDATION_ERROR
	resultMap := map[string]openfga.BatchCheckSingleResult{
		"0": {Allowed: boolPtr(true)},
		"1": {
			Allowed: boolPtr(true), // even if OpenFGA somehow left Allowed set, HasError forces allowed=false
			Error: &openfga.CheckError{
				InputError: &inputCode,
				Message:    &errMsg,
			},
		},
		"2": {
			Error: &openfga.CheckError{
				InputError: &inputCode,
			},
		},
		// "3" intentionally missing to verify defensive fallback
	}
	batchReqMock := &mockBatchCheckRequest{
		response: &openfga.BatchCheckResponse{Result: &resultMap},
	}

	mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
	mockMetrics.EXPECT().RecordBatchCheck("ok", 4, gomock.Any()).Times(1)

	svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
	resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
		Checks: []*v1.BatchCheckItem{
			{User: "user:u1", Relation: "viewer", Object: "document:d1"},
			{User: "user:u1", Relation: "unknown_rel", Object: "document:d1"},
			{User: "user:u1", Relation: "bad_rel", Object: "document:d1"},
			{User: "user:u1", Relation: "viewer", Object: "document:d2"},
		},
	})
	require.NoError(t, err)
	require.Len(t, resp.GetResults(), 4)

	assert.Equal(t, &v1.BatchCheckSingleResult{Allowed: true}, resp.GetResults()[0])
	assert.False(t, resp.GetResults()[1].GetAllowed())
	assert.Equal(t, errMsg, resp.GetResults()[1].GetError())
	assert.False(t, resp.GetResults()[2].GetAllowed())
	assert.Contains(t, resp.GetResults()[2].GetError(), "input error")
	assert.False(t, resp.GetResults()[3].GetAllowed())
	assert.NotEmpty(t, resp.GetResults()[3].GetError())
}

func TestBatchCheckService_ValidationRejections(t *testing.T) {
	tooManyChecks := make([]*v1.BatchCheckItem, MaxBatchCheckItems+1)
	for i := range tooManyChecks {
		tooManyChecks[i] = &v1.BatchCheckItem{User: "user:u1", Relation: "viewer", Object: "document:d1"}
	}

	tooManyContextual := make([]*v1.TupleKey, MaxBatchCheckContextualTuples+1)
	for i := range tooManyContextual {
		tooManyContextual[i] = &v1.TupleKey{
			User:     "user:u1",
			Relation: "member",
			Object:   fmt.Sprintf("group:g-%d", i),
		}
	}

	cases := []struct {
		name string
		req  *v1.BatchCheckRequest
	}{
		{name: "nil request", req: nil},
		{name: "empty checks", req: &v1.BatchCheckRequest{}},
		{name: "51 checks exceeds limit", req: &v1.BatchCheckRequest{Checks: tooManyChecks}},
		{name: "nil check item", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{nil}}},
		{name: "empty user", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed user missing colon", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "u1", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed user empty userset relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "group:g1#", Relation: "viewer", Object: "document:d1"}}}},
		{name: "malformed user whitespace", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u 1", Relation: "viewer", Object: "document:d1"}}}},
		{name: "empty relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "", Object: "document:d1"}}}},
		{name: "whitespace relation", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: " ", Object: "document:d1"}}}},
		{name: "relation with hash", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer#1", Object: "document:d1"}}}},
		{name: "empty object", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: ""}}}},
		{name: "malformed object missing id", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: "document:"}}}},
		{name: "malformed object with userset hash", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: "document:d1#viewer"}}}},
		{name: "nil contextual tuple", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			User: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: []*v1.TupleKey{nil},
		}}}},
		{name: "malformed contextual tuple object", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			User: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: []*v1.TupleKey{{User: "user:u1", Relation: "member", Object: "bad-object"}},
		}}}},
		{name: "101 unique contextual tuples", req: &v1.BatchCheckRequest{Checks: []*v1.BatchCheckItem{{
			User: "user:u1", Relation: "viewer", Object: "document:d1",
			ContextualTuples: tooManyContextual,
		}}}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()

			mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
			mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

			mockFGA.EXPECT().BatchCheck(gomock.Any()).Times(0)
			mockMetrics.EXPECT().RecordBatchCheck("invalid_argument", gomock.Any(), gomock.Any()).Times(1)

			svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
			resp, err := svc.BatchCheck(context.Background(), tc.req)
			assert.Nil(t, resp)
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

func TestBatchCheckService_BackendFailureModes(t *testing.T) {
	t.Run("OpenFGA transport error fails closed with Unavailable", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
		mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

		batchReqMock := &mockBatchCheckRequest{err: errors.New("connection refused")}
		mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
		mockMetrics.EXPECT().RecordBatchCheck("openfga_error", 1, gomock.Any()).Times(1)

		svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
		resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: "document:d1"}},
		})
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Unavailable, status.Code(err))
	})

	t.Run("OpenFGA deadline exceeded fails closed with DeadlineExceeded", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
		mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

		batchReqMock := &mockBatchCheckRequest{err: context.DeadlineExceeded}
		mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
		mockMetrics.EXPECT().RecordBatchCheck("timeout", 1, gomock.Any()).Times(1)

		svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
		resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: "document:d1"}},
		})
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.DeadlineExceeded, status.Code(err))
	})

	t.Run("OpenFGA nil result map fails closed with Internal", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		mockFGA := authz.NewMockBatchCheckFGAClient(ctrl)
		mockMetrics := authz.NewMockBatchCheckMetrics(ctrl)

		batchReqMock := &mockBatchCheckRequest{response: &openfga.BatchCheckResponse{Result: nil}}
		mockFGA.EXPECT().BatchCheck(gomock.Any()).Return(batchReqMock).Times(1)
		mockMetrics.EXPECT().RecordBatchCheck("openfga_error", 1, gomock.Any()).Times(1)

		svc := NewBatchCheckService(mockFGA, 5*time.Second, mockMetrics, testLoggerExternal(t), noop.NewTracerProvider().Tracer("test"))
		resp, err := svc.BatchCheck(context.Background(), &v1.BatchCheckRequest{
			Checks: []*v1.BatchCheckItem{{User: "user:u1", Relation: "viewer", Object: "document:d1"}},
		})
		assert.Nil(t, resp)
		require.Error(t, err)
		assert.Equal(t, codes.Internal, status.Code(err))
	})
}
