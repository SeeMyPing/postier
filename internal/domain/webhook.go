// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package domain

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
)

// The signing secret of a webhook endpoint, in the format of the Standard
// Webhooks specification: "whsec_" and the base64 of 24 to 64 random bytes.
// Receivers paste it as is into any library that follows the specification.
const (
	webhookSecretPrefix = "whsec_"
	webhookSecretMin    = 24
	webhookSecretMax    = 64
	// webhookSecretLen is the size of the secrets Postier generates: that of
	// the output of HMAC-SHA256.
	webhookSecretLen = 32
)

// ErrBadWebhookSecret means a value is not a Standard Webhooks secret. It
// never carries the value.
var ErrBadWebhookSecret = errors.New("not a webhook signing secret: expected whsec_ followed by the base64 of 24 to 64 bytes")

// NewWebhookSecret generates a signing secret.
func NewWebhookSecret() string {
	// crypto/rand.Read never fails on supported platforms (Go 1.24+).
	key := make([]byte, webhookSecretLen)
	_, _ = rand.Read(key)
	return webhookSecretPrefix + base64.StdEncoding.EncodeToString(key)
}

// ParseWebhookSecret returns the HMAC key a signing secret stands for.
func ParseWebhookSecret(secret string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(secret, webhookSecretPrefix)
	if !ok {
		return nil, ErrBadWebhookSecret
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(key) < webhookSecretMin || len(key) > webhookSecretMax {
		return nil, ErrBadWebhookSecret
	}
	// Go's decoder skips line breaks. Receivers may not: a Secret made from
	// a file with a trailing newline must be refused here, not discovered
	// through signatures that never match.
	if base64.StdEncoding.EncodeToString(key) != encoded {
		return nil, ErrBadWebhookSecret
	}
	return key, nil
}
