// Copyright 2026 Canonical Ltd.
// SPDX-License-Identifier: AGPL-3.0-only

package stsv1

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// NormalizeRFC7519Claims walks the top-level JSON object strictly (rejecting
// duplicate keys and trailing tokens) and strips only array-typed "aud" or
// fractional/exponent "iat"/"exp" NumericDate fields so protojson can decode
// verified RFC 7519 JWT payloads without relaxing duplicate-key rejection.
func NormalizeRFC7519Claims(rawClaims json.RawMessage) ([]byte, bool, error) {
	dec := json.NewDecoder(bytes.NewReader(rawClaims))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	delim, ok := tok.(json.Delim)
	if !ok || delim != '{' {
		return nil, false, errors.New("claims must be a JSON object")
	}

	seen := make(map[string]struct{})
	var out bytes.Buffer
	out.WriteByte('{')
	first := true
	stripped := false

	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, false, errors.New("invalid JSON key")
		}
		if _, dup := seen[key]; dup {
			return nil, false, errors.New("duplicate claim key")
		}
		seen[key] = struct{}{}

		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false, err
		}
		trimmed := bytes.TrimSpace(val)
		if (key == "aud" && len(trimmed) > 0 && trimmed[0] == '[') ||
			((key == "iat" || key == "exp") && isFractionalJSONNumber(trimmed)) {
			stripped = true
			continue
		}

		if !first {
			out.WriteByte(',')
		}
		first = false
		keyBytes, err := json.Marshal(key)
		if err != nil {
			return nil, false, err
		}
		out.Write(keyBytes)
		out.WriteByte(':')
		out.Write(trimmed)
	}

	endTok, err := dec.Token()
	if err != nil {
		return nil, false, err
	}
	if endDelim, ok := endTok.(json.Delim); !ok || endDelim != '}' {
		return nil, false, errors.New("expected closing brace")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false, errors.New("unexpected trailing data")
	}

	out.WriteByte('}')
	return out.Bytes(), stripped, nil
}

func isFractionalJSONNumber(raw []byte) bool {
	if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) {
		return false
	}
	return bytes.ContainsAny(raw, ".eE")
}
