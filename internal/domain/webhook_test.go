// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package domain

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestWebhookSecret(t *testing.T) {
	secret := NewWebhookSecret()
	key, err := ParseWebhookSecret(secret)
	if err != nil || len(key) != 32 {
		t.Fatalf("a generated secret does not parse: %d bytes, %v", len(key), err)
	}
	if NewWebhookSecret() == secret {
		t.Fatal("two generated secrets are equal")
	}

	encode := func(n int) string {
		return base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", n)))
	}
	for name, tc := range map[string]struct {
		secret string
		ok     bool
	}{
		"shortest":         {"whsec_" + encode(24), true},
		"longest":          {"whsec_" + encode(64), true},
		"too short":        {"whsec_" + encode(23), false},
		"too long":         {"whsec_" + encode(65), false},
		"empty":            {"", false},
		"prefix only":      {"whsec_", false},
		"no prefix":        {encode(32), false},
		"not base64":       {"whsec_" + strings.Repeat("!", 44), false},
		"trailing newline": {"whsec_" + encode(32) + "\n", false},
	} {
		if _, err := ParseWebhookSecret(tc.secret); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
}
