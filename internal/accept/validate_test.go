// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package accept

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/SeeMyPing/postier/internal/domain"
)

func requestWith(attachments ...Attachment) Request {
	return Request{
		From: "Acme <no-reply@acme.test>", To: []string{"alice@example.org"},
		Subject: "Votre facture", HTML: `<img src="cid:logo">`, Attachments: attachments,
	}
}

func file(size int) Attachment {
	return Attachment{Filename: "reçu.pdf", ContentType: "application/pdf", Content: make([]byte, size)}
}

func image(id string) Attachment {
	return Attachment{Filename: "logo.png", ContentType: "image/png", ContentID: id, Content: []byte("x")}
}

func TestValidateAttachments(t *testing.T) {
	limits := DefaultLimits()
	many := func(n int) []Attachment {
		out := make([]Attachment, n)
		for i := range out {
			out[i] = file(1)
		}
		return out
	}

	for name, req := range map[string]Request{
		"file and image":     requestWith(file(10), image("logo")),
		"same name twice":    requestWith(file(1), file(1)),
		"as many as allowed": requestWith(many(limits.MaxAttachments)...),
		"as big as allowed":  requestWith(file(limits.MaxAttachmentBytes-1), file(1)),
	} {
		v, err := limits.validate(req)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(v.content.Attachments) != len(req.Attachments) || v.content.Attachments[0].Filename != "reçu.pdf" {
			t.Errorf("%s: %d attachments kept", name, len(v.content.Attachments))
		}
	}

	edited := func(edit func(*Attachment)) Request {
		a := file(1)
		edit(&a)
		return requestWith(file(1), a)
	}
	textOnly := requestWith(image("logo"))
	textOnly.HTML, textOnly.Text = "", "hello"
	for name, tc := range map[string]struct {
		req    Request
		code   domain.ErrorCode
		field  string
		detail string
	}{
		"too many":         {requestWith(many(21)...), domain.CodeInvalidRequest, "attachments", "at most 20 attachments per request, got 21"},
		"too big together": {requestWith(file(15<<20), file(1)), domain.CodePayloadTooLarge, "attachments", "15728641 bytes in total exceed the limit of 15728640"},
		"header injection": {
			edited(func(a *Attachment) { a.Filename = "a.pdf\r\nBcc: evil@example.org" }),
			domain.CodeInvalidRequest, "attachments[1].filename", "control characters",
		},
		"no filename":     {edited(func(a *Attachment) { a.Filename = "" }), domain.CodeInvalidRequest, "attachments[1].filename", "required"},
		"no content type": {edited(func(a *Attachment) { a.ContentType = "" }), domain.CodeInvalidRequest, "attachments[1].content_type", "required"},
		"no content":      {edited(func(a *Attachment) { a.Content = nil }), domain.CodeInvalidRequest, "attachments[1].content", "empty"},
		"bad content id":  {requestWith(image("<logo>")), domain.CodeInvalidRequest, "attachments[0].content_id", "angle brackets"},
		"same content id": {requestWith(image("logo"), image("logo")), domain.CodeInvalidRequest, "attachments[1].content_id", "another attachment"},
		"image in text":   {textOnly, domain.CodeInvalidRequest, "attachments[0].content_id", "html body"},
	} {
		_, err := limits.validate(tc.req)
		var de *domain.Error
		if !errors.As(err, &de) {
			t.Errorf("%s: err = %v", name, err)
			continue
		}
		if de.Code != tc.code || de.Field != tc.field || !strings.Contains(de.Detail, tc.detail) {
			t.Errorf("%s: %v", name, de)
		}
	}
}

// The hash of a request without attachments is the one it had before they
// existed: keys in flight survive a rolling update. With attachments, each
// byte counts.
func TestHashRequestAttachments(t *testing.T) {
	const before = "132effb75d6aefeb23cf773df6ae7236c86dc6f4f757886d33916df1d3520577"
	if got := hex.EncodeToString(hashRequest(requestWith())); got != before {
		t.Errorf("hash = %s, want %s", got, before)
	}
	a, b := requestWith(file(3)), requestWith(file(3))
	if string(hashRequest(a)) != string(hashRequest(b)) {
		t.Error("equal requests hash differently")
	}
	b.Attachments[0].Content[2] = 1
	if string(hashRequest(a)) == string(hashRequest(b)) {
		t.Error("a different file has the same hash")
	}
}
