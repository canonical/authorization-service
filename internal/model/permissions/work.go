// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package permissions

import (
	"fmt"
	"strings"
	"time"
)

// ReservedManagementSlug is reserved for ReBAC management API work rows and
// cannot be registered as a federated ingestion service.
const ReservedManagementSlug = "authorization-service"

// WorkStatus is the lifecycle status of a permission_update_work row.
type WorkStatus string

const (
	StatusReceived   WorkStatus = "received"
	StatusProcessing WorkStatus = "processing"
	StatusProcessed  WorkStatus = "processed"
	StatusFailed     WorkStatus = "failed"
)

// WorkRow is a row to be inserted into the append-only permission_update_work
// table during durable ingestion. Status, attempt_count and the timestamps that
// belong to the processing lifecycle are managed by the database and the worker,
// not set at ingestion time.
type WorkRow struct {
	Service        string
	MessageID      string
	IdempotencyKey string
	Version        string
	EventTime      *time.Time
	IngestionTime  time.Time
	CorrelationID  *string
	// Payload is the raw protobuf envelope bytes, retained so the worker can
	// re-derive the operations without depending on a decoded, in-memory copy.
	Payload []byte
	// RequestHash binds a management idempotency key to the canonical request.
	// It is nil for listener-ingested rows.
	RequestHash *string
	// CleanupRoleID marks an internal role-cleanup work row without exposing a
	// field on the public PermissionUpdateEnvelope.
	CleanupRoleID *string
	// Partition and Offset record the Kafka provenance of the message, for
	// reconciliation and debugging.
	Partition int
	Offset    int64
}

// ClaimedRow is a permission_update_work row as read by the worker after it has
// been claimed for processing. Unlike WorkRow (which is write-only, used at
// ingestion), it carries the row identity and the retry state the worker needs
// to apply the operations and classify failures.
type ClaimedRow struct {
	// ID is the row's UUID primary key.
	ID string
	// Service is the source service slug, used for logging and metrics.
	Service string
	// MessageID is the envelope message identifier, used for logging and metrics.
	MessageID string
	// Payload is the raw protobuf envelope, decoded by the worker to derive the
	// operations to apply.
	Payload []byte
	// EventTime is the producer-side event timestamp, used for best-effort local
	// ordering of a batch (last-write-wins).
	EventTime *time.Time
	// AttemptCount is the number of processing attempts already made, used to
	// decide when the configured retry limit has been exhausted.
	AttemptCount int
	// CorrelationID is the originating service's correlation identifier, used to
	// tie this row's logs back to the same identifier logged at ingestion time.
	CorrelationID *string
	// CleanupRoleID is set on internal role-cleanup rows scheduled by management
	// or worker bookkeeping.
	CleanupRoleID *string
}

// Tuple is a relationship tuple as mirrored into the authorization_tuples table
// during worker bookkeeping. It matches the OpenFGA subject/relation/object
// triple in "type:id" form, decoupled from the OpenFGA SDK types.
type Tuple struct {
	Subject  string
	Relation string
	Object   string
}

// ParseSubject parses an OpenFGA subject string which can be "type:id" or "type:id#relation".
// It returns the base subject "type:id" and the user_set_subject_relation if present, or nil.
func ParseSubject(subj string) (baseSubject string, userSetRelation *string) {
	if idx := strings.Index(subj, "#"); idx != -1 {
		base := subj[:idx]
		rel := subj[idx+1:]
		return base, &rel
	}
	return subj, nil
}

// FormatSubject formats a base subject and optional user_set_subject_relation back to OpenFGA format.
func FormatSubject(baseSubject string, userSetRelation *string) string {
	if userSetRelation != nil && *userSetRelation != "" {
		return baseSubject + "#" + *userSetRelation
	}
	return baseSubject
}

// ValidatePersistedTuple rejects persisted tuple operations that would store the
// ephemeral core "group#member" membership as a persisted tuple or target a
// non-UUID group object. Group memberships are derived from STS TokenClaims.groups
// and injected as contextual tuples at request time, so only non-member relations
// on canonical lowercase UUID group:<uuid> objects may be persisted.
func ValidatePersistedTuple(relation, object string) error {
	if typ, id, ok := strings.Cut(object, ":"); ok {
		if IsEphemeralRelation(typ, relation) {
			return fmt.Errorf("persisted tuples targeting core type %q with relation %q are forbidden; group memberships are contextual-only", typ, relation)
		}
		if typ == "group" && !ValidateGroupUUID(id) {
			return fmt.Errorf("group object %q must use a canonical lowercase UUID", object)
		}
	}
	return nil
}
