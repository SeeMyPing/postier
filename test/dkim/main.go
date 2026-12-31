// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

// Command dkim checks, on a running test bench, that KumoMTA signs the
// unsubscribe headers as one-click unsubscribe requires (RFC 8058).
//
// It sends messages through the public API, reads them back from Mailpit as
// they were delivered, and validates their DKIM signature the way a mailbox
// provider does, with an implementation that is not KumoMTA's. The bench
// has no DNS: the public key is derived from the private key of the
// bench, read on standard input. `make bench-dkim` provides it.
package main

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/textproto"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/emersion/go-msgauth/dkim"

	"github.com/SeeMyPing/postier/internal/dnscheck"
)

const (
	unsubscribe     = "List-Unsubscribe"
	unsubscribePost = "List-Unsubscribe-Post"
)

// sample is a message to send, described by its unsubscribe headers.
type sample struct {
	name    string
	headers map[string]string
}

var samples = []sample{
	{"one-click", map[string]string{
		// Long enough to be folded over several lines.
		unsubscribe:     "<https://acme.test/unsubscribe?token=" + strings.Repeat("0123456789abcdef", 10) + ">, <mailto:unsubscribe@acme.test>",
		unsubscribePost: "List-Unsubscribe=One-Click",
	}},
	{"mailto-only", map[string]string{unsubscribe: "<mailto:unsubscribe@acme.test>"}},
	{"no-unsubscribe", nil},
}

// verifier validates the signatures of one domain.
type verifier struct {
	domain string
	lookup func(name string) ([]string, error)
}

// newVerifier publishes the public half of a PEM private key under the DNS
// name where receivers would look for it.
func newVerifier(domain, selector string, keyPEM []byte) (*verifier, error) {
	block, _ := pem.Decode(keyPEM)
	if block == nil {
		return nil, errors.New("no PEM private key on standard input")
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	key, ok := parsed.(*rsa.PrivateKey)
	if !ok {
		return nil, fmt.Errorf("unexpected key type %T", parsed)
	}
	public, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		return nil, err
	}
	record := dnscheck.DKIMValue(base64.StdEncoding.EncodeToString(public))
	name := selector + "._domainkey." + domain
	return &verifier{domain: domain, lookup: func(asked string) ([]string, error) {
		if strings.TrimSuffix(asked, ".") != name {
			return nil, fmt.Errorf("no TXT record for %s", asked)
		}
		return []string{record}, nil
	}}, nil
}

// signedHeaders validates the message and returns the header fields its
// signature covers.
func (v *verifier) signedHeaders(raw []byte) ([]string, error) {
	sigs, err := dkim.VerifyWithOptions(bytes.NewReader(raw), &dkim.VerifyOptions{LookupTXT: v.lookup})
	if err != nil {
		return nil, err
	}
	if len(sigs) != 1 {
		return nil, fmt.Errorf("%d DKIM signatures, want 1", len(sigs))
	}
	if sigs[0].Err != nil {
		return nil, fmt.Errorf("invalid DKIM signature: %w", sigs[0].Err)
	}
	if sigs[0].Domain != v.domain {
		return nil, fmt.Errorf("signed by %s, want %s", sigs[0].Domain, v.domain)
	}
	return sigs[0].HeaderKeys, nil
}

// check verifies a delivered message that was sent with these headers.
func (v *verifier) check(raw []byte, sent map[string]string) error {
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		return err
	}
	signed, err := v.signedHeaders(raw)
	if err != nil {
		return err
	}
	for _, name := range []string{unsubscribe, unsubscribePost} {
		value, present := sent[name]
		got := msg.Header[textproto.CanonicalMIMEHeaderKey(name)]
		covered := slices.ContainsFunc(signed, func(s string) bool { return strings.EqualFold(s, name) })

		if !present {
			if len(got) != 0 {
				return fmt.Errorf("%s was added: %q", name, got)
			}
			// A mailing list adds its own: the signature must survive it.
			if covered {
				return fmt.Errorf("%s is signed but absent", name)
			}
			if _, err := v.signedHeaders(append([]byte(name+": <mailto:list@example.org>\r\n"), raw...)); err != nil {
				return fmt.Errorf("%s added by a relay: %w", name, err)
			}
			continue
		}

		if len(got) != 1 || got[0] != value {
			return fmt.Errorf("%s = %q, want %q", name, got, value)
		}
		if !covered {
			return fmt.Errorf("%s is not signed (h=%s)", name, strings.Join(signed, ":"))
		}
		// The proof that matters: changing the header breaks the signature.
		altered := bytes.Replace(raw, []byte("\r\n"+name+":"), []byte("\r\n"+name+": <https://evil.example/>,"), 1)
		if bytes.Equal(altered, raw) {
			return fmt.Errorf("%s not found in the raw message", name)
		}
		if _, err := v.signedHeaders(altered); err == nil {
			return fmt.Errorf("the signature is still valid with %s altered", name)
		}
		// Nor can a second one be put above it, where a mailbox provider may
		// read it instead.
		added := append([]byte(name+": <https://evil.example/>\r\n"), raw...)
		if _, err := v.signedHeaders(added); err == nil {
			return fmt.Errorf("the signature is still valid with a second %s", name)
		}
	}
	return nil
}

// bench talks to the public API of Postier and to Mailpit.
type bench struct {
	api, mailpit, key string
}

func (b bench) do(ctx context.Context, method, target string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(target, b.api) {
		req.Header.Set("Authorization", "Bearer "+b.key)
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%s %s: HTTP %d: %s", method, target, resp.StatusCode, raw)
	}
	return raw, nil
}

// deliver sends the sample and returns the message Mailpit received.
func (b bench) deliver(ctx context.Context, domain string, s sample) ([]byte, error) {
	// A recipient of its own, to find the message among earlier runs.
	rcpt := fmt.Sprintf("%s-%x@example.org", s.name, time.Now().UnixNano())
	body, err := json.Marshal(map[string]any{
		"from":    "Acme <no-reply@" + domain + ">",
		"to":      []string{rcpt},
		"subject": "DKIM " + s.name,
		"text":    "Bonjour.",
		"html":    "<p>Bonjour.</p>",
		"headers": s.headers,
	})
	if err != nil {
		return nil, err
	}
	if _, err := b.do(ctx, http.MethodPost, b.api+"/v1/emails", body); err != nil {
		return nil, err
	}

	search := b.mailpit + "/api/v1/search?query=" + url.QueryEscape(`to:"`+rcpt+`"`)
	for {
		raw, err := b.do(ctx, http.MethodGet, search, nil)
		if err != nil {
			return nil, err
		}
		var found struct {
			Messages []struct{ ID string } `json:"messages"`
		}
		if err := json.Unmarshal(raw, &found); err != nil {
			return nil, err
		}
		if len(found.Messages) > 0 {
			return b.do(ctx, http.MethodGet, b.mailpit+"/api/v1/message/"+found.Messages[0].ID+"/raw", nil)
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%s was not delivered: %w", rcpt, ctx.Err())
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func main() { os.Exit(run()) }

// run returns the process exit code: 0 when every signature is as expected.
func run() int {
	var (
		api      = flag.String("api", "http://localhost:8080", "base URL of the Postier API")
		mailpit  = flag.String("mailpit", "http://localhost:8025", "base URL of Mailpit")
		domain   = flag.String("domain", "acme.test", "sending domain")
		selector = flag.String("selector", "pst1", "DKIM selector")
		timeout  = flag.Duration("timeout", time.Minute, "how long to wait for the deliveries")
	)
	flag.Parse()
	key := os.Getenv("POSTIER_API_KEY")
	if key == "" {
		fmt.Println("FAIL: POSTIER_API_KEY is not set")
		return 1
	}
	keyPEM, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Printf("FAIL: %v\n", err)
		return 1
	}
	v, err := newVerifier(*domain, *selector, keyPEM)
	if err != nil {
		fmt.Printf("FAIL: %v\n", err)
		return 1
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	b := bench{api: *api, mailpit: *mailpit, key: key}
	status := 0
	for _, s := range samples {
		raw, err := b.deliver(ctx, *domain, s)
		if err == nil {
			err = v.check(raw, s.headers)
		}
		if err != nil {
			fmt.Printf("FAIL %s: %v\n", s.name, err)
			status = 1
			continue
		}
		fmt.Printf("PASS %s\n", s.name)
	}
	return status
}
