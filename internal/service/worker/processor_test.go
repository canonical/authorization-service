// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	fgaSdk "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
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

	recordProcessedErr  error
	deleteProjectionErr error
	deletedRoles        map[string]bool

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
	if f.deleteProjectionErr != nil {
		return f.deleteProjectionErr
	}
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

	createdResources      []permissions.ResourceRecord
	deletedResources      []permissions.ResourceRecord
	mirrorErr             error
	deleteObjTuplesErr    error
	deleteGroupSubjectErr error
	deletedTupleObjects   []string
	deletedGroupSubjects  []string
	mirroredWrites        [][]permissions.Tuple
	mirroredDeletes       [][]permissions.Tuple
	mirroredCreated       [][]permissions.ResourceRecord
	onMirrorDeletes       func(deletes []permissions.Tuple)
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

func (f *fakeResourceRepo) MirrorResourceChunk(
	_ context.Context,
	_, _ string,
	writes, deletes []permissions.Tuple,
	createdResources []permissions.ResourceRecord,
) error {
	f.calls = append(f.calls, "MirrorResourceChunk")
	if f.mirrorErr != nil {
		return f.mirrorErr
	}
	f.mirroredWrites = append(f.mirroredWrites, writes)
	f.mirroredDeletes = append(f.mirroredDeletes, deletes)
	f.mirroredCreated = append(f.mirroredCreated, createdResources)
	if f.onMirrorDeletes != nil && len(deletes) > 0 {
		f.onMirrorDeletes(deletes)
	}
	return nil
}

func (f *fakeResourceRepo) DeleteObjectTuples(_ context.Context, objectType, objectID string) error {
	f.calls = append(f.calls, "DeleteObjectTuples")
	if f.deleteObjTuplesErr != nil {
		return f.deleteObjTuplesErr
	}
	f.deletedTupleObjects = append(f.deletedTupleObjects, objectType+":"+objectID)
	return nil
}

func (f *fakeResourceRepo) DeleteGroupSubjectTuples(_ context.Context, groupID string) error {
	f.calls = append(f.calls, "DeleteGroupSubjectTuples")
	if f.deleteGroupSubjectErr != nil {
		return f.deleteGroupSubjectErr
	}
	f.deletedGroupSubjects = append(f.deletedGroupSubjects, groupID)
	return nil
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

// fakeApplier records the tuples applied and returns a configurable error.
type fakeApplier struct {
	err              error
	readObjErr       error
	readSubjectErr   error
	applyFn          func(call int, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error
	applyCalls       int
	writes           []client.ClientTupleKey
	deletes          []client.ClientTupleKeyWithoutCondition
	allWrites        []client.ClientTupleKey
	allDeletes       []client.ClientTupleKeyWithoutCondition
	called           bool
	roleTuples       []client.ClientTupleKey
	objectTuples     map[string][]client.ClientTupleKey
	readCalls        int
	readObjCalls     int
	readSubjectCalls int
}

func (a *fakeApplier) ApplyTuples(_ context.Context, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error {
	a.called = true
	a.applyCalls++
	a.writes = writes
	a.deletes = deletes
	a.allWrites = append(a.allWrites, writes...)
	a.allDeletes = append(a.allDeletes, deletes...)
	if a.applyFn != nil {
		if err := a.applyFn(a.applyCalls, writes, deletes); err != nil {
			return err
		}
	}
	if a.err != nil {
		return a.err
	}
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
	if len(deletes) > 0 && len(a.objectTuples) > 0 {
		for _, d := range deletes {
			for _, key := range []string{d.Object, d.User} {
				list := a.objectTuples[key]
				if len(list) == 0 {
					continue
				}
				filtered := list[:0]
				for _, cur := range list {
					if cur.User == d.User && cur.Relation == d.Relation && cur.Object == d.Object {
						continue
					}
					filtered = append(filtered, cur)
				}
				a.objectTuples[key] = filtered
			}
		}
	}
	return nil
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

func (a *fakeApplier) ReadObjectTuples(_ context.Context, object string) ([]client.ClientTupleKey, error) {
	a.readObjCalls++
	if a.readObjErr != nil {
		return nil, a.readObjErr
	}
	all := a.objectTuples[object]
	if len(all) > maxTuplesPerWrite {
		return append([]client.ClientTupleKey(nil), all[:maxTuplesPerWrite]...), nil
	}
	return append([]client.ClientTupleKey(nil), all...), nil
}

func (a *fakeApplier) ReadGroupSubjectTuples(_ context.Context, groupID string) ([]client.ClientTupleKey, error) {
	a.readSubjectCalls++
	if a.readSubjectErr != nil {
		return nil, a.readSubjectErr
	}
	all := a.objectTuples["group:"+groupID+"#member"]
	if len(all) > maxTuplesPerWrite {
		return append([]client.ClientTupleKey(nil), all[:maxTuplesPerWrite]...), nil
	}
	return append([]client.ClientTupleKey(nil), all...), nil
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
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(
		resRepo,
		applier,
		listenDecoder(),
		5,
		m,
		testLogger(),
		WithResourceBackfill(resRepo, ensurer),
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

func TestProcessRow_ResourceCreated_UnmappedType_SkippedPreservingOperations(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{},
	}
	ensurer := &fakeRoleEnsurer{}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer))

	row := permissions.ClaimedRow{
		ID:      "row-unmapped",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300",
			[]*messagesv1.PermissionOperation{{
				Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
				Subject:  "user:creator",
				Relation: "can_delete",
				Object:   "svc-x/unmapped:1",
			}},
			&messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
				Object: "svc-x/unmapped:1",
			},
		),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resRepo.failedID != "" {
		t.Fatalf("expected row not to fail, got failedID=%q code=%q", resRepo.failedID, resRepo.failedCode)
	}
	if len(ensurer.tenants) != 0 {
		t.Fatal("EnsureSystemRoles must not be called when all CREATED events are unmapped")
	}
	if resRepo.processedID != "row-unmapped" {
		t.Fatalf("expected row-unmapped to be marked processed, got %q", resRepo.processedID)
	}
	if len(applier.writes) != 1 || applier.writes[0].User != "user:creator" {
		t.Fatalf("expected bundled creator operation to be applied, got writes=%+v", applier.writes)
	}
	if len(resRepo.createdResources) != 0 {
		t.Fatalf("unmapped resource must not be tracked in authorization_resources, got %+v", resRepo.createdResources)
	}
	events := m.resourceEvents()
	if len(events) != 1 || events[0] != (resourceEventCall{service: "svc-x", op: "created_unmapped_skipped"}) {
		t.Fatalf("resource events = %+v, want [created_unmapped_skipped]", events)
	}
}

func TestProcessRow_ResourceDeleted_PurgesAllObjectTuples(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
	}
	ensurer := &fakeRoleEnsurer{}
	applier := &fakeApplier{
		objectTuples: map[string][]client.ClientTupleKey{
			"svc-x/contract:1": {
				{User: "role:r1#assignee", Relation: "can_view", Object: "svc-x/contract:1"},
				{User: "user:u1", Relation: "can_edit", Object: "svc-x/contract:1"},
			},
		},
	}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer))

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
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer))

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
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer))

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
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, ensurer))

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
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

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
	const validGID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, op := range []*messagesv1.PermissionOperation{
		writeOp("user:u1", "member", "group:"+validGID),
		deleteOp("user:u1", "member", "group:"+validGID),
		writeOp("user:u1", "can_view", "group:g-1"),
		writeOp("user:u1", "can_view", "group:AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"),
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
			t.Fatal("applier must not be called for invalid core group object")
		}
		if repo.failedID != "row-group" || repo.failedCode != "invalid_operation" {
			t.Fatalf("expected permanent invalid_operation, got %+v", repo)
		}
	}

	// Non-UUID group in ResourceLifecycleEvent fails permanently as invalid_resource_event.
	{
		repo := &fakeRepo{}
		applier := &fakeApplier{}
		metrics := &fakeMetrics{}
		p := NewProcessor(repo, applier, listenDecoder(), 5, metrics, testLogger(),
			WithResourceBackfill(&fakeResourceRepo{}, &fakeRoleEnsurer{}))
		row := permissions.ClaimedRow{
			ID:      "row-group-event",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
				Object: "group:g-1",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.failedID != "row-group-event" || repo.failedCode != "invalid_resource_event" {
			t.Fatalf("expected permanent invalid_resource_event, got %+v", repo)
		}
	}
}

func TestProcessRow_CoreGroupObject_NonMemberAllowed(t *testing.T) {
	const validGID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	{
		repo := &fakeRepo{}
		applier := &fakeApplier{}
		metrics := &fakeMetrics{}
		p := newTestProcessor(repo, applier, 5, metrics)
		row := permissions.ClaimedRow{
			ID:      "row-group-can-view",
			Service: "payments",
			Payload: encodeEnvelope(t, writeOp("user:u1", "can_view", "group:"+validGID)),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !applier.called || len(applier.writes) != 1 || applier.writes[0].Object != "group:"+validGID {
			t.Fatalf("expected group can_view write to succeed, got %+v", applier)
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
	repo := &fakeRepo{deletedRoles: map[string]bool{roleID: true}}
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
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal cleanup envelope: %v", err)
	}
	cleanupRoleID := roleID
	row := permissions.ClaimedRow{ID: "row-cleanup", Service: "authorization-service", Payload: payload, CleanupRoleID: &cleanupRoleID}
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

func TestProcessRow_RoleCleanupGuards(t *testing.T) {
	const validRoleID = "00000000-0000-7000-8000-0000000000a1"
	payload := encodeEnvelope(t, writeOp("user:u1", "can_view", "generic-asset:a1"))

	t.Run("rejects non-UUID platform role", func(t *testing.T) {
		repo := &fakeRepo{deletedRoles: map[string]bool{"admin": true}}
		applier := &fakeApplier{}
		p := newTestProcessor(repo, applier, 5, &fakeMetrics{})
		adminID := "admin"
		err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID:            "row-admin",
			Service:       "authorization-service",
			Payload:       payload,
			CleanupRoleID: &adminID,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.failedCode != "invalid_cleanup" {
			t.Fatalf("expected invalid_cleanup, got %q", repo.failedCode)
		}
		if applier.readCalls != 0 {
			t.Fatalf("expected no OpenFGA read calls, got %d", applier.readCalls)
		}
	})

	t.Run("rejects active role", func(t *testing.T) {
		repo := &fakeRepo{deletedRoles: map[string]bool{}}
		applier := &fakeApplier{}
		p := newTestProcessor(repo, applier, 5, &fakeMetrics{})
		roleID := validRoleID
		err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID:            "row-active",
			Service:       "authorization-service",
			Payload:       payload,
			CleanupRoleID: &roleID,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.failedCode != "invalid_cleanup" {
			t.Fatalf("expected invalid_cleanup, got %q", repo.failedCode)
		}
		if applier.readCalls != 0 {
			t.Fatalf("expected no OpenFGA read calls, got %d", applier.readCalls)
		}
	})

	t.Run("rejects non-management service row", func(t *testing.T) {
		repo := &fakeRepo{deletedRoles: map[string]bool{validRoleID: true}}
		applier := &fakeApplier{}
		p := newTestProcessor(repo, applier, 5, &fakeMetrics{})
		roleID := validRoleID
		err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID:            "row-payments",
			Service:       "payments",
			Payload:       payload,
			CleanupRoleID: &roleID,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.failedCode != "invalid_cleanup" {
			t.Fatalf("expected invalid_cleanup, got %q", repo.failedCode)
		}
	})

	t.Run("logs and records retry when cleanup bookkeeping fails", func(t *testing.T) {
		repo := &fakeRepo{
			deletedRoles:       map[string]bool{validRoleID: true},
			recordProcessedErr: errors.New("pg down"),
		}
		applier := &fakeApplier{}
		metrics := &fakeMetrics{}
		p := newTestProcessor(repo, applier, 5, metrics)
		roleID := validRoleID
		err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID:            "row-retry",
			Service:       "authorization-service",
			Payload:       payload,
			CleanupRoleID: &roleID,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.retryCode != "bookkeeping_failed" || repo.retryIncAttempt {
			t.Fatalf("expected bookkeeping_failed without attempt increment, got (%q, %t)", repo.retryCode, repo.retryIncAttempt)
		}
		if len(metrics.retryCalls) != 1 {
			t.Fatalf("expected 1 retry metric call, got %d", len(metrics.retryCalls))
		}
	})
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

func TestProcessRow_NormalEnvelopeWithoutCleanupRoleID(t *testing.T) {
	repo := &fakeRepo{}
	applier := &fakeApplier{}
	p := newTestProcessor(repo, applier, 5, &fakeMetrics{})

	payload := encodeEnvelope(t, writeOp("user:u1", "can_view", "generic-asset:d1"))
	if err := p.ProcessRow(context.Background(), permissions.ClaimedRow{ID: "row-normal", Service: "payments", Payload: payload}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if repo.processedID != "row-normal" {
		t.Fatalf("expected row processed, got %q", repo.processedID)
	}
}

func TestProcessRow_RoleCleanupMultiBatchAndProjectionRetry(t *testing.T) {
	const roleID = "00000000-0000-7000-8000-0000000000a1"
	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "authorization-service",
		MessageId:      "msg-cleanup-multi",
		IdempotencyKey: "cleanup-multi",
	}
	payload, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal cleanup envelope: %v", err)
	}
	cleanupRoleID := roleID

	t.Run("deletes more than 100 tuples across multiple batches", func(t *testing.T) {
		tuples := make([]client.ClientTupleKey, 105)
		for i := range tuples {
			tuples[i] = client.ClientTupleKey{
				User:     "user:u" + strings.Repeat("x", 1) + string(rune('a'+i%26)),
				Relation: "assignee",
				Object:   "role:" + roleID,
			}
			tuples[i].User = "user:u-" + time.Now().Format("150405") + "-" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		}
		repo := &fakeRepo{deletedRoles: map[string]bool{roleID: true}}
		applier := &fakeApplier{roleTuples: tuples}
		metrics := &fakeMetrics{}
		p := newTestProcessor(repo, applier, 5, metrics)
		if err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID: "row-multi", Service: "authorization-service", Payload: payload, CleanupRoleID: &cleanupRoleID,
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.processedID != "row-multi" {
			t.Fatalf("expected processed, got %q", repo.processedID)
		}
		if len(metrics.cleanupBatchCalls) != 2 {
			t.Fatalf("expected 2 cleanup batches for 105 tuples, got %d", len(metrics.cleanupBatchCalls))
		}
		if applier.readCalls != 3 {
			t.Fatalf("expected 3 read calls (100, 5, 0), got %d", applier.readCalls)
		}
	})

	t.Run("retries DeleteRoleProjection failure without incrementing attempt count", func(t *testing.T) {
		repo := &fakeRepo{
			deletedRoles:        map[string]bool{roleID: true},
			deleteProjectionErr: errors.New("pg timeout"),
		}
		applier := &fakeApplier{}
		metrics := &fakeMetrics{}
		p := newTestProcessor(repo, applier, 1, metrics)
		if err := p.ProcessRow(context.Background(), permissions.ClaimedRow{
			ID: "row-proj-err", Service: "authorization-service", Payload: payload, CleanupRoleID: &cleanupRoleID,
		}); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if repo.retryCode != "cleanup_projection_failed" || repo.retryIncAttempt {
			t.Fatalf("expected cleanup_projection_failed with incAttempt=false, got (%q, %t)", repo.retryCode, repo.retryIncAttempt)
		}
		if repo.failedID != "" {
			t.Fatalf("must not mark failed on post-OpenFGA projection retry, got %q", repo.failedID)
		}
	})
}

func TestTypeAcceptsSubject(t *testing.T) {
	roleRef := fgaSdk.RelationReference{Type: "role"}
	roleRef.SetRelation("assignee")
	userRef := fgaSdk.RelationReference{Type: "user"}

	withRole := fgaSdk.TypeDefinition{
		Type:      "generic-asset",
		Relations: &map[string]fgaSdk.Userset{"can_edit": {}},
		Metadata: &fgaSdk.Metadata{
			Relations: &map[string]fgaSdk.RelationMetadata{
				"can_edit": {DirectlyRelatedUserTypes: &[]fgaSdk.RelationReference{userRef, roleRef}},
			},
		},
	}
	if !typeAcceptsSubject(withRole, "role", "assignee") {
		t.Fatal("expected generic-asset to accept subject role#assignee")
	}

	withoutRole := fgaSdk.TypeDefinition{
		Type:      "support/group",
		Relations: &map[string]fgaSdk.Userset{"member": {}},
		Metadata: &fgaSdk.Metadata{
			Relations: &map[string]fgaSdk.RelationMetadata{
				"member": {DirectlyRelatedUserTypes: &[]fgaSdk.RelationReference{userRef}},
			},
		},
	}
	if typeAcceptsSubject(withoutRole, "role", "assignee") {
		t.Fatal("expected support/group not to accept subject role#assignee")
	}
}

func makeBulkGrants(n int) []permissions.BackfillTupleGrant {
	grants := make([]permissions.BackfillTupleGrant, n)
	for i := range n {
		grants[i] = permissions.BackfillTupleGrant{
			RoleID:   fmt.Sprintf("role-%03d", i),
			Relation: "can_view",
		}
	}
	return grants
}

func TestProcessRow_MultiChunk_MirrorsEachChunkAndCompletes(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grants:           map[string][]permissions.BackfillTupleGrant{"300:svc-x:svc-x/contract": makeBulkGrants(120)},
	}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

	row := permissions.ClaimedRow{
		ID:      "row-chunk-ok",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applier.applyCalls != 2 {
		t.Fatalf("applyCalls = %d, want 2", applier.applyCalls)
	}
	if len(resRepo.mirroredWrites) != 1 || len(resRepo.mirroredWrites[0]) != 100 {
		t.Fatalf("mirroredWrites = %d chunks, want 1 chunk of 100", len(resRepo.mirroredWrites))
	}
	if len(resRepo.mirroredCreated) != 1 || len(resRepo.mirroredCreated[0]) != 1 {
		t.Fatalf("expected created resource mirrored with chunk 1, got %+v", resRepo.mirroredCreated)
	}
	if resRepo.processedID != "row-chunk-ok" || len(resRepo.processedWrites) != 20 {
		t.Fatalf("final chunk processedID=%q writes=%d, want 20", resRepo.processedID, len(resRepo.processedWrites))
	}
	if len(resRepo.createdResources) != 0 {
		t.Fatalf("expected no duplicate createdResources on final chunk, got %+v", resRepo.createdResources)
	}
}

func TestProcessRow_MultiChunk_Chunk2PermanentFailure_Chunk1Mirrored(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grants:           map[string][]permissions.BackfillTupleGrant{"300:svc-x:svc-x/contract": makeBulkGrants(120)},
	}
	applier := &fakeApplier{
		applyFn: func(call int, _ []client.ClientTupleKey, _ []client.ClientTupleKeyWithoutCondition) error {
			if call == 2 {
				return fgaSdk.FgaApiValidationError{}
			}
			return nil
		},
	}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

	row := permissions.ClaimedRow{
		ID:      "row-chunk-fail",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(resRepo.mirroredWrites) != 1 || len(resRepo.mirroredWrites[0]) != 100 {
		t.Fatalf("expected chunk 1 (100 tuples) mirrored before failure, got %d chunks", len(resRepo.mirroredWrites))
	}
	if resRepo.failedID != "row-chunk-fail" || resRepo.failedCode != "openfga_write_rejected" {
		t.Fatalf("expected permanent openfga_write_rejected, got failedID=%q code=%q", resRepo.failedID, resRepo.failedCode)
	}
}

func TestProcessRow_MultiChunk_MirrorErrorStopsBeforeNextChunk(t *testing.T) {
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grants:           map[string][]permissions.BackfillTupleGrant{"300:svc-x:svc-x/contract": makeBulkGrants(120)},
		mirrorErr:        errors.New("postgres down"),
	}
	applier := &fakeApplier{}
	m := &fakeMetrics{}

	p := NewProcessor(resRepo, applier, listenDecoder(), 5, m, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

	row := permissions.ClaimedRow{
		ID:      "row-chunk-pg-err",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:1",
		}),
	}

	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applier.applyCalls != 1 {
		t.Fatalf("applyCalls = %d, want 1 (must stop before chunk 2 on PG mirror error)", applier.applyCalls)
	}
	if resRepo.retryID != "row-chunk-pg-err" || resRepo.retryIncAttempt {
		t.Fatalf("expected bookkeeping retry with incAttempt=false, got retryID=%q inc=%v", resRepo.retryID, resRepo.retryIncAttempt)
	}
}

func TestProcessRow_IntraEnvelopeResourceLifecycleOrdering(t *testing.T) {
	t.Run("DELETED then CREATED supersedes recreated grants and keeps resource created", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
			grants: map[string][]permissions.BackfillTupleGrant{
				"300:svc-x:svc-x/contract": {
					{RoleID: "r-admin", Relation: "can_delete"},
					{RoleID: "r-viewer", Relation: "can_view"},
				},
			},
		}
		var callOrder []string
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"svc-x/contract:1": {
					{User: "role:r-admin#assignee", Relation: "can_delete", Object: "svc-x/contract:1"},
					{User: "user:alice", Relation: "can_view", Object: "svc-x/contract:1"},
				},
			},
			applyFn: func(_ int, writes []client.ClientTupleKey, deletes []client.ClientTupleKeyWithoutCondition) error {
				if len(deletes) > 0 {
					callOrder = append(callOrder, "delete")
				}
				if len(writes) > 0 {
					callOrder = append(callOrder, "write")
				}
				return nil
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-del-create",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil,
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:1"},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "svc-x/contract:1"},
			),
		}

		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.failedID != "" {
			t.Fatalf("unexpected permanent failure: %s", resRepo.failedCode)
		}
		// Pre-existing tuples (role:r-admin and user:alice) must be drained BEFORE
		// the recreated role grants (r-admin, r-viewer) are written.
		if len(callOrder) != 2 || callOrder[0] != "delete" || callOrder[1] != "write" {
			t.Fatalf("callOrder = %v, want [delete write]", callOrder)
		}
		wantDeletes := []client.ClientTupleKeyWithoutCondition{
			{User: "role:r-admin#assignee", Relation: "can_delete", Object: "svc-x/contract:1"},
			{User: "user:alice", Relation: "can_view", Object: "svc-x/contract:1"},
		}
		if len(applier.allDeletes) != len(wantDeletes) || applier.allDeletes[0] != wantDeletes[0] || applier.allDeletes[1] != wantDeletes[1] {
			t.Fatalf("allDeletes = %+v, want %+v", applier.allDeletes, wantDeletes)
		}
		wantWrites := []client.ClientTupleKey{
			{User: "role:r-admin#assignee", Relation: "can_delete", Object: "svc-x/contract:1"},
			{User: "role:r-viewer#assignee", Relation: "can_view", Object: "svc-x/contract:1"},
		}
		if len(applier.allWrites) != len(wantWrites) || applier.allWrites[0] != wantWrites[0] || applier.allWrites[1] != wantWrites[1] {
			t.Fatalf("allWrites = %+v, want %+v", applier.allWrites, wantWrites)
		}
		if len(resRepo.createdResources) != 1 || len(resRepo.deletedResources) != 0 {
			t.Fatalf("resources created=%+v deleted=%+v, want created=[contract:1] deleted=[]", resRepo.createdResources, resRepo.deletedResources)
		}
	})

	t.Run("CREATED then DELETED drops pending writes and records deleted", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
			grants: map[string][]permissions.BackfillTupleGrant{
				"300:svc-x:svc-x/contract": {
					{RoleID: "r-admin", Relation: "can_delete"},
				},
			},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"svc-x/contract:2": {
					{User: "user:stale", Relation: "can_view", Object: "svc-x/contract:2"},
				},
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-create-del",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300",
				[]*messagesv1.PermissionOperation{{
					Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
					Subject:  "user:bob",
					Relation: "can_view",
					Object:   "svc-x/contract:2",
				}},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "svc-x/contract:2"},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:2"},
			),
		}

		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(applier.writes) != 0 {
			t.Fatalf("writes = %+v, want 0 (dropped by trailing DELETED)", applier.writes)
		}
		if len(applier.deletes) != 1 || applier.deletes[0].User != "user:stale" {
			t.Fatalf("deletes = %+v, want pre-existing user:stale", applier.deletes)
		}
		if len(resRepo.createdResources) != 0 || len(resRepo.deletedResources) != 1 {
			t.Fatalf("resources created=%+v deleted=%+v, want created=[] deleted=[contract:2]", resRepo.createdResources, resRepo.deletedResources)
		}
	})
}

func TestProcessRow_ResourceExpandedWritesTooLarge_PermanentFailure(t *testing.T) {
	grants := makeBulkGrants(maxExpandedWritesPerWorkRow + 1)
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		grants:           map[string][]permissions.BackfillTupleGrant{"300:svc-x:svc-x/contract": grants},
	}
	applier := &fakeApplier{}
	p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

	row := permissions.ClaimedRow{
		ID:      "row-too-large",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
			Object: "svc-x/contract:huge",
		}),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if applier.called {
		t.Fatal("applier must not be called when expanded writes exceed limit")
	}
	if resRepo.failedID != "row-too-large" || resRepo.failedCode != "batch_too_large" {
		t.Fatalf("expected permanent batch_too_large, got id=%q code=%q", resRepo.failedID, resRepo.failedCode)
	}
}

func TestProcessRow_ResourceDeleted_PagedCleanupExceedingWriteCap(t *testing.T) {
	const total = maxExpandedWritesPerWorkRow + 50
	tuples := make([]client.ClientTupleKey, total)
	for i := range tuples {
		tuples[i] = client.ClientTupleKey{
			User:     fmt.Sprintf("user:u-%d", i),
			Relation: "can_view",
			Object:   "svc-x/contract:huge",
		}
	}
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
	}
	applier := &fakeApplier{
		objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:huge": tuples},
	}
	p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

	row := permissions.ClaimedRow{
		ID:      "row-huge-del",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
			Object: "svc-x/contract:huge",
		}),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resRepo.failedID != "" {
		t.Fatalf("huge DELETED must not fail permanently, got failedCode=%q", resRepo.failedCode)
	}
	if resRepo.processedID != "row-huge-del" {
		t.Fatalf("expected row-huge-del processed, got %q", resRepo.processedID)
	}
	if len(applier.allDeletes) != total {
		t.Fatalf("deleted %d tuples, want %d", len(applier.allDeletes), total)
	}
	if len(applier.objectTuples["svc-x/contract:huge"]) != 0 {
		t.Fatalf("expected all tuples drained, %d left", len(applier.objectTuples["svc-x/contract:huge"]))
	}
	if len(resRepo.deletedResources) != 1 || resRepo.deletedResources[0].ObjectID != "huge" {
		t.Fatalf("expected deletedResources for huge, got %+v", resRepo.deletedResources)
	}
}

func TestProcessRow_ResourceDeleted_YieldsAfterMaxDeleteBatches(t *testing.T) {
	tuples := make([]client.ClientTupleKey, 250)
	for i := range tuples {
		tuples[i] = client.ClientTupleKey{
			User:     fmt.Sprintf("user:u-%d", i),
			Relation: "can_view",
			Object:   "svc-x/contract:paged",
		}
	}
	resRepo := &fakeResourceRepo{
		ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
	}
	applier := &fakeApplier{
		objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:paged": tuples},
	}
	p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
		WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
	p.maxDeleteBatches = 2

	row := permissions.ClaimedRow{
		ID:      "row-yield",
		Service: "svc-x",
		Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
			Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
			Object: "svc-x/contract:paged",
		}),
	}
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if resRepo.retryID != "row-yield" || resRepo.retryCode != "object_delete_incomplete" || resRepo.retryIncAttempt {
		t.Fatalf("expected object_delete_incomplete retry with incAttempt=false, got id=%q code=%q inc=%v",
			resRepo.retryID, resRepo.retryCode, resRepo.retryIncAttempt)
	}
	if resRepo.processedID != "" || len(resRepo.deletedResources) != 0 {
		t.Fatalf("first claim must not mark processed or delete resource row: processedID=%q deletedResources=%+v",
			resRepo.processedID, resRepo.deletedResources)
	}
	if len(applier.objectTuples["svc-x/contract:paged"]) != 50 {
		t.Fatalf("expected 50 remaining tuples after 2 pages of 100, got %d", len(applier.objectTuples["svc-x/contract:paged"]))
	}

	// Second claim finishes the remaining 50 tuples and marks processed.
	resRepo.retryID = ""
	if err := p.ProcessRow(context.Background(), row); err != nil {
		t.Fatalf("second claim unexpected error: %v", err)
	}
	if resRepo.processedID != "row-yield" {
		t.Fatalf("expected processed on second claim, got %q", resRepo.processedID)
	}
	if len(applier.objectTuples["svc-x/contract:paged"]) != 0 {
		t.Fatalf("expected 0 remaining tuples after second claim, got %d", len(applier.objectTuples["svc-x/contract:paged"]))
	}
	if len(resRepo.deletedResources) != 1 || resRepo.deletedResources[0].ObjectID != "paged" {
		t.Fatalf("expected deletedResources=[paged], got %+v", resRepo.deletedResources)
	}
}

func TestProcessRow_ResourceDeleted_DrainFailureAndBoundaryPaths(t *testing.T) {
	makeTuples := func(obj string, n int) []client.ClientTupleKey {
		out := make([]client.ClientTupleKey, n)
		for i := range out {
			out[i] = client.ClientTupleKey{
				User:     fmt.Sprintf("user:u-%d", i),
				Relation: "can_view",
				Object:   obj,
			}
		}
		return out
	}

	t.Run("transient OpenFGA error on drain page counts attempt", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:t": makeTuples("svc-x/contract:t", 5)},
			err:          errors.New("openfga temporary timeout"),
		}
		metrics := &fakeMetrics{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, metrics, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-drain-transient",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:t",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryID != "row-drain-transient" || !resRepo.retryIncAttempt {
			t.Fatalf("expected retry with incAttempt=true, got id=%q inc=%v", resRepo.retryID, resRepo.retryIncAttempt)
		}
		if resRepo.processedID != "" {
			t.Fatalf("expected not processed, got processed=%q", resRepo.processedID)
		}
		assertIncRetry(t, metrics, "svc-x")
	})

	t.Run("permanent OpenFGA error on drain page fails row", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:p": makeTuples("svc-x/contract:p", 5)},
			err:          fgaSdk.FgaApiValidationError{},
		}
		metrics := &fakeMetrics{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, metrics, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-drain-perm",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:p",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.failedID != "row-drain-perm" {
			t.Fatalf("expected permanent failure, got failedID=%q", resRepo.failedID)
		}
		assertIncPermanentFailure(t, metrics, permanentFailureCall{service: "svc-x", code: "openfga_write_rejected"})
	})

	t.Run("mirror failure on drain page retries without attempt and stops reading", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
			mirrorErr:        errors.New("pg connection reset"),
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:m": makeTuples("svc-x/contract:m", 250)},
		}
		metrics := &fakeMetrics{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, metrics, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-drain-mirror-err",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:m",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryID != "row-drain-mirror-err" || resRepo.retryCode != "bookkeeping_failed" || resRepo.retryIncAttempt {
			t.Fatalf("expected bookkeeping_failed with incAttempt=false, got id=%q code=%q inc=%v",
				resRepo.retryID, resRepo.retryCode, resRepo.retryIncAttempt)
		}
		if applier.readObjCalls != 1 || applier.applyCalls != 1 {
			t.Fatalf("expected stop after 1 page, got readObjCalls=%d applyCalls=%d", applier.readObjCalls, applier.applyCalls)
		}
	})

	t.Run("read failure records object_delete_read_failed", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{readObjErr: errors.New("openfga read timeout")}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-drain-read-err",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:r",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryID != "row-drain-read-err" || resRepo.retryCode != "object_delete_read_failed" || !resRepo.retryIncAttempt {
			t.Fatalf("expected object_delete_read_failed retry with incAttempt=true, got id=%q code=%q inc=%v",
				resRepo.retryID, resRepo.retryCode, resRepo.retryIncAttempt)
		}
		if applier.called {
			t.Fatal("applier must not be called on read error")
		}
	})

	t.Run("exact maxDeleteBatches full pages completes without yielding", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:exact": makeTuples("svc-x/contract:exact", 200)},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		p.maxDeleteBatches = 2

		row := permissions.ClaimedRow{
			ID:      "row-drain-exact",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:exact",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryID != "" || resRepo.processedID != "row-drain-exact" {
			t.Fatalf("expected processed without yield, got processedID=%q retryID=%q", resRepo.processedID, resRepo.retryID)
		}
		if len(applier.allDeletes) != 200 {
			t.Fatalf("deleted %d tuples, want 200", len(applier.allDeletes))
		}
		if applier.readSubjectCalls != 0 {
			t.Fatalf("expected non-group delete not to call ReadGroupSubjectTuples, got %d", applier.readSubjectCalls)
		}
	})

	t.Run("shared page budget bounds multiple DELETED objects in one claim", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"svc-x/contract:o1": makeTuples("svc-x/contract:o1", 200),
				"svc-x/contract:o2": makeTuples("svc-x/contract:o2", 200),
				"svc-x/contract:o3": makeTuples("svc-x/contract:o3", 200),
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		p.maxDeleteBatches = 2

		row := permissions.ClaimedRow{
			ID:      "row-drain-multi",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil,
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:o1"},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:o2"},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:o3"},
			),
		}
		// Claim 1: drains o1 (2 pages) and yields before touching o2.
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 1 unexpected error: %v", err)
		}
		if resRepo.retryCode != "object_delete_incomplete" || applier.applyCalls != 2 || resRepo.processedID != "" {
			t.Fatalf("claim 1 want yield after 2 pages, got retryCode=%q applyCalls=%d processedID=%q",
				resRepo.retryCode, applier.applyCalls, resRepo.processedID)
		}
		// Claim 2: drains o2 (2 pages) and yields before touching o3.
		resRepo.retryID, resRepo.retryCode = "", ""
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 2 unexpected error: %v", err)
		}
		if resRepo.retryCode != "object_delete_incomplete" || applier.applyCalls != 4 || resRepo.processedID != "" {
			t.Fatalf("claim 2 want yield after 4 total pages, got retryCode=%q applyCalls=%d processedID=%q",
				resRepo.retryCode, applier.applyCalls, resRepo.processedID)
		}
		// Claim 3: drains o3 (2 pages) and marks processed.
		resRepo.retryID, resRepo.retryCode = "", ""
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 3 unexpected error: %v", err)
		}
		if resRepo.processedID != "row-drain-multi" || applier.applyCalls != 6 || len(resRepo.deletedResources) != 3 {
			t.Fatalf("claim 3 want processed after 6 pages with 3 deletedResources, got processed=%q calls=%d deleted=%d",
				resRepo.processedID, applier.applyCalls, len(resRepo.deletedResources))
		}
	})

	t.Run("resume does not re-apply envelope writes when DELETED yields", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{"svc-x/contract:big": makeTuples("svc-x/contract:big", 250)},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		p.maxDeleteBatches = 2

		row := permissions.ClaimedRow{
			ID:      "row-drain-with-writes",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300",
				[]*messagesv1.PermissionOperation{
					{
						Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
						Subject:  "user:alice",
						Relation: "can_view",
						Object:   "svc-x/contract:other",
					},
				},
				&messagesv1.ResourceLifecycleEvent{
					Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
					Object: "svc-x/contract:big",
				},
			),
		}

		// Claim 1: drains 200 tuples and yields BEFORE applying alice's write.
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 1 unexpected error: %v", err)
		}
		if resRepo.retryCode != "object_delete_incomplete" || resRepo.processedID != "" {
			t.Fatalf("claim 1 want yield, got retryCode=%q processedID=%q", resRepo.retryCode, resRepo.processedID)
		}
		if len(applier.allWrites) != 0 {
			t.Fatalf("claim 1 must not apply envelope writes before drain completes, got %+v", applier.allWrites)
		}

		// Claim 2: finishes draining the remaining 50 tuples and applies alice's write once.
		resRepo.retryID, resRepo.retryCode = "", ""
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 2 unexpected error: %v", err)
		}
		if resRepo.processedID != "row-drain-with-writes" {
			t.Fatalf("claim 2 want processed, got %q", resRepo.processedID)
		}
		if len(applier.allWrites) != 1 || applier.allWrites[0].User != "user:alice" {
			t.Fatalf("want alice write applied exactly once, got %+v", applier.allWrites)
		}
	})

	t.Run("DELETED then CREATED sweeps stale mirror rows on retry after MirrorResourceChunk failure", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
			grants: map[string][]permissions.BackfillTupleGrant{
				"300:svc-x:svc-x/contract": {{RoleID: "role-admin-1", Relation: "can_delete"}},
			},
			mirrorErr: errors.New("pg connection reset"),
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"svc-x/contract:recreate": makeTuples("svc-x/contract:recreate", 120),
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-recreate-mirror-retry",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil,
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "svc-x/contract:recreate"},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "svc-x/contract:recreate"},
			),
		}

		// Claim 1: OpenFGA deletes page 1 (100 tuples), then MirrorResourceChunk fails.
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 1 unexpected error: %v", err)
		}
		if resRepo.retryCode != "bookkeeping_failed" || resRepo.retryIncAttempt {
			t.Fatalf("claim 1 expected bookkeeping_failed retry without attempt increment, got code=%q inc=%v",
				resRepo.retryCode, resRepo.retryIncAttempt)
		}
		if len(applier.allWrites) != 0 {
			t.Fatalf("claim 1 must not write CREATED tuples before drain completes, got %d writes", len(applier.allWrites))
		}

		// Claim 2: Mirror recovers; drain deletes remaining 20 OpenFGA tuples,
		// calls DeleteObjectTuples to sweep the unmirrored 100 tuples from claim 1,
		// and only then writes the fresh CREATED grant.
		resRepo.mirrorErr = nil
		resRepo.retryID, resRepo.retryCode = "", ""
		resRepo.calls = nil
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 2 unexpected error: %v", err)
		}
		if resRepo.processedID != "row-recreate-mirror-retry" {
			t.Fatalf("claim 2 expected processed, got %q", resRepo.processedID)
		}
		if len(resRepo.deletedTupleObjects) != 1 || resRepo.deletedTupleObjects[0] != "svc-x/contract:recreate" {
			t.Fatalf("expected DeleteObjectTuples sweep for svc-x/contract:recreate, got %v", resRepo.deletedTupleObjects)
		}
		sweepIdx, recIdx := -1, -1
		for i, c := range resRepo.calls {
			if c == "DeleteObjectTuples" && sweepIdx == -1 {
				sweepIdx = i
			}
			if c == "RecordResourceProcessed" {
				recIdx = i
			}
		}
		if sweepIdx == -1 || recIdx == -1 || sweepIdx >= recIdx {
			t.Fatalf("expected DeleteObjectTuples before RecordResourceProcessed, calls=%v", resRepo.calls)
		}
		if len(applier.allWrites) != 1 || applier.allWrites[0].Object != "svc-x/contract:recreate" {
			t.Fatalf("expected fresh CREATED write after sweep, got %+v", applier.allWrites)
		}
	})

	t.Run("permanent OpenFGA validation error on read fails immediately without retry", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{readObjErr: fgaSdk.FgaApiValidationError{}}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-drain-read-perm",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:bad",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.failedID != "row-drain-read-perm" || resRepo.failedCode != "object_delete_read_rejected" {
			t.Fatalf("expected permanent object_delete_read_rejected, got failedID=%q code=%q retryID=%q",
				resRepo.failedID, resRepo.failedCode, resRepo.retryID)
		}
	})

	t.Run("more than 100 writes combined with DELETED passes deletedResources on final chunk", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"svc-x:svc-x/contract": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"svc-x/contract:gone": makeTuples("svc-x/contract:gone", 5),
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		ops := make([]*messagesv1.PermissionOperation, 120)
		for i := range ops {
			ops[i] = &messagesv1.PermissionOperation{
				Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
				Subject:  fmt.Sprintf("user:u-%03d", i),
				Relation: "can_view",
				Object:   "svc-x/contract:live",
			}
		}

		row := permissions.ClaimedRow{
			ID:      "row-chunked-writes-plus-delete",
			Service: "svc-x",
			Payload: encodeResourceEnvelope(t, "300", ops, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "svc-x/contract:gone",
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.processedID != "row-chunked-writes-plus-delete" {
			t.Fatalf("expected processed, got %q", resRepo.processedID)
		}
		// Chunk 1 (100 writes) mirrored via MirrorResourceChunk; chunk 2 (20 writes) + deletedResources committed via RecordResourceProcessed.
		if len(resRepo.mirroredWrites) != 2 {
			// Wait: 1 page delete mirror (0 writes) + 1 intermediate write chunk (100 writes) = 2 MirrorResourceChunk calls.
			t.Fatalf("expected 2 MirrorResourceChunk calls (delete page + write chunk 1), got %d", len(resRepo.mirroredWrites))
		}
		if len(resRepo.mirroredWrites[1]) != 100 {
			t.Fatalf("expected chunk 1 to mirror 100 writes, got %d", len(resRepo.mirroredWrites[1]))
		}
		if len(resRepo.processedWrites) != 20 {
			t.Fatalf("expected final chunk to commit 20 writes, got %d", len(resRepo.processedWrites))
		}
		if len(resRepo.deletedResources) != 1 || resRepo.deletedResources[0].ObjectID != "gone" {
			t.Fatalf("expected final chunk to commit deletedResources=[gone], got %+v", resRepo.deletedResources)
		}
	})
}

func TestProcessRow_ResourceDeleted_GroupDrainsObjectAndSubjectAndBudget(t *testing.T) {
	const gid = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"

	t.Run("drains object-side and subject-side tuples then marks processed", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"hook-service:group": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"group:" + gid: {
					{User: "role:r1#assignee", Relation: "can_view", Object: "group:" + gid},
				},
				"group:" + gid + "#member": {
					{User: "group:" + gid + "#member", Relation: "assignee", Object: "role:r2"},
					{User: "group:" + gid + "#member", Relation: "can_delete", Object: "tenant:300"},
				},
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))

		row := permissions.ClaimedRow{
			ID:      "row-group-delete-full",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "group:" + gid,
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.processedID != "row-group-delete-full" {
			t.Fatalf("expected processed, got %q (retry=%q failed=%q)", resRepo.processedID, resRepo.retryID, resRepo.failedID)
		}
		if len(applier.allDeletes) != 3 {
			t.Fatalf("expected 3 deleted tuples across object+subject pages, got %+v", applier.allDeletes)
		}
		if applier.readSubjectCalls == 0 {
			t.Fatal("expected group delete to call ReadGroupSubjectTuples")
		}
		if len(resRepo.deletedGroupSubjects) != 1 || resRepo.deletedGroupSubjects[0] != gid {
			t.Fatalf("expected DeleteGroupSubjectTuples(%s), got %+v", gid, resRepo.deletedGroupSubjects)
		}
		if len(resRepo.deletedResources) != 1 || resRepo.deletedResources[0].ObjectType != "group" || resRepo.deletedResources[0].ObjectID != gid {
			t.Fatalf("expected deleted group resource record, got %+v", resRepo.deletedResources)
		}
	})

	t.Run("shares remainingBatches budget across object and subject drains and resumes", func(t *testing.T) {
		var objTuples []client.ClientTupleKey
		for i := range 2 * maxTuplesPerWrite {
			objTuples = append(objTuples, client.ClientTupleKey{
				User:     fmt.Sprintf("user:u%d", i),
				Relation: "can_view",
				Object:   "group:" + gid,
			})
		}
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"hook-service:group": true},
		}
		applier := &fakeApplier{
			objectTuples: map[string][]client.ClientTupleKey{
				"group:" + gid: objTuples,
				"group:" + gid + "#member": {
					{User: "group:" + gid + "#member", Relation: "assignee", Object: "role:r1"},
				},
			},
		}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		p.maxDeleteBatches = 2

		row := permissions.ClaimedRow{
			ID:      "row-group-budget",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "group:" + gid,
			}),
		}
		// Claim 1 drains 2 object pages and yields before subject page.
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 1 unexpected error: %v", err)
		}
		if resRepo.retryID != "row-group-budget" || resRepo.retryCode != "group_subject_delete_incomplete" {
			t.Fatalf("expected group_subject_delete_incomplete retry after exhausting shared budget, got retryID=%q code=%q processed=%q",
				resRepo.retryID, resRepo.retryCode, resRepo.processedID)
		}

		// Claim 2 resumes and finishes the subject drain and sweeps both sides.
		resRepo.retryID, resRepo.retryCode = "", ""
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("claim 2 unexpected error: %v", err)
		}
		if resRepo.processedID != "row-group-budget" {
			t.Fatalf("claim 2 expected processed, got processed=%q retry=%q", resRepo.processedID, resRepo.retryID)
		}
		if len(resRepo.deletedGroupSubjects) != 1 || resRepo.deletedGroupSubjects[0] != gid {
			t.Fatalf("expected DeleteGroupSubjectTuples on resume, got %+v", resRepo.deletedGroupSubjects)
		}
	})

	t.Run("classifies transient and permanent group subject read errors", func(t *testing.T) {
		resRepo := &fakeResourceRepo{ownsBackfillType: map[string]bool{"hook-service:group": true}}
		applier := &fakeApplier{readSubjectErr: errors.New("connection refused")}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		row := permissions.ClaimedRow{
			ID:      "row-group-subj-transient",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "group:" + gid,
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryCode != "group_subject_delete_read_failed" {
			t.Fatalf("expected group_subject_delete_read_failed, got retry=%q failed=%q", resRepo.retryCode, resRepo.failedCode)
		}

		resRepo2 := &fakeResourceRepo{ownsBackfillType: map[string]bool{"hook-service:group": true}}
		applier2 := &fakeApplier{readSubjectErr: fgaSdk.FgaApiValidationError{}}
		p2 := NewProcessor(resRepo2, applier2, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo2, &fakeRoleEnsurer{}))
		row2 := row
		row2.ID = "row-group-subj-perm"
		if err := p2.ProcessRow(context.Background(), row2); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo2.failedCode != "group_subject_delete_read_rejected" {
			t.Fatalf("expected group_subject_delete_read_rejected, got failed=%q retry=%q", resRepo2.failedCode, resRepo2.retryCode)
		}
	})

	t.Run("drops queued subject-side writes when DELETED group follows in same envelope", func(t *testing.T) {
		resRepo := &fakeResourceRepo{ownsBackfillType: map[string]bool{"hook-service:group": true}}
		applier := &fakeApplier{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		row := permissions.ClaimedRow{
			ID:      "row-group-drop-subj",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300",
				[]*messagesv1.PermissionOperation{
					writeOp("group:"+gid+"#member", "assignee", "role:r1"),
					writeOp("user:u1", "can_view", "group:"+gid),
				},
				&messagesv1.ResourceLifecycleEvent{
					Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
					Object: "group:" + gid,
				},
			),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(applier.allWrites) != 0 {
			t.Fatalf("expected both object and subject writes to be dropped on DELETED group, got %+v", applier.allWrites)
		}
	})

	t.Run("sweeps group subject rows during purgeBeforeWrites on DELETED then CREATED group", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType: map[string]bool{"hook-service:group": true},
			grants: map[string][]permissions.BackfillTupleGrant{
				"300:hook-service:group": {{RoleID: "r-admin", Relation: "can_delete"}},
			},
		}
		applier := &fakeApplier{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		row := permissions.ClaimedRow{
			ID:      "row-group-recreate",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil,
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "group:" + gid},
				&messagesv1.ResourceLifecycleEvent{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "group:" + gid},
			),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.processedID != "row-group-recreate" {
			t.Fatalf("expected processed, got %q", resRepo.processedID)
		}
		if len(resRepo.deletedGroupSubjects) != 1 || resRepo.deletedGroupSubjects[0] != gid {
			t.Fatalf("expected DeleteGroupSubjectTuples during purgeBeforeWrites, got %+v", resRepo.deletedGroupSubjects)
		}
		if len(applier.allWrites) != 1 || applier.allWrites[0].Object != "group:"+gid {
			t.Fatalf("expected fresh CREATED write after purge, got %+v", applier.allWrites)
		}
	})

	t.Run("marks retryable when DeleteGroupSubjectTuples fails after subject drain", func(t *testing.T) {
		resRepo := &fakeResourceRepo{
			ownsBackfillType:      map[string]bool{"hook-service:group": true},
			deleteGroupSubjectErr: errors.New("pg lock timeout"),
		}
		applier := &fakeApplier{}
		p := NewProcessor(resRepo, applier, listenDecoder(), 5, &fakeMetrics{}, testLogger(),
			WithResourceBackfill(resRepo, &fakeRoleEnsurer{}))
		row := permissions.ClaimedRow{
			ID:      "row-group-subj-sweep-err",
			Service: "hook-service",
			Payload: encodeResourceEnvelope(t, "300", nil, &messagesv1.ResourceLifecycleEvent{
				Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED,
				Object: "group:" + gid,
			}),
		}
		if err := p.ProcessRow(context.Background(), row); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if resRepo.retryID != "row-group-subj-sweep-err" || resRepo.retryCode != "bookkeeping_failed" || resRepo.retryIncAttempt {
			t.Fatalf("expected bookkeeping_failed retry with incAttempt=false, got id=%q code=%q inc=%v",
				resRepo.retryID, resRepo.retryCode, resRepo.retryIncAttempt)
		}
		if resRepo.processedID != "" {
			t.Fatalf("must not mark processed when DeleteGroupSubjectTuples fails, got %q", resRepo.processedID)
		}
	})
}
