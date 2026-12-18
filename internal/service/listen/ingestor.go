// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package listen

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
	"github.com/canonical/authorization-service/internal/repository"
)

func permanent(code string, err error) *permissions.PermanentError {
	return permissions.NewPermanentError(code, err)
}

// Message is the transport-agnostic view of a consumed Kafka record that the
// Ingestor needs: the source topic, the raw value, and the partition/offset
// provenance persisted for reconciliation.
type Message struct {
	Topic     string
	Partition int
	Offset    int64
	Value     []byte
}

// Ingestor decodes, validates and durably persists a single Kafka message.
type Ingestor interface {
	// Ingest handles one raw message. On success the message has been durably
	// persisted (or was a recognised duplicate). A PermanentError means the
	// message is unprocessable and should be acknowledged; any other error is
	// transient and the message must not be treated as consumed.
	Ingest(ctx context.Context, msg Message) error
}

// EnvelopeIngestor validates and durably persists a decoded PermissionUpdateEnvelope.
type EnvelopeIngestor interface {
	IngestEnvelope(ctx context.Context, env *messagesv1.PermissionUpdateEnvelope) error
}

// Metrics is the observability seam for ingestion outcomes. A no-op default is
// used unless a real implementation is injected.
type Metrics interface {
	// IncIngested records a message durably persisted to the work table.
	IncIngested(service string)
	// IncDuplicate records a message recognised as a duplicate (idempotent no-op).
	IncDuplicate(service string)
	// IncPermanentFailure records a permanently-failed message for a service.
	IncPermanentFailure(service, messageID, code string)
	// ObserveIngestDuration records the time taken to handle a single message,
	// from decode through persistence.
	ObserveIngestDuration(service string, duration time.Duration)
	// IncResourceEvent records an ingested resource lifecycle event ("created" or "deleted").
	IncResourceEvent(service, op string)
}

// NoopMetrics is a Metrics implementation that records nothing.
type NoopMetrics struct{}

func (NoopMetrics) IncIngested(string)                          {}
func (NoopMetrics) IncDuplicate(string)                         {}
func (NoopMetrics) IncPermanentFailure(string, string, string)  {}
func (NoopMetrics) ObserveIngestDuration(string, time.Duration) {}
func (NoopMetrics) IncResourceEvent(string, string)             {}

// IngestionService implements Ingestor: it resolves the source service from the
// topic, decodes and validates the protobuf envelope, and appends a 'received'
// row to the durable work table. It never writes to OpenFGA.
type IngestionService struct {
	registry  *ServiceRegistry
	decoder   *Decoder
	validator *Validator
	repo      repository.PermissionWorkRepository
	metrics   Metrics
	logger    *slog.Logger
	// now is injectable for tests; defaults to time.Now.
	now func() time.Time
}

// NewIngestionService constructs an IngestionService. If metrics is nil a no-op
// implementation is used.
func NewIngestionService(
	registry *ServiceRegistry,
	decoder *Decoder,
	validator *Validator,
	repo repository.PermissionWorkRepository,
	metrics Metrics,
	logger *slog.Logger,
) *IngestionService {
	if metrics == nil {
		metrics = NoopMetrics{}
	}
	return &IngestionService{
		registry:  registry,
		decoder:   decoder,
		validator: validator,
		repo:      repo,
		metrics:   metrics,
		logger:    logger,
		now:       time.Now,
	}
}

// Ingest resolves, decodes, validates and persists a single message.
func (s *IngestionService) Ingest(ctx context.Context, msg Message) error {
	start := time.Now()
	var slug string
	defer func() { s.metrics.ObserveIngestDuration(slug, time.Since(start)) }()

	var ok bool
	slug, ok = s.registry.ResolveService(msg.Topic)
	if !ok {
		// The consumer only subscribes to registered topics, so an unknown topic
		// is a permanent routing error rather than something to retry.
		return s.permanentFailure("", "", "", "unknown_topic",
			fmt.Errorf("no federated service resolves topic %q", msg.Topic))
	}

	env, err := s.decoder.Decode(msg.Value)
	if err != nil {
		return s.permanentFailure(slug, "", "", "decode_failed", err)
	}

	if err := s.validator.Validate(env, slug); err != nil {
		return s.permanentFailure(slug, env.GetMessageId(), env.GetCorrelationId(), "validation_failed", err)
	}

	return s.persist(ctx, slug, env, msg.Value, msg.Partition, msg.Offset)
}

// IngestEnvelope validates a decoded envelope against the federated service
// registry, marshals it for work-table storage, and durably persists it.
func (s *IngestionService) IngestEnvelope(ctx context.Context, env *messagesv1.PermissionUpdateEnvelope) error {
	if env == nil {
		return s.permanentFailure("", "", "", "validation_failed",
			fmt.Errorf("envelope must not be nil"))
	}

	start := time.Now()
	var slug string
	defer func() { s.metrics.ObserveIngestDuration(slug, time.Since(start)) }()

	slug = env.GetService()
	if !s.registry.HasService(slug) {
		return s.permanentFailure(slug, env.GetMessageId(), env.GetCorrelationId(), "unknown_service",
			fmt.Errorf("no federated service registered for %q", slug))
	}

	if err := s.validator.Validate(env, slug); err != nil {
		return s.permanentFailure(slug, env.GetMessageId(), env.GetCorrelationId(), "validation_failed", err)
	}

	payload, err := proto.Marshal(env)
	if err != nil {
		return s.permanentFailure(slug, env.GetMessageId(), env.GetCorrelationId(), "encode_failed",
			fmt.Errorf("proto marshal: %w", err))
	}

	return s.persist(ctx, slug, env, payload, 0, 0)
}

func (s *IngestionService) persist(
	ctx context.Context,
	slug string,
	env *messagesv1.PermissionUpdateEnvelope,
	payload []byte,
	partition int,
	offset int64,
) error {
	ops := env.GetOperations()
	if len(ops) <= maxOperationsPerWorkRow {
		return s.persistChunk(ctx, slug, env, env.GetIdempotencyKey(), payload, partition, offset)
	}

	inserted := false
	duplicate := false
	for start := 0; start < len(ops); start += maxOperationsPerWorkRow {
		end := min(start+maxOperationsPerWorkRow, len(ops))
		chunk := proto.Clone(env).(*messagesv1.PermissionUpdateEnvelope)
		chunk.Operations = ops[start:end]
		key := env.GetIdempotencyKey()
		if start > 0 {
			chunk.ResourceEvents = nil
			key = fmt.Sprintf("%s#%d", key, start/maxOperationsPerWorkRow+1)
		}
		chunk.IdempotencyKey = key
		chunkPayload, err := proto.Marshal(chunk)
		if err != nil {
			return s.permanentFailure(slug, env.GetMessageId(), env.GetCorrelationId(), "encode_failed",
				fmt.Errorf("proto marshal: %w", err))
		}

		result, err := s.insertChunk(ctx, slug, chunk, key, chunkPayload, partition, offset)
		if err != nil {
			return err
		}
		inserted = inserted || result == insertResultInserted
		duplicate = duplicate || result == insertResultDuplicate
	}

	s.recordPersistResult(ctx, slug, env, inserted, duplicate)
	return nil
}

const maxOperationsPerWorkRow = 100

type insertResult int

const (
	insertResultInserted insertResult = iota
	insertResultDuplicate
)

func (s *IngestionService) persistChunk(
	ctx context.Context,
	slug string,
	env *messagesv1.PermissionUpdateEnvelope,
	key string,
	payload []byte,
	partition int,
	offset int64,
) error {
	result, err := s.insertChunk(ctx, slug, env, key, payload, partition, offset)
	if err != nil {
		return err
	}
	s.recordPersistResult(ctx, slug, env, result == insertResultInserted, result == insertResultDuplicate)
	return nil
}

func (s *IngestionService) insertChunk(
	ctx context.Context,
	slug string,
	env *messagesv1.PermissionUpdateEnvelope,
	key string,
	payload []byte,
	partition int,
	offset int64,
) (insertResult, error) {
	row := permissions.WorkRow{
		Service:        env.GetService(),
		MessageID:      env.GetMessageId(),
		IdempotencyKey: key,
		Version:        env.GetVersion(),
		EventTime:      optionalTime(env.GetEventTime()),
		IngestionTime:  s.now().UTC(),
		CorrelationID:  optionalString(env.GetCorrelationId()),
		Payload:        payload,
		Partition:      partition,
		Offset:         offset,
	}

	switch err := s.repo.Insert(ctx, row); {
	case err == nil:
		return insertResultInserted, nil
	case errors.Is(err, repository.ErrDuplicate):
		return insertResultDuplicate, nil
	default:
		// Treat any other DB error as transient so the message is redelivered.
		return insertResultInserted, fmt.Errorf("persist permission update (service=%s message_id=%s): %w",
			slug, env.GetMessageId(), err)
	}
}

func (s *IngestionService) recordPersistResult(ctx context.Context, slug string, env *messagesv1.PermissionUpdateEnvelope, inserted, duplicate bool) {
	switch {
	case inserted:
		s.logger.DebugContext(ctx, "Permission update ingested",
			"service", slug, "message_id", env.GetMessageId(), "idempotency_key", env.GetIdempotencyKey(),
			"correlation_id", env.GetCorrelationId())
		s.metrics.IncIngested(slug)
		for _, ev := range env.GetResourceEvents() {
			switch ev.GetOp() {
			case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED:
				s.metrics.IncResourceEvent(slug, "created")
			case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED:
				s.metrics.IncResourceEvent(slug, "deleted")
			}
		}
	case duplicate:
		s.logger.DebugContext(ctx, "Duplicate permission update ignored",
			"service", slug, "message_id", env.GetMessageId(), "idempotency_key", env.GetIdempotencyKey(),
			"correlation_id", env.GetCorrelationId())
		s.metrics.IncDuplicate(slug)
	}
}

// permanentFailure logs, records a metric, and returns a PermanentError.
// correlationID is the empty string when the envelope hasn't been decoded yet
// (unknown topic, decode failure).
func (s *IngestionService) permanentFailure(service, messageID, correlationID, code string, err error) error {
	s.logger.Error("Permanent ingestion failure",
		"service", service, "message_id", messageID, "correlation_id", correlationID, "code", code, "error", err)
	s.metrics.IncPermanentFailure(service, messageID, code)
	return permanent(code, err)
}

// optionalTime converts a protobuf timestamp to a *time.Time, nil when unset.
func optionalTime(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil {
		return nil
	}
	t := ts.AsTime()
	return &t
}

// optionalString returns nil for the empty string, otherwise a pointer to it.
func optionalString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Decoder decodes raw protobuf bytes into a PermissionUpdateEnvelope.
type Decoder struct{}

// NewDecoder creates a new Decoder.
func NewDecoder() *Decoder {
	return &Decoder{}
}

// Decode unmarshals the envelope, returning an error on malformed input.
func (d *Decoder) Decode(value []byte) (*messagesv1.PermissionUpdateEnvelope, error) {
	var env messagesv1.PermissionUpdateEnvelope
	if err := proto.Unmarshal(value, &env); err != nil {
		return nil, fmt.Errorf("proto unmarshal: %w", err)
	}
	return &env, nil
}
