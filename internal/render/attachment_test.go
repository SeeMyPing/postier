// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package render

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"slices"
	"strings"
	"testing"
)

// leaf is a decoded part of a received message.
type leaf struct {
	path   string // enclosing multipart types and its own, "/"-separated
	header textproto.MIMEHeader
	body   []byte
}

// leaves reads a message back with the standard library, not with the one
// that wrote it.
func leaves(t *testing.T, raw []byte) []leaf {
	t.Helper()
	m := parse(t, raw)
	return walk(t, "", textproto.MIMEHeader(m.Header), m.Body)
}

func walk(t *testing.T, path string, h textproto.MIMEHeader, body io.Reader) []leaf {
	t.Helper()
	ctype, params, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		t.Fatalf("Content-Type %q: %v", h.Get("Content-Type"), err)
	}
	if kind, ok := strings.CutPrefix(ctype, "multipart/"); ok {
		var out []leaf
		mr := multipart.NewReader(body, params["boundary"])
		for {
			p, err := mr.NextPart()
			if errors.Is(err, io.EOF) {
				return out
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, walk(t, path+kind+"/", p.Header, p)...)
		}
	}
	if h.Get("Content-Transfer-Encoding") == "base64" {
		body = base64.NewDecoder(base64.StdEncoding, body)
	}
	raw, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return []leaf{{path: path + ctype, header: h, body: raw}}
}

func filename(t *testing.T, l leaf) (disposition, name string) {
	t.Helper()
	disposition, params, err := mime.ParseMediaType(l.header.Get("Content-Disposition"))
	if err != nil {
		t.Fatalf("Content-Disposition %q: %v", l.header.Get("Content-Disposition"), err)
	}
	return disposition, params["filename"]
}

// everyByte is content that any careless text conversion would alter.
func everyByte(n int) []byte {
	out := make([]byte, n)
	for i := range out {
		out[i] = byte(i)
	}
	return out
}

func TestBuildWithAttachments(t *testing.T) {
	pdf := Attachment{Filename: "Facture n°48213 – décembre.pdf", ContentType: "application/pdf", Content: everyByte(1000)}
	csv := Attachment{Filename: "relevé.csv", ContentType: "text/csv; charset=windows-1252", Content: []byte("pay\xe9\n\r\n\n")}
	logo := Attachment{Filename: "logo.png", ContentType: "image/png", ContentID: "logo@acme", Content: everyByte(57)}

	for name, tc := range map[string]struct {
		text, html  bool
		attachments []Attachment
		want        []string
	}{
		"everything": {
			true, true,
			[]Attachment{pdf, logo, csv},
			[]string{
				"mixed/alternative/text/plain", "mixed/alternative/related/text/html",
				"mixed/alternative/related/image/png", "mixed/application/pdf", "mixed/text/csv",
			},
		},
		"text and file":  {true, false, []Attachment{pdf}, []string{"mixed/text/plain", "mixed/application/pdf"}},
		"html and file":  {false, true, []Attachment{pdf}, []string{"mixed/text/html", "mixed/application/pdf"}},
		"html and image": {false, true, []Attachment{logo}, []string{"related/text/html", "related/image/png"}},
	} {
		t.Run(name, func(t *testing.T) {
			msg := sample(t)
			if !tc.text {
				msg.Text = ""
			}
			if !tc.html {
				msg.HTML = ""
			}
			msg.Attachments = tc.attachments
			raw, err := Build(msg)
			if err != nil {
				t.Fatal(err)
			}
			got := leaves(t, raw)
			var paths []string
			byName := map[string]leaf{}
			for _, l := range got {
				paths = append(paths, l.path)
				if _, name := filename(t, l); name != "" {
					byName[name] = l
				}
			}
			if !slices.Equal(paths, tc.want) {
				t.Fatalf("parts = %q\nwant    %q", paths, tc.want)
			}
			for _, a := range tc.attachments {
				l, ok := byName[a.Filename]
				if !ok {
					t.Errorf("%q not received under its name", a.Filename)
					continue
				}
				if !bytes.Equal(l.body, a.Content) {
					t.Errorf("%q altered: %d bytes, sent %d", a.Filename, len(l.body), len(a.Content))
				}
				if l.header.Get("Content-Type") != a.ContentType {
					t.Errorf("%q: Content-Type = %q", a.Filename, l.header.Get("Content-Type"))
				}
				disposition, _ := filename(t, l)
				wantDisposition, wantID := "attachment", ""
				if a.ContentID != "" {
					wantDisposition, wantID = "inline", "<"+a.ContentID+">"
				}
				if disposition != wantDisposition || l.header.Get("Content-Id") != wantID {
					t.Errorf("%q: disposition %q, Content-ID %q", a.Filename, disposition, l.header.Get("Content-Id"))
				}
			}
			assertWireSafe(t, raw)
		})
	}
}

// assertWireSafe: 7-bit, CRLF only, lines within the SMTP limit.
func assertWireSafe(t *testing.T, raw []byte) {
	t.Helper()
	for _, line := range bytes.SplitAfter(raw, []byte("\n")) {
		if len(line) > 1000 {
			t.Fatalf("line of %d bytes", len(line))
		}
		body, ok := bytes.CutSuffix(line, []byte("\r\n"))
		if len(line) > 0 && !ok || bytes.ContainsAny(body, "\r\n") {
			t.Fatalf("bare line break in %q", line)
		}
		for _, b := range body {
			if b >= 0x80 {
				t.Fatalf("non-ASCII byte in %q", line)
			}
		}
	}
}

// Any name goes through unchanged, and none of them adds a header or a
// parameter, however hard it tries.
func TestFilenamesAreIntact(t *testing.T) {
	for _, name := range []string{
		"facture.pdf",
		"Reçu été – « spécial » n°1.pdf",
		"請求書.pdf",
		"🧾.pdf",
		`a"; filename="evil.exe`,
		`back\slash\".pdf`,
		"semi;colon=equal,comma.pdf",
		"=?utf-8?q?evil?=.pdf",
		"utf-8''%0d%0aBcc%3a.pdf",
		strings.Repeat("a b", 85),
		strings.Repeat("x", 255),
		strings.Repeat("é", 127),
	} {
		if err := CheckFilename(name); err != nil {
			t.Errorf("%q refused: %v", name, err)
			continue
		}
		msg := sample(t)
		msg.Attachments = []Attachment{{Filename: name, ContentType: "application/pdf", Content: []byte("x")}}
		raw, err := Build(msg)
		if err != nil {
			t.Errorf("%q: %v", name, err)
			continue
		}
		assertWireSafe(t, raw)
		parts := leaves(t, raw)
		last := parts[len(parts)-1]
		if disposition, got := filename(t, last); got != name || disposition != "attachment" {
			t.Errorf("%q received as %q (%s)", name, got, disposition)
		}
		if len(last.header) != 3 {
			t.Errorf("%q: headers = %v", name, last.header)
		}
	}
}

func TestAttachmentHeaderInjection(t *testing.T) {
	good := Attachment{Filename: "a.pdf", ContentType: "application/pdf", ContentID: "a", Content: []byte("x")}
	for name, edit := range map[string]func(*Attachment, string){
		"filename":     func(a *Attachment, s string) { a.Filename = s },
		"content type": func(a *Attachment, s string) { a.ContentType = s },
		"content id":   func(a *Attachment, s string) { a.ContentID = s },
	} {
		for _, value := range []string{
			"a\r\nBcc: evil@example.org", "a\nBcc: evil@example.org", "a\rb", "a\x00b", "a\u0085b",
			"text/plain\r\nBcc: evil@example.org", "text/plain; name=\"a\r\nBcc: evil@example.org\"",
		} {
			msg, a := sample(t), good
			edit(&a, value)
			msg.Attachments = []Attachment{a}
			// Build itself refuses: it does not rely on its caller's checks.
			if _, err := Build(msg); err == nil {
				t.Errorf("%s %q accepted", name, value)
			}
		}
	}
}

func TestCheckAttachmentFields(t *testing.T) {
	for _, ctype := range []string{"application/pdf", "text/csv; charset=windows-1252", "Image/PNG", `text/calendar; method="REQUEST"`} {
		if err := CheckContentType(ctype); err != nil {
			t.Errorf("content type %q refused: %v", ctype, err)
		}
	}
	for _, ctype := range []string{
		"", "pdf", "application/", "/pdf", "a b/c", "text/plain; charset", "image/*, text/html",
		"multipart/mixed", "message/rfc822", "text/" + strings.Repeat("x", 255),
	} {
		if err := CheckContentType(ctype); err == nil {
			t.Errorf("content type %q accepted", ctype)
		}
	}
	for _, name := range []string{"", "  ", strings.Repeat("x", 256), strings.Repeat("é", 128), "a\xff.pdf", "tab\t.pdf"} {
		if err := CheckFilename(name); err == nil {
			t.Errorf("filename %q accepted", name)
		}
	}
	for _, id := range []string{"<logo>", "lo go", "logo>", "é", "a%20b", strings.Repeat("x", 129)} {
		if err := CheckContentID(id); err == nil {
			t.Errorf("content id %q accepted", id)
		}
	}
}

func TestInlineImageNeedsHTML(t *testing.T) {
	msg := sample(t)
	msg.HTML = ""
	msg.Attachments = []Attachment{{Filename: "a.png", ContentType: "image/png", ContentID: "a", Content: []byte("x")}}
	if _, err := Build(msg); err == nil {
		t.Error("an inline image was built into a text-only message")
	}
}
