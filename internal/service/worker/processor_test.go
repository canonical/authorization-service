// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/authorization-service/api/v1"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/service/listen"
	"github.com/canonical/authorization-service/internal/testutil"
)

// listenDecoder returns a real Decoder; decoding is pure so no mock is needed.
func listenDecoder() *listen.Decoder { return listen.NewDecoder() }

// fakeRepo records the lifecycle calls the processor makes. Only the methods the
// processor uses are meaningful; the rest satisfy the interface.
type fakeRepo struct {
	processedID           string
	processedService      string
	processedWrites       []permissions.Tuple
	processedDeletes      []permissions.Tuple
	deletedRoleProjection string

	failedID   string
	failedCode string

	retryID         string
	retryCode       string
	retryIncAttempt bool

	recordProcessedErr error
	deletedRoles       map[string]bool

	calls []string
}

func (f *fakeRepo) Insert(context.Context, permissions.WorkRow) error { return nil }

func (f *fakeRepo) InsertReturningID(context.Context, permissions.WorkRow) (string, error) {
	return "", nil
}

func (f *fakeRepo) GetIDByIdempotencyKey(context.Context, string, string) (string, *string, error) {
	return "", nil, nil
}

func (f *fakeRepo) DeleteRoleProjection(_ context.Context, roleID string) error {
	f.deletedRoleProjection = roleID
	return nil
}

func (f *fakeRepo) GetByID(context.Context, string) (*permissions.OperationRecord, error) {
	return nil, nil
}

func (f *fakeRepo) IsRoleDeleted(_ context.Context, roleID string) (bool, error) {
	return f.deletedRoles[roleID], nil
}

func (f *fakeRepo) ClaimBatch(context.Context, int, time.Duration) ([]permissions.ClaimedRow, error) {
	return nil, nil
}

func (f *fakeRepo) RecordProcessed(_ context.Context, id, service string, writes, deletes []permissions.Tuple) error {
	f.calls = append(f.calls, "RecordProcessed")
	if f.recordProcessedErr != nil {
		return f.recordProcessedErr
	}
	f.processedID = id
	f.processedService = service
	f.processedWrites = writes
	f.processedDeletes = deletes
	return nil
}

func (f *fakeRepo) MarkFailed(_ context.Context, id, errCode, _ string) error {
	f.calls = append(f.calls, "MarkFailed")
	f.failedID = id
	f.failedCode = errCode
	return nil
}

func (f *fakeRepo) MarkRetry(_ context.Context, id, errCode, _ string, incAttempt bool) error {
	f.calls = append(f.calls, "MarkRetry")
	f.retryID = id
	f.retryCode = errCode
	f.retryIncAttempt = incAttempt
	return nil
}

func (f *fakeRepo) ReclaimStale(context.Context, time.Duration) (int64, error) { return 0, nil }

// fakeResourceRepo extends fakeRepo to implement repository.ResourceWorkRepository.
type fakeResourceRepo struct {
	fakeRepo

	ownsBackfillType map[string]bool
	ownsTypeErr      error
	ownsResource     map[string]bool
	ownsResourceErr  error
	grants           map[string][]permissions.BackfillTupleGrant
	grantsErr        error

	createdResources []permissions.ResourceRecord
	deletedResources []permissions.ResourceRecord
}

func (f *fakeResourceRepo) ServiceOwnsBackfillType(_ context.Context, serviceSlug, objectType string) (bool, error) {
	if f.ownsTypeErr != nil {
		return false, f.ownsTypeErr
	}
	return f.ownsBackfillType[serviceSlug+":"+objectType], nil
}

func (f *fakeResourceRepo) ServiceOwnsResource(_ context.Context, tenant, serviceSlug, objectType, objectID string) (bool, error) {
	if f.ownsResourceErr != nil {
		return false, f.ownsResourceErr
	}
	return f.ownsResource[tenant+":"+serviceSlug+":"+objectType+":"+objectID], nil
}

func (f *fakeResourceRepo) ListBackfillGrants(_ context.Context, serviceSlug, objectType, tenant string) ([]permissions.BackfillTupleGrant, error) {
	if f.grantsErr != nil {
		return nil, f.grantsErr
	}
	return f.grants[tenant+":"+serviceSlug+":"+objectType], nil
}

func (f *fakeResourceRepo) RecordResourceProcessed(
	_ context.Context,
	id, service string,
	writes, deletes []permissions.Tuple,
	createdResources, deletedResources []permissions.ResourceRecord,
) error {
	f.calls = append(f.calls, "RecordResourceProcessed")
	if f.recordProcessedErr != nil {
		return f.recordProcessedErr
	}
	f.processedID = id
	f.processedService = service
	f.processedWrites = writes
	f.processedDeletes = deletes
	f.createdResources = createdResources
	f.deletedResources = deletedResources
	return nil
}

func (f *fakeResourceRepo) ListResourcesForBackfill(context.Context, string, string, int64, int) ([]permissions.ResourceRecord, int64, error) {
	return nil, 0, nil
}

type fakeRoleEnsurer struct {
	tenants []string
	err     error
}

func (f *fakeRoleEnsurer) EnsureSystemRoles(_ context.Context, tenant string) error {
	f.tenants = append(f.tenants, tenant)
	return f.err
}

type fakeTupleReader struct {
	tuples map[string][]permissions.Tuple
	err    error
}

func (f *fakeTupleReader) ListTuplesByObject(_ context.Context, tenant, object string) ([]permissions.Tuple, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.tuples[tenant+":"+object], nil
}

// fakeApplier records the tuples applied and returns a configurable error.
type fakeApplier struct {
	err        error
	writes     []client.ClientTupleKey
	deletes    []client.ClientTupleKeyWithoutCondition
	called     bool
	roleTuples []client.ClientTupleKey
	readCalls  int
}

func (a *fakeApplier) ApplyTuples(_ context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error {
	a.called = true
	a.writes = writes
	a.deletes = deletes
	if len(deletes) > 0 && len(a.roleTuples) > 0 {
		remaining := a.roleTuples[:0]
		for _, tuple := range a.roleTuples {
			found := false
			for _, d := range deletes {
				if tuple.User == d.User && tuple.Relation == d.Relation && tuple.Object == d.Object {
					found = true
					break
				}
			}
			if !found {
				remaining = append(remaining, tuple)
			}
		}
		a.roleTuples = remaining
	}
	return a.err
}

func (a *fakeApplier) ReadRoleTuples(_ context.Context, _ string) ([]client.ClientTupleKey, error) {
	a.readCalls++
	if a.err != nil {
		return nil, a.err
	}
	if len(a.roleTuples) > 100 {
		return a.roleTuples[:100], nil
	}
	return a.roleTuples, nil
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// debugCapturingLogger is like testutil.CapturingLogger but captures Debug
// level too, since the success-path log line is logged at Debug.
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

// findLogLine returns the single log line with the given msg, failing the
// test if there isn't exactly one.
func findLogLine(t *testing.T, buf *bytes.Buffer, msg string) map[string]any {
	t.Helper()
	var found []map[string]any
	for _, entry := range decodeLogLines(t, buf) {
		if entry["msg"] == msg {
			found = append(found, entry)
		}
	}
	if len(found) != 1 {
		t.Fatalf("expected exactly 1 %q log line, got %d", msg, len(found))
	}
	return found[0]
}

// encodeEnvelope builds a valid protobuf payload with the given operations.
func encodeEnvelope(t *testing.T, ops ...*messagesv1.PermissionOperation) []byte {
	t.Helper()
	env := &messagesv1.PermissionUpdateEnvelope{
		Service:    "payments",
		MessageId:  "msg-1",
		Operations: ops,
	}
	b, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("failed to marshal envelope: %v", err)
	}
	return b
}

func writeOp(subject, relation, object string) *messagesv1.PermissionOperation {
	return &messagesv1.PermissionOperation{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
		Subject:  subject,
		Relation: relation,
		Object:   object,
	}
}

func deleteOp(subject, relation, object string) *messagesv1.PermissionOperation {
	return &messagesv1.PermissionOperation{
		Op:       messagesv1.PermissionOp_PERMISSION_OP_DELETE,
		Subject:  subject,
		Relation: relation,
		Object:   object,
	}
}

func newTestProcessor(repo *fakeRepo, applier *fakeApplier, maxAttempts int, metrics Metrics) *Processor {
	return NewProcessor(repo, applier, listenDecoder(), maxAttempts, metrics, testLogger())
}

func TestProcessRow_Success(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := NewProcessor(repo, applier, listenDecoder(), 5, metrics, testLogger())

	row := permissions.ClaimedRow{
		ID:      "row-1",
		Service: "payments",
		Payload: encodeEnvelope(t,
			writeOp("user:u1", "viewer", "doc:d1"),
		),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !applier.called || len(applier.writes) != 1 {
		t.Fatalf("applier not called with expected writes: %+v", applier)
	}
	writeTuple := applier.writes[0]
	if writeTuple.User != "user:u1" || writeTuple.Relation != "viewer" || writeTuple.Object != "doc:d1" {
		t.Fatalf("unexpected mapped tuple: %+v", writeTuple)
	}
	if writeTuple.Condition != nil {
		t.Errorf("expected no condition on write tuple, got %+v", writeTuple.Condition)
	}
	assertIncProcessed(t, metrics, "payments")
}

func TestProcessRow_Success_WritesAndDeletes(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{
		ID:      "row-1",
		Service: "payments",
		Payload: encodeEnvelope(t,
			writeOp("user:u1", "viewer", "doc:d1"),
			deleteOp("user:u2", "editor", "doc:d2"),
		),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if !applier.called || len(applier.writes) != 1 || len(applier.deletes) != 1 {
		t.Fatalf("applier not called with expected tuples: %+v", applier)
	}
	if applier.writes[0].User != "user:u1" || applier.deletes[0].Object != "doc:d2" {
		t.Fatalf("unexpected mapped tuples: %+v", applier)
	}
	if repo.processedID != "row-1" || repo.processedService != "payments" {
		t.Fatalf("RecordProcessed not called correctly: %+v", repo)
	}
	if len(repo.processedWrites) != 1 || len(repo.processedDeletes) != 1 {
		t.Fatalf("bookkeeping tuples mismatch: %+v", repo)
	}
	assertIncProcessed(t, metrics, "payments")
}

func TestProcessRow_DecodeFailure_IsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{ID: "row-1", Service: "payments", Payload: []byte{0xff, 0xff, 0xff}}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if applier.called {
		t.Fatal("applier should not be called on decode failure")
	}
	if repo.failedID != "row-1" || repo.failedCode != "decode_failed" {
		t.Fatalf("expected permanent failure with decode_failed, got %+v", repo)
	}
	assertIncPermanentFailure(t, metrics, permanentFailureCall{service: "payments", messageID: "", code: "decode_failed"})
}

func TestProcessRow_TransientFGAError_Retries(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{err: fgaSdk.FgaApiRateLimitExceededError{}}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{
		ID:           "row-1",
		Service:      "payments",
		AttemptCount: 1,
		Payload:      encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if repo.retryID != "row-1" || !repo.retryIncAttempt {
		t.Fatalf("expected retry with attempt increment, got %+v", repo)
	}
	if repo.failedID != "" {
		t.Fatalf("row should not be failed on transient error: %+v", repo)
	}
	assertIncRetry(t, metrics, "payments")
}

func TestProcessRow_TransientButRetriesExhausted_Fails(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{err: fgaSdk.FgaApiRateLimitExceededError{}}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 3, metrics)

	// AttemptCount 2, +1 = 3 == maxAttempts → fail.
	row := permissions.ClaimedRow{
		ID:           "row-1",
		Service:      "payments",
		AttemptCount: 2,
		Payload:      encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if repo.failedID != "row-1" || repo.failedCode != "openfga_write_failed" {
		t.Fatalf("expected failed after exhausting retries, got %+v", repo)
	}
	if repo.retryID != "" {
		t.Fatalf("row should not be retried when exhausted: %+v", repo)
	}
	assertIncPermanentFailure(t, metrics, permanentFailureCall{service: "payments", messageID: "", code: "openfga_write_failed"})
}

func TestProcessRow_ValidationError_IsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{err: fgaSdk.FgaApiValidationError{}}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{
		ID:      "row-1",
		Service: "payments",
		Payload: encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if repo.failedID != "row-1" || repo.failedCode != "openfga_write_rejected" {
		t.Fatalf("expected permanent failure on validation error, got %+v", repo)
	}
	if repo.retryID != "" {
		t.Fatalf("validation error must not be retried: %+v", repo)
	}
	assertIncPermanentFailure(t, metrics, permanentFailureCall{service: "payments", messageID: "", code: "openfga_write_rejected"})
}

func TestProcessRow_BookkeepingFailure_RetriesWithoutAttemptIncrement(t *testing.T) {
	repo := &fakeRepo{recordProcessedErr: errors.New("db down")}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{
		ID:           "row-1",
		Service:      "payments",
		AttemptCount: 4, // near the limit: must still not fail
		Payload:      encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if repo.retryID != "row-1" || repo.retryIncAttempt {
		t.Fatalf("expected retry WITHOUT attempt increment after bookkeeping failure, got %+v", repo)
	}
	if repo.failedID != "" {
		t.Fatalf("row must not be failed after a successful OpenFGA write: %+v", repo)
	}
	if repo.retryCode != "bookkeeping_failed" {
		t.Fatalf("expected bookkeeping_failed code, got %q", repo.retryCode)
	}
	assertIncRetry(t, metrics, "payments")
}

func TestProcessRow_InvalidOperation_IsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	// An operation with an unspecified op type cannot be mapped.
	row := permissions.ClaimedRow{
		ID:      "row-1",
		Service: "payments",
		Payload: encodeEnvelope(t, &messagesv1.PermissionOperation{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_UNSPECIFIED,
			Subject:  "user:u1",
			Relation: "viewer",
			Object:   "doc:d1",
		}),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if applier.called {
		t.Fatal("applier should not be called when an operation cannot be mapped")
	}
	if repo.failedID != "row-1" || repo.failedCode != "invalid_operation" {
		t.Fatalf("expected permanent failure invalid_operation, got %+v", repo)
	}
	assertIncPermanentFailure(t, metrics, permanentFailureCall{service: "payments", messageID: "", code: "invalid_operation"})
}

func TestProcessRow_LogsCorrelationID_OnSuccess(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	logger, buf := debugCapturingLogger(t)
	p := NewProcessor(repo, applier, listenDecoder(), 5, metrics, logger)

	corrID := "corr-1"
	row := permissions.ClaimedRow{
		ID:            "row-1",
		Service:       "payments",
		CorrelationID: &corrID,
		Payload:       encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry := findLogLine(t, buf, "Permission update processed")
	if got := entry["correlation_id"]; got != corrID {
		t.Errorf("expected correlation_id %q, got %v", corrID, got)
	}
}

func TestProcessRow_LogsCorrelationID_OnPermanentFailure(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	logger, buf := testutil.CapturingLogger(t)
	p := NewProcessor(repo, applier, listenDecoder(), 5, metrics, logger)

	corrID := "corr-2"
	row := permissions.ClaimedRow{
		ID:            "row-1",
		Service:       "payments",
		CorrelationID: &corrID,
		Payload:       []byte{0xff, 0xff, 0xff},
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry := findLogLine(t, buf, "Permanent processing failure")
	if got := entry["correlation_id"]; got != corrID {
		t.Errorf("expected correlation_id %q, got %v", corrID, got)
	}
}

func TestProcessRow_LogsCorrelationID_OnRetry(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{err: fgaSdk.FgaApiRateLimitExceededError{}}
	metrics := &fakeMetrics{}
	logger, buf := testutil.CapturingLogger(t)
	p := NewProcessor(repo, applier, listenDecoder(), 5, metrics, logger)

	corrID := "corr-3"
	row := permissions.ClaimedRow{
		ID:            "row-1",
		Service:       "payments",
		AttemptCount:  1,
		CorrelationID: &corrID,
		Payload:       encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry := findLogLine(t, buf, "Transient processing failure; scheduling retry")
	if got := entry["correlation_id"]; got != corrID {
		t.Errorf("expected correlation_id %q, got %v", corrID, got)
	}
}

func encodeResourceEnvelope(t *testing.T, tenant string, ops []*messagesv1.PermissionOperation, events ...*messagesv1.ResourceLifecycleEvent) []byte {
	t.Helper()
	env := &messagesv1.PermissionUpdateEnvelope{
		Service:        "svc-x",
		MessageId:      "msg-re",
		Operations:     ops,
		ResourceEvents: events,
	}
	if tenant != "" {
		tCopy := tenant
		env.Tenant = &tCopy
	}
	b, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("failed to marshal envelope: %v", err)
	}
	return b
}

func TestProcessRow_ResourceCreated_ExpandsRolesAndDeduplicates(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grants: map[string][]permissions.BackfillTupleGrant{
			"300:svc-x:svc-x/contract": {
				{RoleID: "role-admin", Relation: "can_delete"},
				{RoleID: "role-editor", Relation: "can_edit"},
				{RoleID: "role-admin", Relation: "can_delete"}, // duplicate grant
			},
		},
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(
		resRepo,
		applier,
		listenDecoder(),
		5,
		m,
		testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader),
	)

	row := permissions.ClaimedRow{
		ID:      "row-re-1",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300",
			[]*messagesv1.PermissionOperation{
				writeOp("user:creator", "can_edit", "svc-x/contract:1"),
				writeOp("role:role-admin#assignee", "can_delete", "svc-x/contract:1"), // overlaps with grant
			},
			&messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
				Object: "svc-x/contract:1",
			},
			&messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
				Object: "svc-x/contract:2",
			},
		),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// EnsureSystemRoles called once for the envelope's tenant.
	if len(ensurer.tenants) != 1 || ensurer.tenants[0] != "300" {
		t.Fatalf("EnsureSystemRoles tenants = %v, want [300]", ensurer.tenants)
	}

	// Deduplicated writes: user:creator + 2 role grants for contract:1 + 2 role grants for contract:2 = 5.
	if len(applier.writes) != 5 {
		t.Fatalf("expected 5 deduplicated writes, got %d: %+v", len(applier.writes), applier.writes)
	}
	for _, w := range applier.writes {
		if w.Condition != nil {
			t.Errorf("expected unconditioned write, got %+v", w.Condition)
		}
	}

	if len(resRepo.createdResources) != 2 {
		t.Fatalf("expected 2 createdResources, got %+v", resRepo.createdResources)
	}
	assertIncProcessed(t, m, "svc-x")
	events := m.resourceEvents()
	if len(events) != 2 || events[0] != (resourceEventCall{service: "svc-x", op: "created"}) || events[1] != (resourceEventCall{service: "svc-x", op: "created"}) {
		t.Fatalf("resource events = %v, want 2 created", events)
	}
}

func TestProcessRow_ResourceCreated_UnmappedType_IsPermanent(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{},
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader))

	row := permissions.ClaimedRow{
		ID:      "row-unmapped",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "tenant:300",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applier.called {
		t.Fatal("applier must not be called on unmapped resource type")
	}
	if len(ensurer.tenants) != 0 {
		t.Fatal("EnsureSystemRoles must not be called on unmapped resource type")
	}
	if resRepo.failedID != "row-unmapped" || resRepo.failedCode != "unmapped_resource_type" {
		t.Fatalf("expected permanent unmapped_resource_type, got %+v", resRepo)
	}
}

func TestProcessRow_ResourceDeleted_PurgesAllObjectTuples(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{
		tuples: map[string][]permissions.Tuple{
			"300:svc-x/contract:1": {
				{Subject: "role:r1#assignee", Relation: "can_view", Object: "svc-x/contract:1"},
				{Subject: "user:u1", Relation: "can_edit", Object: "svc-x/contract:1"},
			},
		},
	}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader))

	row := permissions.ClaimedRow{
		ID:      "row-del-1",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applier.deletes) != 2 {
		t.Fatalf("expected 2 deletes, got %d: %+v", len(applier.deletes), applier.deletes)
	}
	if len(resRepo.deletedResources) != 1 || resRepo.deletedResources[0].ObjectID != "1" {
		t.Fatalf("expected deletedResources for contract:1, got %+v", resRepo.deletedResources)
	}
	events := m.resourceEvents()
	if len(events) != 1 || events[0] != (resourceEventCall{service: "svc-x", op: "deleted"}) {
		t.Fatalf("resource events = %v, want 1 deleted", events)
	}
}

func TestProcessRow_ResourceDeleted_FallbackResourceOwnership_AndIdempotentEmpty(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{},
		ownsResource:     map[string]bool{"300:svc-x:svc-x/contract:999": true},
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{tuples: map[string][]permissions.Tuple{}}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader))

	row := permissions.ClaimedRow{
		ID:      "row-del-empty",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
			Object: "svc-x/contract:999",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(applier.deletes) != 0 {
		t.Fatalf("expected 0 deletes, got %d", len(applier.deletes))
	}
	if resRepo.processedID != "row-del-empty" {
		t.Fatalf("expected row to be marked processed, got %+v", resRepo)
	}
}

func TestProcessRow_ResourceDeleted_Unauthorized_IsPermanent(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{},
		ownsResource:     map[string]bool{},
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader))

	row := permissions.ClaimedRow{
		ID:      "row-unauth",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
			Object: "tenant:300",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applier.called {
		t.Fatal("applier must not be called on unauthorized delete")
	}
	if resRepo.failedID != "row-unauth" || resRepo.failedCode != "unauthorized_resource_type" {
		t.Fatalf("expected permanent unauthorized_resource_type, got %+v", resRepo)
	}
}

func TestProcessRow_ResourceExpansionTransientError_Retries(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grantsErr:        errors.New("postgres timeout"),
	}
	ensurer := &fakeRoleEnsurer{}
	reader := &fakeTupleReader{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer, reader))

	row := permissions.ClaimedRow{
		ID:           "row-db-err",
		Service:      "svc-x",
		AttemptCount: 1,
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resRepo.retryID != "row-db-err" || !resRepo.retryIncAttempt {
		t.Fatalf("expected retry with attempt increment, got %+v", resRepo)
	}
	assertIncRetry(t, m, "svc-x")
}

func TestProcessRow_ResourceEvent_UnconfiguredProcessor_IsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := newTestProcessor(repo, applier, 5, m)
	row := permissions.ClaimedRow{
		ID:      "row-unconf",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.failedID != "row-unconf" || repo.failedCode != "resource_backfill_unconfigured" {
		t.Fatalf("expected resource_backfill_unconfigured, got %+v", repo)
	}
}

func TestProcessRow_ResourceEvent_Malformed_IsPermanent(t *testing.T) {
	resRepo := &fakeResourceRepo{}
	p := NewProcessor(resRepo, &fakeApplier{}, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}, &fakeTupleReader{}))

	for name, ev := range map[string]*messagesv1.ResourceLifecycleEvent{
		"bad object": {Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "invalid"},
		"bad op":     {Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_UNSPECIFIED, Object: "svc-x/contract:1"},
	} {
		t.Run(name, func(t *testing.T) {
			resRepo.failedID = ""
			resRepo.failedCode = ""
			row := permissions.ClaimedRow{
				ID:      "row-bad",
				Service: "svc-x",
				Payload: encodeResourceEnvelope(t, "300", nil, ev),
			}
			if err := p.ProcessRow(context.Background(), row); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if resRepo.failedID != "row-bad" || resRepo.failedCode != "invalid_resource_event" {
				t.Fatalf("expected invalid_resource_event, got %+v", resRepo)
			}
		})
	}
}
func TestProcessRow_CoreGroupObject_IsPermanent(t *testing.T) {
	for _, op := range []*messagesv1.PermissionOperation{
		writeOp("user:u1", "member", "group:g-1"),
		deleteOp("user:u1", "member", "group:g-1"),
	} {
		repo := &fakeRepo{}
		applier := &fakeApplier{}
		metrics := &fakeMetrics{}
		p := newTestProcessor(repo, applier, 5, metrics)

		row := permissions.ClaimedRow{
			ID:      "row-group",
			Service: "payments",
			Payload: encodeEnvelope(t, op),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if applier.called {
			t.Fatal("applier must not be called for core group object")
		}
		if repo.failedID != "row-group" || repo.failedCode != "invalid_operation" {
			t.Fatalf("expected permanent invalid_operation, got %+v", repo)
		}
	}

	repo := &fakeRepo{}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)
	row := permissions.ClaimedRow{
		ID:      "row-scoped-group",
		Service: "support",
		Payload: encodeEnvelope(t, writeOp("user:u1", "member", "support/group:g-1")),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !applier.called || len(applier.writes) != 1 || applier.writes[0].Object != "support/group:g-1" {
		t.Fatalf("expected scoped support/group write to succeed, got %+v", applier)
	}
}

func TestProcessRow_CompensatesWritesForSoftDeletedRole(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	repo := &fakeRepo{deletedRoles: map[string]bool{roleID: true}}
	applier := &fakeApplier{}
	p := newTestProcessor(repo, applier, 5, &fakeMetrics{})

	row := permissions.ClaimedRow{
		ID:      "row-1",
		Service: "authorization-service",
		Payload: encodeEnvelope(t,
			writeOp("user:u1", "assignee", "role:"+roleID),
			writeOp("role:"+roleID+"#assignee", "can_edit", "generic-asset:doc-1"),
			writeOp("user:u2", "viewer", "doc:d2"),
			deleteOp("user:u3", "assignee", "role:"+roleID),
		),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(applier.writes) != 1 || applier.writes[0].User != "user:u2" {
		t.Fatalf("expected only the non-role write to survive, got %+v", applier.writes)
	}
	if len(applier.deletes) != 3 {
		t.Fatalf("expected the original delete plus two compensating deletes, got %+v", applier.deletes)
	}
	if len(repo.processedWrites) != 1 || repo.processedWrites[0].Subject != "user:u2" {
		t.Fatalf("bookkeeping must mirror the filtered writes, got %+v", repo.processedWrites)
	}
	if len(repo.processedDeletes) != 3 {
		t.Fatalf("bookkeeping must mirror compensating deletes, got %+v", repo.processedDeletes)
	}
}
func TestProcessRow_RoleCleanupDeletesUntilEmpty(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	repo := &fakeRepo{}
	applier := &fakeApplier{roleTuples: []client.ClientTupleKey{
		{User: "user:u1", Relation: "assignee", Object: "role:" + roleID},
		{User: "group:g1#member", Relation: "assignee", Object: "role:" + roleID},
		{User: "role:" + roleID + "#assignee", Relation: "can_edit", Object: "generic-asset:doc-1"},
	}}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "authorization-service",
		MessageId:      "msg-cleanup",
		IdempotencyKey: "cleanup-key",
		CleanupRoleId:  new(roleID),
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal cleanup envelope: %v", err)
	}
	row := permissions.ClaimedRow{ID: "row-cleanup", Service: "authorization-service", Payload: payload}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if repo.deletedRoleProjection != roleID {
		t.Fatalf("expected projection cleanup for %q, got %q", roleID, repo.deletedRoleProjection)
	}
	if repo.processedID != "row-cleanup" {
		t.Fatalf("expected cleanup row to be marked processed, got %q", repo.processedID)
	}
	if applier.readCalls < 2 {
		t.Fatalf("expected cleanup to re-read until empty, got %d reads", applier.readCalls)
	}
	if len(metrics.cleanupBatchCalls) != 1 {
		t.Fatalf("expected one cleanup batch metric, got %d", len(metrics.cleanupBatchCalls))
	}
}

func TestNormalizeTupleBatch(t *testing.T) {
	t.Run("rejects oversized batches", func(t *testing.T) {
		writes := make([]client.ClientTupleKey, 101)
		if _, _, err := normalizeTupleBatch(writes, nil); err == nil {
			t.Fatal("expected oversized batch to fail")
		}
	})

	t.Run("rejects write delete overlap", func(t *testing.T) {
		tuple := client.ClientTupleKey{User: "user:u1", Relation: "viewer", Object: "doc:d1"}
		del := client.ClientTupleKeyWithoutCondition{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object}
		if _, _, err := normalizeTupleBatch([]client.ClientTupleKey{tuple}, []client.ClientTupleKeyWithoutCondition{del}); err == nil {
			t.Fatal("expected overlapping write/delete to fail")
		}
	})

	t.Run("deduplicates writes and deletes", func(t *testing.T) {
		tuple := client.ClientTupleKey{User: "user:u1", Relation: "viewer", Object: "doc:d1"}
		writes, deletes, err := normalizeTupleBatch(
			[]client.ClientTupleKey{tuple, tuple},
			[]client.ClientTupleKeyWithoutCondition{{User: "user:u2", Relation: "viewer", Object: "doc:d2"}, {User: "user:u2", Relation: "viewer", Object: "doc:d2"}},
		)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(writes) != 1 || len(deletes) != 1 {
			t.Fatalf("expected deduplicated batch, got %d writes and %d deletes", len(writes), len(deletes))
		}
	})
}

func TestProcessRow_BookkeepingFailureThenRoleDeleteCompensatesOnRetry(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	repo := &fakeRepo{
		recordProcessedErr: errors.New("pg down"),
		deletedRoles:       map[string]bool{},
	}
	applier := &fakeApplier{}
	metrics := &fakeMetrics{}
	p := newTestProcessor(repo, applier, 5, metrics)

	row := permissions.ClaimedRow{
		ID:      "row-race",
		Service: "authorization-service",
		Payload: encodeEnvelope(t, writeOp("user:u1", "assignee", "role:"+roleID)),
	}

	// Attempt 1: OpenFGA apply succeeds, bookkeeping fails -> retry without counting against attempts.
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("attempt 1 unexpected error: %v", err)
	}
	if repo.retryCode != "bookkeeping_failed" || repo.retryIncAttempt {
		t.Fatalf("expected bookkeeping_failed retry with incAttempt=false, got (%q, %t)", repo.retryCode, repo.retryIncAttempt)
	}
	if len(applier.writes) != 1 || len(applier.deletes) != 0 {
		t.Fatalf("attempt 1 expected 1 write and 0 deletes, got %d writes and %d deletes", len(applier.writes), len(applier.deletes))
	}

	// Role is soft-deleted before retry; bookkeeping recovers.
	repo.deletedRoles[roleID] = true
	repo.recordProcessedErr = nil

	// Attempt 2: previously applied write becomes an idempotent compensating delete.
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("attempt 2 unexpected error: %v", err)
	}
	if len(applier.writes) != 0 || len(applier.deletes) != 1 {
		t.Fatalf("attempt 2 expected 0 writes and 1 compensating delete, got %d writes and %d deletes", len(applier.writes), len(applier.deletes))
	}
	if len(metrics.compensatingDelCalls) != 1 {
		t.Fatalf("expected 1 compensating delete metric, got %d", len(metrics.compensatingDelCalls))
	}
}

func TestProcessRow_LegacyEnvelopeWithoutCleanupRoleID(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	p := newTestProcessor(repo, applier, 5, &fakeMetrics{})

	payload := encodeEnvelope(t, writeOp("user:u1", "viewer", "doc:d1"))
	var decoded messagesv1.PermissionUpdateEnvelope
	if err := proto.Unmarshal(payload, &decoded); err != nil {
		t.Fatalf("unmarshal legacy envelope: %v", err)
	}
	if decoded.GetCleanupRoleId() != "" {
		t.Fatalf("expected empty cleanup_role_id on legacy envelope, got %q", decoded.GetCleanupRoleId())
	}

	if err := p.ProcessRow(context.Background(), permissions.ClaimedRow{ID: "row-legacy", Service: "payments", Payload: payload}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.processedID != "row-legacy" {
		t.Fatalf("expected legacy row processed, got %q", repo.processedID)
	}
}
