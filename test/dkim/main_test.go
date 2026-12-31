// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
)

const (
	base     = "From: Acme <no-reply@acme.test>\r\nTo: <x@example.org>\r\nSubject: Test\r\n"
	oneClick = "List-Unsubscribe: <https://acme.test/u>\r\nList-Unsubscribe-Post: List-Unsubscribe=One-Click\r\n"
	body     = "\r\nHello\r\n"
)

var oneClickHeaders = map[string]string{
	unsubscribe:     "<https://acme.test/u>",
	unsubscribePost: "List-Unsubscribe=One-Click",
}

func newKey(t *testing.T) (*rsa.PrivateKey, []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return key, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func sign(t *testing.T, key *rsa.PrivateKey, message string, headers ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	err := dkim.Sign(&out, strings.NewReader(message), &dkim.SignOptions{
		Domain: "acme.test", Selector: "pst1", Signer: key,
		HeaderCanonicalization: dkim.CanonicalizationRelaxed,
		BodyCanonicalization:   dkim.CanonicalizationRelaxed,
		HeaderKeys:             headers,
	})
	if err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// TestCheck: the bench check is only worth something if it fails on what it
// is meant to catch.
func TestCheck(t *testing.T) {
	key, keyPEM := newKey(t)
	v, err := newVerifier("acme.test", "pst1", keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	other, _ := newKey(t)

	for name, tc := range map[string]struct {
		raw  []byte
		sent map[string]string
		want string // substring of the error, empty when the check passes
	}{
		"both signed": {
			sign(t, key, base+oneClick+body, "From", "Subject", unsubscribe, unsubscribe, unsubscribePost, unsubscribePost), oneClickHeaders, "",
		},
		"unsubscribe signed once": {
			sign(t, key, base+oneClick+body, "From", "Subject", unsubscribe, unsubscribePost, unsubscribePost), oneClickHeaders, "still valid with a second List-Unsubscribe",
		},
		"post signed once": {
			sign(t, key, base+oneClick+body, "From", "Subject", unsubscribe, unsubscribe, unsubscribePost), oneClickHeaders, "still valid with a second List-Unsubscribe-Post",
		},
		"none": {
			sign(t, key, base+body, "From", "Subject"), nil, "",
		},
		"neither signed": {
			sign(t, key, base+oneClick+body, "From", "Subject"), oneClickHeaders, "List-Unsubscribe is not signed",
		},
		"post not signed": {
			sign(t, key, base+oneClick+body, "From", "Subject", unsubscribe, unsubscribe), oneClickHeaders, "List-Unsubscribe-Post is not signed",
		},
		"signed while absent": {
			sign(t, key, base+body, "From", "Subject", unsubscribe), nil, "signed but absent",
		},
		"header lost": {
			sign(t, key, base+body, "From", "Subject"), oneClickHeaders, "List-Unsubscribe = []",
		},
		"wrong key": {
			sign(t, other, base+oneClick+body, "From", unsubscribe, unsubscribePost), oneClickHeaders, "invalid DKIM signature",
		},
		"unsigned": {
			[]byte(base + body), nil, "0 DKIM signatures",
		},
	} {
		err := v.check(tc.raw, tc.sent)
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}

func TestNewVerifierNeedsAKey(t *testing.T) {
	if _, err := newVerifier("acme.test", "pst1", nil); err == nil {
		t.Error("empty key accepted")
	}
}
