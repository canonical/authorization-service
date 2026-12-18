// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package listen

import (
	"fmt"
	"strings"
	"unicode"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
	"github.com/canonical/authorization-service/internal/model/permissions"
)

const (
	// maxResourceEventsPerEnvelope bounds the number of lifecycle events accepted
	// in a single envelope so worker expansion stays bounded.
	maxResourceEventsPerEnvelope = 100
	// maxTypeIDLength caps "type:id" object identifiers before OpenFGA rejects them.
	maxTypeIDLength = 256
)

// Validator validates a decoded PermissionUpdateEnvelope against the ingestion
// contract. Validation failures are permanent: a malformed message will never
// succeed on retry.
type Validator struct{}

// NewValidator creates a new Validator.
func NewValidator() *Validator {
	return &Validator{}
}

// Validate checks the envelope for the given topic slug. The envelope's service
// field MUST match the slug derived from the topic name; a mismatch fails
// validation so a message cannot be ingested under a service it does not belong
// to.
func (v *Validator) Validate(env *messagesv1.PermissionUpdateEnvelope, topicSlug string) error {
	if env.GetService() == "" {
		return fmt.Errorf("envelope service must not be empty")
	}
	if env.GetService() != topicSlug {
		return fmt.Errorf("envelope service %q does not match topic slug %q", env.GetService(), topicSlug)
	}
	if env.GetIdempotencyKey() == "" {
		return fmt.Errorf("envelope idempotency_key must not be empty")
	}
	if len(env.GetOperations())+len(env.GetResourceEvents()) == 0 {
		return fmt.Errorf("envelope must contain at least one operation or resource event")
	}
	if len(env.GetResourceEvents()) > maxResourceEventsPerEnvelope {
		return fmt.Errorf("envelope contains %d resource events; maximum allowed is %d", len(env.GetResourceEvents()), maxResourceEventsPerEnvelope)
	}

	for i, op := range env.GetOperations() {
		if err := validateOperation(op, env.GetService()); err != nil {
			return fmt.Errorf("operation %d: %w", i, err)
		}
	}

	for i, ev := range env.GetResourceEvents() {
		if err := validateResourceEvent(ev, env.GetService()); err != nil {
			return fmt.Errorf("resource event %d: %w", i, err)
		}
	}

	return nil
}

// validateOperation checks a single operation is well-formed: a set op type and
// "type:id" subject/object with a relation.
func validateOperation(op *messagesv1.PermissionOperation, serviceSlug string) error {
	switch op.GetOp() {
	case messagesv1.PermissionOp_PERMISSION_OP_WRITE, messagesv1.PermissionOp_PERMISSION_OP_DELETE:
	default:
		return fmt.Errorf("unspecified or unknown operation type %q", op.GetOp())
	}
	if op.GetRelation() == "" {
		return fmt.Errorf("relation must not be empty")
	}
	if err := validateSubjectTypeID(op.GetSubject()); err != nil {
		return fmt.Errorf("subject: %w", err)
	}
	if err := validateObjectTypeID(op.GetObject(), serviceSlug); err != nil {
		return fmt.Errorf("object: %w", err)
	}
	if err := permissions.ValidatePersistedTuple(op.GetRelation(), op.GetObject()); err != nil {
		return fmt.Errorf("tuple: %w", err)
	}
	return nil
}

// validateResourceEvent checks a single ResourceLifecycleEvent has a supported
// operation and a well-formed, service-aligned "type:id" object.
func validateResourceEvent(ev *messagesv1.ResourceLifecycleEvent, serviceSlug string) error {
	switch ev.GetOp() {
	case messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED:
	default:
		return fmt.Errorf("unspecified or unknown resource event op %q", ev.GetOp())
	}
	if err := validateObjectTypeID(ev.GetObject(), serviceSlug); err != nil {
		return fmt.Errorf("object: %w", err)
	}
	if err := permissions.ValidatePersistedTuple("", ev.GetObject()); err != nil {
		return fmt.Errorf("object: %w", err)
	}
	return nil
}

// validateSubjectTypeID checks a value has the "type:id" or "type:id#relation" shape with non-empty parts.
func validateSubjectTypeID(v string) error {
	base, rel, hasRel := strings.Cut(v, "#")
	if hasRel && rel == "" {
		return fmt.Errorf("%q has an empty userset relation", v)
	}
	typ, id, ok := strings.Cut(base, ":")
	if !ok || typ == "" || id == "" {
		return fmt.Errorf("%q is not in \"type:id\" or \"type:id#relation\" form", v)
	}
	return nil
}

// validateTypeID checks a value has a well-formed "type:id" shape accepted by
// OpenFGA: non-empty type and id, bounded length, no wildcard "*", no extra
// ":" or "#", and no whitespace or control characters.
func validateTypeID(v string) error {
	if len(v) > maxTypeIDLength {
		return fmt.Errorf("%q exceeds maximum length of %d bytes", v, maxTypeIDLength)
	}
	typ, id, ok := strings.Cut(v, ":")
	if !ok || typ == "" || id == "" {
		return fmt.Errorf("%q is not in \"type:id\" form", v)
	}
	if id == "*" {
		return fmt.Errorf("%q must not use wildcard object id '*'", v)
	}
	if strings.ContainsAny(typ, "#") || strings.ContainsAny(id, ":#") {
		return fmt.Errorf("%q contains disallowed ':' or '#' character", v)
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("%q contains whitespace or control characters", v)
		}
	}
	return nil
}

// validateObjectTypeID checks a value has the "type:id" shape with non-empty
// parts and enforces namespace == serviceSlug for scoped types.
func validateObjectTypeID(v, serviceSlug string) error {
	if err := validateTypeID(v); err != nil {
		return err
	}

	typ, _, _ := strings.Cut(v, ":")
	parts := strings.Split(typ, "/")
	for _, part := range parts {
		if part == "" {
			return fmt.Errorf("malformed scoped resource type %q", typ)
		}
	}

	switch len(parts) {
	case 1:
		return nil
	case 2:
		if parts[0] != serviceSlug {
			return fmt.Errorf("scoped namespace %q does not match service %q", parts[0], serviceSlug)
		}
		return nil
	case 3:
		if parts[1] != serviceSlug {
			return fmt.Errorf("scoped namespace %q does not match service %q", parts[1], serviceSlug)
		}
		return nil
	default:
		return fmt.Errorf("malformed scoped resource type %q: too many '/' segments", typ)
	}
}
