// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package listen

import (
	"strings"
	"testing"

	messagesv1 "github.com/canonical/identity-platform-api/gen/go/authz/v1"
)

func validEnvelope() *messagesv1.PermissionUpdateEnvelope {
	return &messagesv1.PermissionUpdateEnvelope{
		Version:        "1",
		Service:        "payments",
		MessageId:      "msg-1",
		IdempotencyKey: "idem-1",
		Operations: []*messagesv1.PermissionOperation{
			{
				Op:       messagesv1.PermissionOp_PERMISSION_OP_WRITE,
				Subject:  "user:u1",
				Relation: "viewer",
				Object:   "invoice:inv-1",
			},
		},
	}
}

func TestValidator_Valid(t *testing.T) {
	v := NewValidator()
	if err := v.Validate(validEnvelope(), "payments"); err != nil {
		t.Fatalf("expected valid, got %v", err)
	}
}

func TestValidator_ServiceMismatch(t *testing.T) {
	v := NewValidator()
	env := validEnvelope()
	env.Service = "payments"
	if err := v.Validate(env, "invoicing"); err == nil {
		t.Fatal("expected mismatch error, got nil")
	}
}

func TestValidator_Rejects(t *testing.T) {
	v := NewValidator()

	cases := map[string]func(*messagesv1.PermissionUpdateEnvelope){
		"empty service":     func(e *messagesv1.PermissionUpdateEnvelope) { e.Service = "" },
		"empty idempotency": func(e *messagesv1.PermissionUpdateEnvelope) { e.IdempotencyKey = "" },
		"no operations or resource events": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = nil
		},
		"unspecified op": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Op = messagesv1.PermissionOp_PERMISSION_OP_UNSPECIFIED
		},
		"empty relation":                     func(e *messagesv1.PermissionUpdateEnvelope) { e.Operations[0].Relation = "" },
		"bad subject":                        func(e *messagesv1.PermissionUpdateEnvelope) { e.Operations[0].Subject = "user" },
		"bad object empty id":                func(e *messagesv1.PermissionUpdateEnvelope) { e.Operations[0].Object = "invoice:" },
		"bad subject empty typ":              func(e *messagesv1.PermissionUpdateEnvelope) { e.Operations[0].Subject = ":u1" },
		"bad subject empty userset relation": func(e *messagesv1.PermissionUpdateEnvelope) { e.Operations[0].Subject = "role:admin#" },
		"core group write": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Relation = "member"
			e.Operations[0].Object = "group:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		},
		"core group delete": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Op = messagesv1.PermissionOp_PERMISSION_OP_DELETE
			e.Operations[0].Relation = "member"
			e.Operations[0].Object = "group:aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		},
		"core group non-uuid write": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Relation = "can_view"
			e.Operations[0].Object = "group:g-1"
		},
		"core group uppercase uuid write": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Relation = "can_view"
			e.Operations[0].Object = "group:AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"
		},
		"resource event core group non-uuid": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "group:g-1"},
			}
		},
		"scoped 2-seg object wrong service": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "billing/invoice:inv-1"
		},
		"scoped 3-seg object wrong service": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "acme/billing/invoice:inv-1"
		},
		"scoped object empty segment": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/:inv-1"
		},
		"scoped object too many segments": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "a/payments/b/invoice:inv-1"
		},
		"resource event unspecified op": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_UNSPECIFIED, Object: "payments/invoice:inv-1"},
			}
		},
		"resource event bad object": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "invoice"},
			}
		},
		"resource event empty id": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "payments/invoice:"},
			}
		},
		"resource event cross-service 2-seg": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "billing/invoice:inv-1"},
			}
		},
		"resource event cross-service 3-seg": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "acme/billing/invoice:inv-1"},
			}
		},
		"object whitespace": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:inv 1"
		},
		"object hash": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:inv#1"
		},
		"object second colon": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:inv:1"
		},
		"object wildcard id": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:*"
		},
		"object too long": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:" + strings.Repeat("a", maxTypeIDLength)
		},
		"too many resource events": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			events := make([]*messagesv1.ResourceLifecycleEvent, maxResourceEventsPerEnvelope+1)
			for i := range events {
				events[i] = &messagesv1.ResourceLifecycleEvent{
					Op:     messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED,
					Object: "payments/invoice:inv-1",
				}
			}
			e.ResourceEvents = events
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnvelope()
			mutate(env)
			if err := v.Validate(env, "payments"); err == nil {
				t.Errorf("expected error for %q, got nil", name)
			}
		})
	}
}

func TestValidator_ScopedGroupObjectAllowed(t *testing.T) {
	v := NewValidator()
	env := validEnvelope()
	env.Service = "support"
	env.Operations[0].Relation = "member"
	env.Operations[0].Object = "support/group:g-1"
	if err := v.Validate(env, "support"); err != nil {
		t.Fatalf("expected scoped service group object to be allowed, got %v", err)
	}
}

func TestValidator_CoreGroupNonMemberAllowed(t *testing.T) {
	v := NewValidator()
	const validGID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	for _, rel := range []string{"can_view", "can_edit", "can_delete"} {
		env := validEnvelope()
		env.Operations[0].Subject = "role:admin#assignee"
		env.Operations[0].Relation = rel
		env.Operations[0].Object = "group:" + validGID
		if err := v.Validate(env, "payments"); err != nil {
			t.Fatalf("expected core group %q relation to be allowed, got %v", rel, err)
		}
	}
}

func TestValidator_SubjectUserset(t *testing.T) {
	v := NewValidator()
	env := validEnvelope()
	env.Operations[0].Subject = "role:admin#assignee"
	if err := v.Validate(env, "payments"); err != nil {
		t.Fatalf("expected valid userset subject, got %v", err)
	}
}

func TestValidator_ResourceEventsAndScopes(t *testing.T) {
	v := NewValidator()

	cases := map[string]func(*messagesv1.PermissionUpdateEnvelope){
		"created 2-seg matching service": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "payments/invoice:inv-1"},
			}
		},
		"deleted 3-seg matching service": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_DELETED, Object: "acme/payments/invoice:inv-1"},
			}
		},
		"unscoped type allowed at ingestion": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations = nil
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "tenant:t-1"},
			}
		},
		"combined operations and resource events": func(e *messagesv1.PermissionUpdateEnvelope) {
			e.Operations[0].Object = "payments/invoice:inv-1"
			e.ResourceEvents = []*messagesv1.ResourceLifecycleEvent{
				{Op: messagesv1.ResourceEventOp_RESOURCE_EVENT_OP_CREATED, Object: "payments/invoice:inv-1"},
			}
		},
	}

	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			env := validEnvelope()
			mutate(env)
			if err := v.Validate(env, "payments"); err != nil {
				t.Fatalf("expected valid for %q, got %v", name, err)
			}
		})
	}
}
