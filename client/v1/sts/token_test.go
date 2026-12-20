// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package stsv1_test

import (
	"reflect"
	"testing"

	stsv1 "github.com/canonical/identity-platform-api/gen/go/sts/v1"
	"google.golang.org/protobuf/encoding/protojson"
)

func TestTokenClaims_ProtojsonDecodeDiscardUnknown(t *testing.T) {
	payload := []byte(`{
		"iss": "https://sts.canonical.com",
		"sub": "a1b2c3d4-e5f6-4789-abcd-ef1234567890",
		"aud": "internal-services",
		"iat": 1700000000,
		"exp": 1700003600,
		"email": "alice@canonical.com",
		"name": "Alice Smith",
		"tenant_id": "canonical",
		"groups": ["g-eng", "g-ops"],
		"u1_sso_id": "Xb6LTdm",
		"future_claim": {"nested": true}
	}`)

	var claims stsv1.TokenClaims
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &claims); err != nil {
		t.Fatalf("protojson.Unmarshal failed: %v", err)
	}
	if claims.GetIss() != "https://sts.canonical.com" {
		t.Errorf("Iss = %q, want %q", claims.GetIss(), "https://sts.canonical.com")
	}
	if claims.GetSub() != "a1b2c3d4-e5f6-4789-abcd-ef1234567890" {
		t.Errorf("Sub = %q, want UUID", claims.GetSub())
	}
	if claims.GetAud() != "internal-services" {
		t.Errorf("Aud = %q, want %q", claims.GetAud(), "internal-services")
	}
	if claims.GetIat() != 1700000000 || claims.GetExp() != 1700003600 {
		t.Errorf("Iat/Exp = (%d, %d), want (1700000000, 1700003600)", claims.GetIat(), claims.GetExp())
	}
	if claims.GetEmail() != "alice@canonical.com" {
		t.Errorf("Email = %q, want %q", claims.GetEmail(), "alice@canonical.com")
	}
	if claims.GetName() != "Alice Smith" {
		t.Errorf("Name = %q, want %q", claims.GetName(), "Alice Smith")
	}
	if claims.GetTenantId() != "canonical" {
		t.Errorf("TenantId = %q, want %q", claims.GetTenantId(), "canonical")
	}
	wantGroups := []string{"g-eng", "g-ops"}
	if !reflect.DeepEqual(claims.GetGroups(), wantGroups) {
		t.Errorf("Groups = %#v, want %#v", claims.GetGroups(), wantGroups)
	}
	if claims.GetU1SsoId() != "Xb6LTdm" {
		t.Errorf("U1SsoId = %q, want %q", claims.GetU1SsoId(), "Xb6LTdm")
	}
	if claims.GetClientId() != "" || claims.GetScope() != "" {
		t.Errorf("expected empty M2M fields, got client_id=%q scope=%q", claims.GetClientId(), claims.GetScope())
	}
}

func TestTokenClaims_ProtojsonDecodeM2MAndSparseClaims(t *testing.T) {
	payload := []byte(`{
		"sub": "backup-worker-daemon",
		"client_id": "backup-worker-daemon",
		"email": "backup-worker-daemon@serviceaccount.local",
		"scope": "read write"
	}`)

	var claims stsv1.TokenClaims
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &claims); err != nil {
		t.Fatalf("protojson.Unmarshal failed: %v", err)
	}

	if claims.GetSub() != "backup-worker-daemon" || claims.GetClientId() != "backup-worker-daemon" {
		t.Errorf("Sub/ClientId = (%q, %q)", claims.GetSub(), claims.GetClientId())
	}
	if claims.GetEmail() != "backup-worker-daemon@serviceaccount.local" {
		t.Errorf("Email = %q, want %q", claims.GetEmail(), "backup-worker-daemon@serviceaccount.local")
	}
	if claims.GetScope() != "read write" {
		t.Errorf("Scope = %q, want %q", claims.GetScope(), "read write")
	}
	if claims.GetTenantId() != "" || len(claims.GetGroups()) != 0 || claims.GetU1SsoId() != "" ||
		claims.GetIss() != "" || claims.GetAud() != "" || claims.GetName() != "" ||
		claims.GetIat() != 0 || claims.GetExp() != 0 {
		t.Errorf("expected sparse optional fields empty, got %+v", &claims)
	}
}

func TestTokenClaims_ProtojsonEdgeAndInvalidCases(t *testing.T) {
	t.Run("explicit empty and null optional fields", func(t *testing.T) {
		payload := []byte(`{"sub":"u-1","tenant_id":null,"groups":[]}`)
		var claims stsv1.TokenClaims
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &claims); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if claims.GetSub() != "u-1" || claims.GetTenantId() != "" || len(claims.GetGroups()) != 0 {
			t.Errorf("unexpected claims: %+v", &claims)
		}

		payloadNullGroups := []byte(`{"sub":"u-1","groups":null}`)
		var claims2 stsv1.TokenClaims
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payloadNullGroups, &claims2); err != nil {
			t.Fatalf("unexpected error for null groups: %v", err)
		}
		if len(claims2.GetGroups()) != 0 {
			t.Errorf("expected empty groups, got %v", claims2.GetGroups())
		}
	})

	t.Run("invalid types rejected", func(t *testing.T) {
		for _, payload := range []string{
			`{"sub":"u-1","groups":"not-an-array"}`,
			`{"sub":"u-1","iat":1700000000.5}`,
		} {
			var claims stsv1.TokenClaims
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(payload), &claims); err == nil {
				t.Errorf("expected protojson error for %s, got nil", payload)
			}
		}
	})
}
