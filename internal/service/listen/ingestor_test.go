// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package listen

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

	"google.golang.org/protobuf/proto"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/logging"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

// fakeRepo is a hand-rolled PermissionWorkRepository for ingestor tests. Only
// Insert is exercised here; the worker-side methods are stubbed to satisfy the
// interface.
type fakeRepo struct {
	inserted []permissions.WorkRow
	err      error
}

func (f *fakeRepo) Insert(_ context.Context, row permissions.WorkRow) error {
	if f.err != nil {
		return f.err
	}
	f.inserted = append(f.inserted, row)
	return nil
}

func (f *fakeRepo) InsertReturningID(context.Context, permissions.WorkRow) (string, error) {
	return "", nil
}

func (f *fakeRepo) GetIDByIdempotencyKey(context.Context, string, string) (string, *string, error) {
	return "", nil, nil
}

func (f *fakeRepo) DeleteRoleProjection(context.Context, string) error {
	return nil
}

func (f *fakeRepo) GetByID(context.Context, string) (*permissions.OperationRecord, error) {
	return nil, nil
}

func (f *fakeRepo) IsRoleDeleted(context.Context, string) (bool, error) {
	return false, nil
}
func (f *fakeRepo) ClaimBatch(context.Context, int, time.Duration) ([]permissions.ClaimedRow, error) {
	return nil, nil
}

func (f *fakeRepo) RecordProcessed(context.Context, string, string, []permissions.Tuple, []permissions.Tuple) error {
	return nil
}

func (f *fakeRepo) MarkFailed(context.Context, string, string, string) error { return nil }

func (f *fakeRepo) MarkRetry(context.Context, string, string, string, bool) error { return nil }

func (f *fakeRepo) ReclaimStale(context.Context, time.Duration) (int64, error) { return 0, nil }

// countingMetrics records permanent-failure calls.
type countingMetrics struct {
	ingested       map[string]int
	resourceEvents []struct{ service, op string }
	calls          []struct{ service, messageID, code string }
}

func (m *countingMetrics) IncIngested(service string) {
	if m.ingested == nil {
		m.ingested = make(map[string]int)
	}
	m.ingested[service]++
}
func (m *countingMetrics) IncDuplicate(string) {}

func (m *countingMetrics) IncPermanentFailure(service, messageID, code string) {
	m.calls = append(m.calls, struct{ service, messageID, code string }{service, messageID, code})
}

func (m *countingMetrics) ObserveIngestDuration(string, time.Duration) {}

func (m *countingMetrics) IncResourceEvent(service, op string) {
	m.resourceEvents = append(m.resourceEvents, struct{ service, op string }{service, op})
}

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// debugCapturingLogger is like testutil.CapturingLogger but captures Debug
// level too, since ingestion's per-message lines are logged at Debug.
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

func newIngestor(t *testing.T, repo repository.PermissionWorkRepository, m Metrics) *IngestionService {
	t.Helper()
	registry, err := NewServiceRegistry([]string{"payments"})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return NewIngestionService(registry, NewDecoder(), NewValidator(), repo, m, testLogger())
}

func marshalEnvelope(t *testing.T, env *messagesv1.PermissionUpdateEnvelope) []byte {
	t.Helper()
	b, err := proto.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// msg builds a Message for the given topic and raw value.
func msg(topic string, value []byte) Message {
	return Message{Topic: topic, Partition: 0, Offset: 0, Value: value}
}

func TestIngest_HappyPath(t *testing.T) {
	repo := &fakeRepo{}
	ing := newIngestor(t, repo, nil)

	value := marshalEnvelope(t, validEnvelope())
	if err := ing.Ingest(context.Background(), msg("permissions.payments", value)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.inserted) != 1 {
		t.Fatalf("expected 1 row inserted, got %d", len(repo.inserted))
	}
	row := repo.inserted[0]
	if row.Service != "payments" || row.IdempotencyKey != "idem-1" {
		t.Errorf("unexpected row %+v", row)
	}
	if row.IngestionTime.IsZero() {
		t.Errorf("ingestion time not set")
	}
	if len(row.Payload) == 0 {
		t.Errorf("payload not retained")
	}
}

func TestIngest_DuplicateIsSuccess(t *testing.T) {
	repo := &fakeRepo{err: repository.ErrDuplicate}
	ing := newIngestor(t, repo, nil)

	value := marshalEnvelope(t, validEnvelope())
	if err := ing.Ingest(context.Background(), msg("permissions.payments", value)); err != nil {
		t.Fatalf("duplicate should be nil, got %v", err)
	}
}

func TestIngest_DBErrorIsTransient(t *testing.T) {
	repo := &fakeRepo{err: errors.New("connection refused")}
	ing := newIngestor(t, repo, nil)

	value := marshalEnvelope(t, validEnvelope())
	err := ing.Ingest(context.Background(), msg("permissions.payments", value))
	if err == nil {
		t.Fatal("expected transient error, got nil")
	}
	if permissions.IsPermanent(err) {
		t.Errorf("DB error must be transient, got permanent: %v", err)
	}
}

func TestIngest_DecodeErrorIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	err := ing.Ingest(context.Background(), msg("permissions.payments", []byte("not-a-proto")))
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error, got %v", err)
	}
	if len(metrics.calls) != 1 || metrics.calls[0].code != "decode_failed" {
		t.Errorf("expected decode_failed metric, got %+v", metrics.calls)
	}
	if len(repo.inserted) != 0 {
		t.Errorf("nothing should be persisted on decode failure")
	}
}

func TestIngest_ServiceMismatchIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	env := validEnvelope()
	env.Service = "invoicing" // mismatches the permissions.payments topic
	value := marshalEnvelope(t, env)

	err := ing.Ingest(context.Background(), msg("permissions.payments", value))
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error, got %v", err)
	}
	if len(metrics.calls) != 1 || metrics.calls[0].code != "validation_failed" {
		t.Errorf("expected validation_failed metric, got %+v", metrics.calls)
	}
}

func TestIngest_UnknownTopicIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	ing := newIngestor(t, repo, nil)

	value := marshalEnvelope(t, validEnvelope())
	err := ing.Ingest(context.Background(), msg("permissions.other", value))
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error for unknown topic, got %v", err)
	}
}

func TestIngest_LogsCorrelationID_OnSuccess(t *testing.T) {
	repo := &fakeRepo{}
	registry, err := NewServiceRegistry([]string{"payments"})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	logger, buf := debugCapturingLogger(t)
	ing := NewIngestionService(registry, NewDecoder(), NewValidator(), repo, nil, logger)

	env := validEnvelope()
	env.CorrelationId = proto.String("corr-123")
	value := marshalEnvelope(t, env)

	if err := ing.Ingest(context.Background(), msg("permissions.payments", value)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	entry := findLogLine(t, buf, "Permission update ingested")
	if got := entry["correlation_id"]; got != "corr-123" {
		t.Errorf("expected correlation_id %q, got %v", "corr-123", got)
	}
}

func TestIngest_LogsCorrelationID_OnDuplicate(t *testing.T) {
	repo := &fakeRepo{err: repository.ErrDuplicate}
	registry, err := NewServiceRegistry([]string{"payments"})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	logger, buf := debugCapturingLogger(t)
	ing := NewIngestionService(registry, NewDecoder(), NewValidator(), repo, nil, logger)

	env := validEnvelope()
	env.CorrelationId = proto.String("corr-dup")
	value := marshalEnvelope(t, env)

	if err := ing.Ingest(context.Background(), msg("permissions.payments", value)); err != nil {
		t.Fatalf("duplicate should be nil, got %v", err)
	}

	entry := findLogLine(t, buf, "Duplicate permission update ignored")
	if got := entry["correlation_id"]; got != "corr-dup" {
		t.Errorf("expected correlation_id %q, got %v", "corr-dup", got)
	}
}

func TestIngest_LogsCorrelationID_OnValidationFailure(t *testing.T) {
	repo := &fakeRepo{}
	registry, err := NewServiceRegistry([]string{"payments"})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	logger, buf := debugCapturingLogger(t)
	ing := NewIngestionService(registry, NewDecoder(), NewValidator(), repo, nil, logger)

	env := validEnvelope()
	env.CorrelationId = proto.String("corr-invalid")
	env.Service = "invoicing" // mismatches the permissions.payments topic
	value := marshalEnvelope(t, env)

	if err := ing.Ingest(context.Background(), msg("permissions.payments", value)); err == nil {
		t.Fatal("expected permanent error, got nil")
	}

	entry := findLogLine(t, buf, "Permanent ingestion failure")
	if got := entry["correlation_id"]; got != "corr-invalid" {
		t.Errorf("expected correlation_id %q, got %v", "corr-invalid", got)
	}
}

func TestIngestEnvelope_HappyPath(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	env := validEnvelope()
	if err := ing.IngestEnvelope(context.Background(), env); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(repo.inserted) != 1 {
		t.Fatalf("inserted = %d, want 1", len(repo.inserted))
	}
	got := repo.inserted[0]
	if got.Service != "payments" || got.MessageID != "msg-1" || got.IdempotencyKey != "idem-1" {
		t.Errorf("unexpected row metadata: %+v", got)
	}
	if got.Partition != 0 || got.Offset != 0 {
		t.Errorf("expected partition=0 offset=0 for gRPC envelope, got partition=%d offset=%d", got.Partition, got.Offset)
	}
	if len(got.Payload) == 0 {
		t.Errorf("expected non-empty marshaled payload")
	}
	if metrics.ingested["payments"] != 1 {
		t.Errorf("ingested metric = %d, want 1", metrics.ingested["payments"])
	}
}

func TestIngestEnvelope_UnknownServiceIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	env := validEnvelope()
	env.Service = "unregistered"

	err := ing.IngestEnvelope(context.Background(), env)
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error for unknown service, got %v", err)
	}
	if len(repo.inserted) != 0 {
		t.Errorf("nothing should be persisted for unknown service")
	}
	if len(metrics.calls) != 1 || metrics.calls[0].code != "unknown_service" {
		t.Errorf("expected unknown_service metric, got %+v", metrics.calls)
	}
}

func TestIngestEnvelope_ValidationFailureIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	env := validEnvelope()
	env.IdempotencyKey = ""

	err := ing.IngestEnvelope(context.Background(), env)
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error for invalid envelope, got %v", err)
	}
	if len(repo.inserted) != 0 {
		t.Errorf("nothing should be persisted for invalid envelope")
	}
	if len(metrics.calls) != 1 || metrics.calls[0].code != "validation_failed" {
		t.Errorf("expected validation_failed metric, got %+v", metrics.calls)
	}
}

func TestIngestEnvelope_NilEnvelopeIsPermanent(t *testing.T) {
	repo := &fakeRepo{}
	ing := newIngestor(t, repo, nil)

	err := ing.IngestEnvelope(context.Background(), nil)
	if err == nil || !permissions.IsPermanent(err) {
		t.Fatalf("expected permanent error for nil envelope, got %v", err)
	}
}
func TestIngestEnvelope_SplitsLargeOperationBatch(t *testing.T) {
	repo := &fakeRepo{}
	ing := newIngestor(t, repo, nil)

	env := validEnvelope()
	env.Operations = make([]*messagesv1.PermissionOperation, 0, 205)
	for i := range 205 {
		env.Operations = append(env.Operations, &messagesv1.PermissionOperation{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
			Subject:  "user:u1",
			Relation: "viewer",
			Object:   fmt.Sprintf("doc:d%d", i),
		})
	}

	if err := ing.IngestEnvelope(context.Background(), env); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.inserted) != 3 {
		t.Fatalf("expected 3 work rows, got %d", len(repo.inserted))
	}

	wantKeys := []string{env.GetIdempotencyKey(), env.GetIdempotencyKey() + "#2", env.GetIdempotencyKey() + "#3"}
	wantCounts := []int{100, 100, 5}
	for i, row := range repo.inserted {
		if row.IdempotencyKey != wantKeys[i] {
			t.Errorf("row %d idempotency key = %q, want %q", i, row.IdempotencyKey, wantKeys[i])
		}
		var chunk messagesv1.PermissionUpdateEnvelope
		if err := proto.Unmarshal(row.Payload, &chunk); err != nil {
			t.Fatalf("unmarshal row %d: %v", i, err)
		}
		if len(chunk.GetOperations()) != wantCounts[i] {
			t.Errorf("row %d operations = %d, want %d", i, len(chunk.GetOperations()), wantCounts[i])
		}
	}
}

func TestIngestEnvelope_PreservesTenantAndRoleLinkOps(t *testing.T) {
	repo := &fakeRepo{}
	ing := newIngestor(t, repo, nil)

	const roleID = "00000000-0000-7000-8000-0000000000a1"
	env := validEnvelope()
	env.Tenant = proto.String("300")
	env.Operations = []*messagesv1.PermissionOperation{
		{Op: messagesv1.PermissionOp_PERMISSION_OP_WRITE, Subject: "user:u1", Relation: "assignee", Object: "role:" + roleID},
		{Op: messagesv1.PermissionOp_PERMISSION_OP_WRITE, Subject: "group:g1#member", Relation: "assignee", Object: "role:" + roleID},
	}

	if err := ing.IngestEnvelope(context.Background(), env); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.inserted) != 1 {
		t.Fatalf("expected 1 inserted row, got %d", len(repo.inserted))
	}
	var stored messagesv1.PermissionUpdateEnvelope
	if err := proto.Unmarshal(repo.inserted[0].Payload, &stored); err != nil {
		t.Fatalf("unmarshal stored payload: %v", err)
	}
	if stored.GetTenant() != "300" {
		t.Errorf("stored tenant = %q, want %q", stored.GetTenant(), "300")
	}
	if len(stored.GetOperations()) != 2 {
		t.Fatalf("stored operations = %d, want 2", len(stored.GetOperations()))
	}
	if stored.GetOperations()[0].GetSubject() != "user:u1" || stored.GetOperations()[1].GetSubject() != "group:g1#member" {
		t.Errorf("unexpected stored role-link operations: %+v", stored.GetOperations())
	}
}

func TestIngest_ResourceEventOnly_HappyPath(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "payments",
		MessageId:      "msg-re-1",
		IdempotencyKey: "idem-re-1",
		Tenant:         proto.String("300"),
		ResourceEvents: []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "payments/invoice:inv-1"},
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "payments/invoice:inv-0"},
		},
	}

	if err := ing.Ingest(context.Background(), msg("permissions.payments", marshalEnvelope(t, env))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.inserted) != 1 {
		t.Fatalf("expected 1 inserted row, got %d", len(repo.inserted))
	}
	if metrics.ingested["payments"] != 1 {
		t.Errorf("ingested metric = %d, want 1", metrics.ingested["payments"])
	}
	wantEvents := []struct{ service, op string }{
		{service: "payments", op: "created"},
		{service: "payments", op: "deleted"},
	}
	if len(metrics.resourceEvents) != len(wantEvents) || metrics.resourceEvents[0] != wantEvents[0] || metrics.resourceEvents[1] != wantEvents[1] {
		t.Errorf("resourceEvents = %+v, want %+v", metrics.resourceEvents, wantEvents)
	}

	// Duplicate ingestion must not double-count resource events.
	repo.err = repository.ErrDuplicate
	if err := ing.Ingest(context.Background(), msg("permissions.payments", marshalEnvelope(t, env))); err != nil {
		t.Fatalf("unexpected error on duplicate: %v", err)
	}
	if len(metrics.resourceEvents) != len(wantEvents) {
		t.Errorf("duplicate incremented resourceEvents: %+v", metrics.resourceEvents)
	}
}

func TestIngest_ChunkedOperationsCarryResourceEventsOnlyOnFirstChunk(t *testing.T) {
	repo := &fakeRepo{}
	metrics := &countingMetrics{}
	ing := newIngestor(t, repo, metrics)

	ops := make([]*messagesv1.PermissionOperation, 101)
	for i := range ops {
		ops[i] = &messagesv1.PermissionOperation{
			Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
			Subject:  "user:u1",
			Relation: "can_view",
			Object:   "payments/invoice:inv-1",
		}
	}
	env := &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "payments",
		MessageId:      "msg-chunked-re",
		IdempotencyKey: "idem-chunked-re",
		Operations:     ops,
		ResourceEvents: []*messagesv1.ResourceLifecycleEvent{
			{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "payments/invoice:inv-0"},
		},
	}

	if err := ing.Ingest(context.Background(), msg("permissions.payments", marshalEnvelope(t, env))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(repo.inserted) != 2 {
		t.Fatalf("expected 2 chunked rows, got %d", len(repo.inserted))
	}

	var chunk1, chunk2 messagesv1.PermissionUpdateEnvelope
	if err := proto.Unmarshal(repo.inserted[0].Payload, &chunk1); err != nil {
		t.Fatalf("unmarshal chunk1: %v", err)
	}
	if err := proto.Unmarshal(repo.inserted[1].Payload, &chunk2); err != nil {
		t.Fatalf("unmarshal chunk2: %v", err)
	}
	if len(chunk1.GetOperations()) != 100 || len(chunk1.GetResourceEvents()) != 1 {
		t.Fatalf("chunk1 got (%d ops, %d events), want (100, 1)", len(chunk1.GetOperations()), len(chunk1.GetResourceEvents()))
	}
	if len(chunk2.GetOperations()) != 1 || len(chunk2.GetResourceEvents()) != 0 {
		t.Fatalf("chunk2 got (%d ops, %d events), want (1, 0)", len(chunk2.GetOperations()), len(chunk2.GetResourceEvents()))
	}
	if len(metrics.resourceEvents) != 1 || metrics.resourceEvents[0].op != "deleted" {
		t.Fatalf("resourceEvents = %+v, want 1 deleted event", metrics.resourceEvents)
	}
}
