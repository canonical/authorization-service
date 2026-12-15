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

func TestOpenFGAApplier_RejectsOversizedBatch(t *testing.T) {
	applier := NewOpenFGAApplier(nil, "model-1")
	writes := make([]client.ClientTupleKey, maxTuplesPerWrite+1)
	if err := applier.ApplyTuples(context.Background(), writes, nil); err == nil {
		t.Fatal("expected oversized batch to be rejected before calling OpenFGA")
	}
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

func TestTypeAcceptsRoleAssignee(t *testing.T) {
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
	if !typeAcceptsRoleAssignee(withRole) {
		t.Fatal("expected generic-asset with role#assignee to be included")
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
	if typeAcceptsRoleAssignee(withoutRole) {
		t.Fatal("expected support/group without role#assignee to be excluded")
	}
}
