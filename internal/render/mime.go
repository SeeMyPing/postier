// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

// Package render turns an accepted request into a MIME message.
package render

import (
	"bytes"
	"errors"
	"fmt"
	nettextproto "net/textproto"
	"sort"
	"strings"
	"time"

	"github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/SeeMyPing/postier/internal/domain"
)

// Message is the content of a send, already validated and normalised.
type Message struct {
	From    domain.Mailbox
	To      []domain.Address
	ReplyTo []domain.Address
	Subject string
	Text    string
	HTML    string
	Headers map[string]string
	// Attachments are the files and the inline images, in display order.
	Attachments []Attachment
	Date        time.Time
}

// ErrHeaderNotAllowed is returned for a custom header Postier owns or that
// would let a client alter routing or authentication.
var ErrHeaderNotAllowed = errors.New("header not allowed")

// reservedHeaders cannot be set by a client: Postier or the MTA writes them.
var reservedHeaders = map[string]bool{
	"From": true, "To": true, "Cc": true, "Bcc": true, "Sender": true,
	"Reply-To": true, "Subject": true, "Date": true, "Message-Id": true,
	"Mime-Version": true, "Content-Type": true, "Content-Transfer-Encoding": true,
	"Return-Path": true, "Received": true, "Dkim-Signature": true,
	"Authentication-Results": true, "Arc-Seal": true,
	"Arc-Message-Signature": true, "Arc-Authentication-Results": true,
}

// CheckHeader validates a custom header.
func CheckHeader(name, value string) error {
	canon := nettextproto.CanonicalMIMEHeaderKey(name)
	if name == "" || len(name) > 64 {
		return fmt.Errorf("%w: %q: invalid name", ErrHeaderNotAllowed, name)
	}
	for _, r := range name {
		// RFC 5322 ftext: printable ASCII except colon.
		if r <= ' ' || r >= 0x7f || r == ':' {
			return fmt.Errorf("%w: %q: invalid name", ErrHeaderNotAllowed, name)
		}
	}
	if reservedHeaders[canon] || strings.HasPrefix(canon, "X-Postier-") {
		return fmt.Errorf("%w: %q is set by Postier", ErrHeaderNotAllowed, name)
	}
	if len(value) > 998 || strings.ContainsAny(value, "\r\n\x00") {
		return fmt.Errorf("%w: %q: invalid value", ErrHeaderNotAllowed, name)
	}
	return nil
}

// Build renders the message, without a Message-ID.
//
// The Message-ID is unique per recipient and is added by dispatch at
// injection time (see WithMessageID). Leaving it out here is what lets all
// the recipients of a send share a single stored body.
//
// The output is pure ASCII with CRLF line endings: headers are RFC 2047
// encoded, bodies quoted-printable and attachments base64, so the message
// survives any relay and the JSON transport of the injection API.
func Build(m Message) ([]byte, error) {
	if m.Text == "" && m.HTML == "" {
		return nil, errors.New("render: a message needs a text or an HTML body")
	}
	if len(m.To) == 0 {
		return nil, errors.New("render: a message needs a recipient")
	}

	var h mail.Header
	h.SetDate(m.Date)
	h.SetAddressList("From", []*mail.Address{{Name: m.From.Name, Address: m.From.Address.String()}})
	h.SetAddressList("To", addressList(m.To))
	if len(m.ReplyTo) > 0 {
		h.SetAddressList("Reply-To", addressList(m.ReplyTo))
	}
	h.SetSubject(m.Subject)
	h.Set("MIME-Version", "1.0")

	names := make([]string, 0, len(m.Headers))
	for name := range m.Headers {
		names = append(names, name)
	}
	sort.Strings(names) // stable output: same request, same bytes
	for _, name := range names {
		if err := CheckHeader(name, m.Headers[name]); err != nil {
			return nil, err
		}
		h.Set(name, m.Headers[name])
	}

	content, err := contentOf(m)
	if err != nil {
		return nil, err
	}
	for fields := content.header.Fields(); fields.Next(); {
		h.Set(fields.Key(), fields.Value())
	}

	var buf bytes.Buffer
	buf.Grow(content.size())
	if err := textproto.WriteHeader(&buf, h.Header.Header); err != nil {
		return nil, err
	}
	if err := content.write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// contentOf arranges the bodies and the attachments. In full, with every
// level left out when it would hold a single part:
//
//	multipart/mixed
//	├── multipart/alternative
//	│   ├── text/plain
//	│   └── multipart/related
//	│       ├── text/html
//	│       └── inline images
//	└── attachments
func contentOf(m Message) (part, error) {
	var inline, attached []part
	for _, a := range m.Attachments {
		p, err := attachmentPart(a)
		if err != nil {
			return part{}, err
		}
		if a.ContentID != "" {
			inline = append(inline, p)
		} else {
			attached = append(attached, p)
		}
	}
	if len(inline) > 0 && m.HTML == "" {
		return part{}, errors.New("render: an inline image needs an HTML body")
	}

	var content part
	if m.HTML != "" {
		content = textPart("text/html", m.HTML)
		if len(inline) > 0 {
			// RFC 2387 requires the type of the root part.
			content = group("multipart/related", map[string]string{"type": "text/html"},
				append([]part{content}, inline...)...)
		}
	}
	switch {
	case m.HTML == "":
		content = textPart("text/plain", m.Text)
	case m.Text != "":
		// The richest alternative goes last.
		content = group("multipart/alternative", nil, textPart("text/plain", m.Text), content)
	}
	if len(attached) > 0 {
		content = group("multipart/mixed", nil, append([]part{content}, attached...)...)
	}
	return content, nil
}

func addressList(addrs []domain.Address) []*mail.Address {
	out := make([]*mail.Address, len(addrs))
	for i, a := range addrs {
		out[i] = &mail.Address{Address: a.String()}
	}
	return out
}

// WithMessageID returns the message with a Message-ID header prepended.
// messageID includes its angle brackets.
func WithMessageID(mime []byte, messageID string) []byte {
	out := make([]byte, 0, len(mime)+len(messageID)+16)
	out = append(out, "Message-ID: "...)
	out = append(out, messageID...)
	out = append(out, "\r\n"...)
	return append(out, mime...)
}
