// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package accept

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/SeeMyPing/postier/internal/domain"
	"github.com/SeeMyPing/postier/internal/render"
)

// Request is a send, as submitted. It is transport-neutral: the REST API
// fills it from JSON, SMTP submission will fill it from a parsed message.
//
// Its JSON form is also what the idempotency hash is computed on, so field
// names and order are part of the contract: changing them invalidates the
// keys in flight during a rolling update.
type Request struct {
	From     string            `json:"from"`
	To       []string          `json:"to"`
	ReplyTo  []string          `json:"reply_to,omitempty"`
	Subject  string            `json:"subject"`
	Text     string            `json:"text,omitempty"`
	HTML     string            `json:"html,omitempty"`
	Headers  map[string]string `json:"headers,omitempty"`
	Tags     []string          `json:"tags,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// Last and omitted when empty: a request without attachments keeps the
	// hash it had before they existed.
	Attachments []Attachment `json:"attachments,omitempty"`
}

// Attachment is a file, or an inline image when it has a ContentID.
type Attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	ContentID   string `json:"content_id,omitempty"`
	Content     []byte `json:"content"`
}

// Limits bound a request. They are fixed in phase 0 and become per-tenant
// settings with the Tenant CRD.
type Limits struct {
	MaxRecipients    int
	MaxBodyBytes     int // text + HTML
	MaxTags          int
	MaxMetadataKeys  int
	MaxCustomHeaders int
	MaxAttachments   int
	// MaxAttachmentBytes is the total of a request, before base64.
	MaxAttachmentBytes int
	// MaxMessageBytes is the size of the message as it is sent: encoded
	// bodies and attachments, and headers. KumoMTA's request_body_limit
	// (kumo/policy/init.lua) must stay above twice this value.
	MaxMessageBytes int
}

// DefaultLimits are the limits of docs/architecture.md.
func DefaultLimits() Limits {
	return Limits{
		MaxRecipients:      50,
		MaxBodyBytes:       10 << 20,
		MaxTags:            10,
		MaxMetadataKeys:    20,
		MaxCustomHeaders:   20,
		MaxAttachments:     20,
		MaxAttachmentBytes: 15 << 20,
		MaxMessageBytes:    25 << 20,
	}
}

const (
	maxSubjectBytes       = 998 // one header line, RFC 5322 §2.1.1
	maxTagBytes           = 64
	maxMetadataKeyBytes   = 64
	maxMetadataValueBytes = 512
	maxIdempotencyKeyLen  = 255
)

var reTag = regexp.MustCompile(`^[A-Za-z0-9_.:-]+$`)

// validated is a request whose every field has been checked and normalised.
type validated struct {
	content  render.Message
	tags     []string
	metadata map[string]string
}

func (l Limits) validate(req Request) (validated, error) {
	var v validated

	from, err := domain.ParseMailbox(req.From)
	if err != nil {
		return v, domain.FieldErrorf("from", "%v", err)
	}
	v.content.From = from

	if len(req.To) == 0 {
		return v, domain.FieldErrorf("to", "at least one recipient is required")
	}
	if len(req.To) > l.MaxRecipients {
		return v, domain.FieldErrorf("to", "at most %d recipients per request, got %d", l.MaxRecipients, len(req.To))
	}
	seen := make(map[domain.Address]bool, len(req.To))
	for i, raw := range req.To {
		a, err := domain.ParseAddress(raw)
		if err != nil {
			return v, domain.FieldErrorf(fmt.Sprintf("to[%d]", i), "%v", err)
		}
		if seen[a] {
			// One recipient is one message: a duplicate would be sent twice.
			return v, domain.FieldErrorf(fmt.Sprintf("to[%d]", i), "duplicate recipient")
		}
		seen[a] = true
		v.content.To = append(v.content.To, a)
	}

	for i, raw := range req.ReplyTo {
		a, err := domain.ParseAddress(raw)
		if err != nil {
			return v, domain.FieldErrorf(fmt.Sprintf("reply_to[%d]", i), "%v", err)
		}
		v.content.ReplyTo = append(v.content.ReplyTo, a)
	}
	if len(req.ReplyTo) > 5 {
		return v, domain.FieldErrorf("reply_to", "at most 5 addresses")
	}

	subject := strings.TrimSpace(req.Subject)
	switch {
	case subject == "":
		return v, domain.FieldErrorf("subject", "a subject is required")
	case len(subject) > maxSubjectBytes:
		return v, domain.FieldErrorf("subject", "longer than %d bytes", maxSubjectBytes)
	case strings.ContainsAny(subject, "\r\n\x00"):
		return v, domain.FieldErrorf("subject", "must be a single line")
	case !utf8.ValidString(subject):
		return v, domain.FieldErrorf("subject", "must be valid UTF-8")
	}
	v.content.Subject = subject

	if req.Text == "" && req.HTML == "" {
		return v, domain.FieldErrorf("html", "a text or an html body is required")
	}
	if !utf8.ValidString(req.Text) {
		return v, domain.FieldErrorf("text", "must be valid UTF-8")
	}
	if !utf8.ValidString(req.HTML) {
		return v, domain.FieldErrorf("html", "must be valid UTF-8")
	}
	if n := len(req.Text) + len(req.HTML); n > l.MaxBodyBytes {
		return v, &domain.Error{
			Code:   domain.CodePayloadTooLarge,
			Detail: fmt.Sprintf("body of %d bytes exceeds the limit of %d", n, l.MaxBodyBytes),
		}
	}
	v.content.Text, v.content.HTML = req.Text, req.HTML

	if len(req.Headers) > l.MaxCustomHeaders {
		return v, domain.FieldErrorf("headers", "at most %d custom headers", l.MaxCustomHeaders)
	}
	for name, value := range req.Headers {
		if err := render.CheckHeader(name, value); err != nil {
			return v, domain.FieldErrorf("headers", "%v", err)
		}
	}
	v.content.Headers = req.Headers

	if v.content.Attachments, err = l.validateAttachments(req); err != nil {
		return v, err
	}

	if len(req.Tags) > l.MaxTags {
		return v, domain.FieldErrorf("tags", "at most %d tags", l.MaxTags)
	}
	v.tags = []string{}
	for i, tag := range req.Tags {
		if len(tag) > maxTagBytes || !reTag.MatchString(tag) {
			return v, domain.FieldErrorf(fmt.Sprintf("tags[%d]", i),
				"a tag is 1 to %d characters among letters, digits, '_', '.', ':' and '-'", maxTagBytes)
		}
		v.tags = append(v.tags, tag)
	}

	if len(req.Metadata) > l.MaxMetadataKeys {
		return v, domain.FieldErrorf("metadata", "at most %d keys", l.MaxMetadataKeys)
	}
	v.metadata = map[string]string{}
	for k, val := range req.Metadata {
		if k == "" || len(k) > maxMetadataKeyBytes || len(val) > maxMetadataValueBytes {
			return v, domain.FieldErrorf("metadata",
				"keys are 1 to %d bytes, values at most %d bytes", maxMetadataKeyBytes, maxMetadataValueBytes)
		}
		v.metadata[k] = val
	}
	return v, nil
}

func (l Limits) validateAttachments(req Request) ([]render.Attachment, error) {
	if len(req.Attachments) > l.MaxAttachments {
		return nil, domain.FieldErrorf("attachments", "at most %d attachments per request, got %d",
			l.MaxAttachments, len(req.Attachments))
	}
	total := 0
	for _, a := range req.Attachments {
		total += len(a.Content)
	}
	if total > l.MaxAttachmentBytes {
		return nil, &domain.Error{
			Code: domain.CodePayloadTooLarge, Field: "attachments",
			Detail: fmt.Sprintf("attachments of %d bytes in total exceed the limit of %d", total, l.MaxAttachmentBytes),
		}
	}

	out := make([]render.Attachment, 0, len(req.Attachments))
	contentIDs := make(map[string]bool, len(req.Attachments))
	for i, a := range req.Attachments {
		field := func(name string) string { return fmt.Sprintf("attachments[%d].%s", i, name) }
		if err := render.CheckFilename(a.Filename); err != nil {
			return nil, domain.FieldErrorf(field("filename"), "%v", err)
		}
		if err := render.CheckContentType(a.ContentType); err != nil {
			return nil, domain.FieldErrorf(field("content_type"), "%v", err)
		}
		if len(a.Content) == 0 {
			return nil, domain.FieldErrorf(field("content"), "the file is empty or missing")
		}
		if a.ContentID != "" {
			if err := render.CheckContentID(a.ContentID); err != nil {
				return nil, domain.FieldErrorf(field("content_id"), "%v", err)
			}
			if req.HTML == "" {
				return nil, domain.FieldErrorf(field("content_id"), "an inline image needs an html body to appear in")
			}
			if contentIDs[a.ContentID] {
				return nil, domain.FieldErrorf(field("content_id"), "used by another attachment of the request")
			}
			contentIDs[a.ContentID] = true
		}
		out = append(out, render.Attachment(a))
	}
	return out, nil
}

func validateIdempotencyKey(key string) error {
	if len(key) > maxIdempotencyKeyLen {
		return domain.FieldErrorf("Idempotency-Key", "longer than %d characters", maxIdempotencyKeyLen)
	}
	for _, r := range key {
		if r < 0x21 || r > 0x7e {
			return domain.FieldErrorf("Idempotency-Key", "must be printable ASCII without spaces")
		}
	}
	return nil
}
