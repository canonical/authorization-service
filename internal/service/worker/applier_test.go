// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"

	"github.com/canonical/authorization-service/internal/integration/openfga"
)

type fakeWriteReq struct {
	ctx     context.Context
	body    client.ClientWriteRequest
	options client.ClientWriteOptions
}

func (r *fakeWriteReq) Options(options client.ClientWriteOptions) client.SdkClientWriteRequestInterface {
	r.options = options
	return r
}

func (r *fakeWriteReq) Body(body client.ClientWriteRequest) client.SdkClientWriteRequestInterface {
	r.body = body
	return r
}

func (r *fakeWriteReq) Execute() (*client.ClientWriteResponse, error) { return nil, nil }
func (r *fakeWriteReq) GetAuthorizationModelIdOverride() *string      { return nil }
func (r *fakeWriteReq) GetStoreIdOverride() *string                   { return nil }
func (r *fakeWriteReq) GetContext() context.Context                   { return r.ctx }
func (r *fakeWriteReq) GetOptions() *client.ClientWriteOptions        { return &r.options }
func (r *fakeWriteReq) GetBody() *client.ClientWriteRequest           { return &r.body }

type fakeReadReq struct {
	ctx     context.Context
	body    client.ClientReadRequest
	options client.ClientReadOptions
}

func (r *fakeReadReq) Options(options client.ClientReadOptions) client.SdkClientReadRequestInterface {
	r.options = options
	return r
}

func (r *fakeReadReq) Body(body client.ClientReadRequest) client.SdkClientReadRequestInterface {
	r.body = body
	return r
}

func (r *fakeReadReq) Execute() (*client.ClientReadResponse, error) { return nil, nil }
func (r *fakeReadReq) GetStoreIdOverride() *string                  { return nil }
func (r *fakeReadReq) GetContext() context.Context                  { return r.ctx }
func (r *fakeReadReq) GetOptions() *client.ClientReadOptions        { return &r.options }
func (r *fakeReadReq) GetBody() *client.ClientReadRequest           { return &r.body }

type fakeReadModelReq struct {
	ctx     context.Context
	options client.ClientReadAuthorizationModelOptions
}

func (r *fakeReadModelReq) Options(options client.ClientReadAuthorizationModelOptions) client.SdkClientReadAuthorizationModelRequestInterface {
	r.options = options
	return r
}
func (r *fakeReadModelReq) Body(client.ClientReadAuthorizationModelRequest) client.SdkClientReadAuthorizationModelRequestInterface {
	return r
}
func (r *fakeReadModelReq) Execute() (*client.ClientReadAuthorizationModelResponse, error) {
	return nil, nil
}
func (r *fakeReadModelReq) GetAuthorizationModelIdOverride() *string {
	return r.options.AuthorizationModelId
}
func (r *fakeReadModelReq) GetStoreIdOverride() *string { return nil }
func (r *fakeReadModelReq) GetContext() context.Context { return r.ctx }
func (r *fakeReadModelReq) GetBody() *client.ClientReadAuthorizationModelRequest {
	return &client.ClientReadAuthorizationModelRequest{}
}
func (r *fakeReadModelReq) GetOptions() *client.ClientReadAuthorizationModelOptions {
	return &r.options
}

type fakeOpenFGAClient struct {
	openfga.OpenFGAClientInterface
	requests      []*fakeWriteReq
	readRequests  []*fakeReadReq
	readTuples    []fgaSdk.Tuple
	readByFilter  func(client.ClientReadRequest) []fgaSdk.Tuple
	readErr       error
	model         *fgaSdk.AuthorizationModel
	readModelReqs int
	readModelErr  error
	errAt         int // 1-indexed call that should fail, 0 = never
	err           error
}

func (c *fakeOpenFGAClient) Write(ctx context.Context) client.SdkClientWriteRequestInterface {
	return &fakeWriteReq{ctx: ctx}
}

func (c *fakeOpenFGAClient) Read(ctx context.Context) client.SdkClientReadRequestInterface {
	return &fakeReadReq{ctx: ctx}
}

func (c *fakeOpenFGAClient) ReadAuthorizationModel(ctx context.Context) client.SdkClientReadAuthorizationModelRequestInterface {
	return &fakeReadModelReq{ctx: ctx}
}

func (c *fakeOpenFGAClient) ReadAuthorizationModelExecute(client.SdkClientReadAuthorizationModelRequestInterface) (*client.ClientReadAuthorizationModelResponse, error) {
	c.readModelReqs++
	if c.readModelErr != nil {
		return nil, c.readModelErr
	}
	return &client.ClientReadAuthorizationModelResponse{AuthorizationModel: c.model}, nil
}

func (c *fakeOpenFGAClient) ReadExecute(req client.SdkClientReadRequestInterface) (*client.ClientReadResponse, error) {
	r := req.(*fakeReadReq)
	c.readRequests = append(c.readRequests, r)
	if c.readErr != nil {
		return nil, c.readErr
	}
	if c.readByFilter != nil {
		return &client.ClientReadResponse{Tuples: c.readByFilter(r.body)}, nil
	}
	return &client.ClientReadResponse{Tuples: c.readTuples}, nil
}

func (c *fakeOpenFGAClient) WriteExecute(req client.SdkClientWriteRequestInterface) (*client.ClientWriteResponse, error) {
	c.requests = append(c.requests, req.(*fakeWriteReq))
	if c.errAt > 0 && len(c.requests) == c.errAt {
		return nil, c.err
	}
	return &client.ClientWriteResponse{}, nil
}

func makeWrites(n int) []client.ClientTupleKey {
	out := make([]client.ClientTupleKey, n)
	for i := range out {
		out[i] = client.ClientTupleKey{
			User:     fmt.Sprintf("user:u%d", i),
			Relation: "viewer",
			Object:   fmt.Sprintf("doc:d%d", i),
		}
	}
	return out
}

func makeDeletes(n int) []client.ClientTupleKeyWithoutCondition {
	out := make([]client.ClientTupleKeyWithoutCondition, n)
	for i := range out {
		out[i] = client.ClientTupleKeyWithoutCondition{
			User:     fmt.Sprintf("user:du%d", i),
			Relation: "viewer",
			Object:   fmt.Sprintf("doc:dd%d", i),
		}
	}
	return out
}

func TestOpenFGAApplier_EmptyBatchNoOp(t *testing.T) {
	fga := &fakeOpenFGAClient{}
	m := &fakeMetrics{}
	a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)

	if err := a.ApplyTuples(context.Background(), nil, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fga.requests) != 0 {
		t.Fatalf("expected 0 Write calls, got %d", len(fga.requests))
	}
	if len(m.chunkWrites()) != 0 {
		t.Fatalf("expected 0 chunk write metrics, got %d", len(m.chunkWrites()))
	}
}

func concatRequests(reqs []*fakeWriteReq) ([]client.ClientTupleKey, []client.ClientTupleKeyWithoutCondition) {
	var writes []client.ClientTupleKey
	var deletes []client.ClientTupleKeyWithoutCondition
	for _, r := range reqs {
		writes = append(writes, r.body.Writes...)
		deletes = append(deletes, r.body.Deletes...)
	}
	return writes, deletes
}

func TestOpenFGAApplier_Boundary100And101(t *testing.T) {
	t.Run("exact 100 writes in single request", func(t *testing.T) {
		fga := &fakeOpenFGAClient{}
		m := &fakeMetrics{}
		a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)
		input := makeWrites(100)

		if err := a.ApplyTuples(context.Background(), input, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fga.requests) != 1 {
			t.Fatalf("expected 1 request for 100 writes, got %d", len(fga.requests))
		}
		gotW, gotD := concatRequests(fga.requests)
		if !slices.Equal(gotW, input) || len(gotD) != 0 {
			t.Fatalf("concatenated tuples mismatch: got %d writes, %d deletes", len(gotW), len(gotD))
		}
	})

	t.Run("101 writes split into 100 and 1", func(t *testing.T) {
		fga := &fakeOpenFGAClient{}
		m := &fakeMetrics{}
		a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)
		input := makeWrites(101)

		if err := a.ApplyTuples(context.Background(), input, nil); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(fga.requests) != 2 {
			t.Fatalf("expected 2 requests for 101 writes, got %d", len(fga.requests))
		}
		if len(fga.requests[0].body.Writes) != 100 || len(fga.requests[1].body.Writes) != 1 {
			t.Fatalf("unexpected chunk sizes: %d, %d", len(fga.requests[0].body.Writes), len(fga.requests[1].body.Writes))
		}
		gotW, gotD := concatRequests(fga.requests)
		if !slices.Equal(gotW, input) || len(gotD) != 0 {
			t.Fatalf("concatenated tuples mismatch for 101 writes")
		}
	})
}

func TestOpenFGAApplier_ChunksWritesOver100(t *testing.T) {
	fga := &fakeOpenFGAClient{}
	m := &fakeMetrics{}
	a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)
	inputWrites := makeWrites(120)

	if err := a.ApplyTuples(context.Background(), inputWrites, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fga.requests) != 2 {
		t.Fatalf("expected 2 chunked requests, got %d", len(fga.requests))
	}
	if got := len(fga.requests[0].body.Writes); got != 100 {
		t.Errorf("chunk 0 writes = %d, want 100", got)
	}
	if got := len(fga.requests[1].body.Writes); got != 20 {
		t.Errorf("chunk 1 writes = %d, want 20", got)
	}
	gotW, gotD := concatRequests(fga.requests)
	if !slices.Equal(gotW, inputWrites) || len(gotD) != 0 {
		t.Fatalf("concatenated writes do not match input slice")
	}

	// Verify model ID and conflict options on every chunk.
	for i, req := range fga.requests {
		if req.options.AuthorizationModelId == nil || *req.options.AuthorizationModelId != "model-1" {
			t.Errorf("chunk %d modelID = %v, want model-1", i, req.options.AuthorizationModelId)
		}
		if req.options.Conflict.OnDuplicateWrites != client.CLIENT_WRITE_REQUEST_ON_DUPLICATE_WRITES_IGNORE ||
			req.options.Conflict.OnMissingDeletes != client.CLIENT_WRITE_REQUEST_ON_MISSING_DELETES_IGNORE {
			t.Errorf("chunk %d unexpected conflict options: %+v", i, req.options.Conflict)
		}
	}

	chunks := m.chunkWrites()
	if len(chunks) != 2 || chunks[0].size != 100 || chunks[1].size != 20 || chunks[0].err != nil || chunks[1].err != nil {
		t.Fatalf("unexpected chunk write metrics: %+v", chunks)
	}
}

func TestOpenFGAApplier_ChunksCombinedWritesAndDeletes(t *testing.T) {
	fga := &fakeOpenFGAClient{}
	m := &fakeMetrics{}
	a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)
	inputWrites := makeWrites(60)
	inputDeletes := makeDeletes(65)

	if err := a.ApplyTuples(context.Background(), inputWrites, inputDeletes); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(fga.requests) != 2 {
		t.Fatalf("expected 2 chunked requests, got %d", len(fga.requests))
	}
	if len(fga.requests[0].body.Writes) != 60 || len(fga.requests[0].body.Deletes) != 40 {
		t.Errorf("chunk 0 got (%d writes, %d deletes), want (60, 40)",
			len(fga.requests[0].body.Writes), len(fga.requests[0].body.Deletes))
	}
	if len(fga.requests[1].body.Writes) != 0 || len(fga.requests[1].body.Deletes) != 25 {
		t.Errorf("chunk 1 got (%d writes, %d deletes), want (0, 25)",
			len(fga.requests[1].body.Writes), len(fga.requests[1].body.Deletes))
	}
	gotW, gotD := concatRequests(fga.requests)
	if !slices.Equal(gotW, inputWrites) {
		t.Fatalf("concatenated writes do not match input slice")
	}
	if !slices.Equal(gotD, inputDeletes) {
		t.Fatalf("concatenated deletes do not match input slice")
	}

	chunks := m.chunkWrites()
	if len(chunks) != 2 || chunks[0].size != 100 || chunks[1].size != 25 {
		t.Fatalf("unexpected chunk write metrics: %+v", chunks)
	}
}

func TestOpenFGAApplier_StopsOnChunkErrorAndRecordsMetric(t *testing.T) {
	boom := errors.New("fga unavailable")
	fga := &fakeOpenFGAClient{errAt: 2, err: boom}
	m := &fakeMetrics{}
	a := NewOpenFGAApplierWithMetrics(fga, "model-1", m)

	err := a.ApplyTuples(context.Background(), makeWrites(250), nil)
	if !errors.Is(err, boom) {
		t.Fatalf("expected %v, got %v", boom, err)
	}
	if len(fga.requests) != 2 {
		t.Fatalf("expected execution to stop after chunk 2 error, got %d requests", len(fga.requests))
	}

	chunks := m.chunkWrites()
	if len(chunks) != 2 || chunks[0].err != nil || !errors.Is(chunks[1].err, boom) {
		t.Fatalf("unexpected chunk write metrics: %+v", chunks)
	}
}

func TestNewOpenFGAApplier_BackwardCompatible(t *testing.T) {
	fga := &fakeOpenFGAClient{}
	a := NewOpenFGAApplier(fga, "model-1")
	if err := a.ApplyTuples(context.Background(), makeWrites(1), nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fga.requests) != 1 {
		t.Fatalf("expected 1 Write call, got %d", len(fga.requests))
	}
}

func TestOpenFGAApplier_ReadObjectTuples(t *testing.T) {
	fga := &fakeOpenFGAClient{
		readTuples: []fgaSdk.Tuple{
			{Key: fgaSdk.TupleKey{User: "role:r1#assignee", Relation: "can_edit", Object: "svc-x/contract:1"}},
			{Key: fgaSdk.TupleKey{User: "user:u1", Relation: "can_view", Object: "svc-x/contract:1"}},
		},
	}
	a := NewOpenFGAApplier(fga, "model-1")

	got, err := a.ReadObjectTuples(context.Background(), "svc-x/contract:1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fga.readRequests) != 1 {
		t.Fatalf("expected 1 Read request, got %d", len(fga.readRequests))
	}
	req := fga.readRequests[0]
	if req.body.Object == nil || *req.body.Object != "svc-x/contract:1" || req.body.User != nil || req.body.Relation != nil {
		t.Fatalf("unexpected read body: %+v", req.body)
	}
	if req.options.PageSize == nil || *req.options.PageSize != maxTuplesPerWrite {
		t.Fatalf("expected page size %d, got %+v", maxTuplesPerWrite, req.options.PageSize)
	}
	want := []client.ClientTupleKey{
		{User: "role:r1#assignee", Relation: "can_edit", Object: "svc-x/contract:1"},
		{User: "user:u1", Relation: "can_view", Object: "svc-x/contract:1"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ReadObjectTuples = %+v, want %+v", got, want)
	}
}

func modelWithSubjectRel(typeName, relName, subjType, subjRel string) fgaSdk.TypeDefinition {
	userset := fgaSdk.Userset{}
	return fgaSdk.TypeDefinition{
		Type:      typeName,
		Relations: &map[string]fgaSdk.Userset{relName: userset},
		Metadata: &fgaSdk.Metadata{
			Relations: &map[string]fgaSdk.RelationMetadata{
				relName: {
					DirectlyRelatedUserTypes: &[]fgaSdk.RelationReference{
						{Type: subjType, Relation: &subjRel},
					},
				},
			},
		},
	}
}

func TestOpenFGAApplier_ReadRoleTuples_IncludesGroupGrants(t *testing.T) {
	const gid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	fga := &fakeOpenFGAClient{
		model: &fgaSdk.AuthorizationModel{
			TypeDefinitions: []fgaSdk.TypeDefinition{
				{Type: "user"},
				modelWithSubjectRel("group", "can_edit", "role", "assignee"),
				modelWithSubjectRel("role", "assignee", "group", "member"),
				modelWithSubjectRel("generic-asset", "can_view", "role", "assignee"),
			},
		},
		readByFilter: func(req client.ClientReadRequest) []fgaSdk.Tuple {
			if req.Object != nil && *req.Object == "group:" {
				return []fgaSdk.Tuple{{Key: fgaSdk.TupleKey{User: "role:r1#assignee", Relation: "can_edit", Object: "group:" + gid}}}
			}
			return nil
		},
	}
	a := NewOpenFGAApplier(fga, "model-1")

	got, err := a.ReadRoleTuples(context.Background(), "r1")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []client.ClientTupleKey{{User: "role:r1#assignee", Relation: "can_edit", Object: "group:" + gid}}
	if !slices.Equal(got, want) {
		t.Fatalf("ReadRoleTuples = %+v, want %+v", got, want)
	}
}

func TestOpenFGAApplier_ReadGroupSubjectTuples_ReadsAndCachesTypes(t *testing.T) {
	const gid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	fga := &fakeOpenFGAClient{
		model: &fgaSdk.AuthorizationModel{
			TypeDefinitions: []fgaSdk.TypeDefinition{
				{Type: "user"},
				modelWithSubjectRel("group", "can_edit", "role", "assignee"),
				modelWithSubjectRel("role", "assignee", "group", "member"),
				modelWithSubjectRel("tenant", "can_delete", "group", "member"),
				modelWithSubjectRel("generic-asset", "can_view", "role", "assignee"),
			},
		},
		readByFilter: func(req client.ClientReadRequest) []fgaSdk.Tuple {
			if req.Object != nil && *req.Object == "role:" {
				return []fgaSdk.Tuple{{Key: fgaSdk.TupleKey{User: "group:" + gid + "#member", Relation: "assignee", Object: "role:r1"}}}
			}
			if req.Object != nil && *req.Object == "tenant:" {
				return []fgaSdk.Tuple{{Key: fgaSdk.TupleKey{User: "group:" + gid + "#member", Relation: "can_delete", Object: "tenant:300"}}}
			}
			return nil
		},
	}
	a := NewOpenFGAApplier(fga, "model-1")

	got, err := a.ReadGroupSubjectTuples(context.Background(), gid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []client.ClientTupleKey{
		{User: "group:" + gid + "#member", Relation: "assignee", Object: "role:r1"},
		{User: "group:" + gid + "#member", Relation: "can_delete", Object: "tenant:300"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ReadGroupSubjectTuples = %+v, want %+v", got, want)
	}

	// Second call and ReadRoleTuples reuse the single cached model read.
	if _, err := a.ReadGroupSubjectTuples(context.Background(), gid); err != nil {
		t.Fatalf("second call unexpected error: %v", err)
	}
	if _, err := a.ReadRoleTuples(context.Background(), "r1"); err != nil {
		t.Fatalf("ReadRoleTuples unexpected error: %v", err)
	}
	if fga.readModelReqs != 1 {
		t.Fatalf("expected 1 ReadAuthorizationModel call across group+role reads, got %d", fga.readModelReqs)
	}
}

func TestOpenFGAApplier_ReadAuthorizationModelErrorNotCached(t *testing.T) {
	const gid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	boom := errors.New("openfga model unavailable")
	fga := &fakeOpenFGAClient{
		readModelErr: boom,
		model: &fgaSdk.AuthorizationModel{
			TypeDefinitions: []fgaSdk.TypeDefinition{
				modelWithSubjectRel("role", "assignee", "group", "member"),
			},
		},
	}
	a := NewOpenFGAApplier(fga, "model-1")

	if _, err := a.ReadGroupSubjectTuples(context.Background(), gid); !errors.Is(err, boom) {
		t.Fatalf("expected %v, got %v", boom, err)
	}
	if _, err := a.ReadRoleTuples(context.Background(), "r1"); !errors.Is(err, boom) {
		t.Fatalf("expected %v, got %v", boom, err)
	}

	// Clearing the transient error allows the next call to load and cache the model.
	fga.readModelErr = nil
	if _, err := a.ReadGroupSubjectTuples(context.Background(), gid); err != nil {
		t.Fatalf("unexpected error after clearing readModelErr: %v", err)
	}
	if fga.readModelReqs != 3 {
		t.Fatalf("expected 3 ReadAuthorizationModel attempts (2 failed + 1 succeeded), got %d", fga.readModelReqs)
	}
}
