// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package render

import (
	"encoding/base64"
	"io"
	"mime/quotedprintable"
	"slices"

	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

// part is a node of the MIME tree: either a body or a list of parts.
//
// The tree is written with the textproto layer of go-message rather than with
// its Writer, which refuses any charset but UTF-8. An attachment is opaque
// bytes: a CSV in windows-1252 is sent as it is.
type part struct {
	header   message.Header
	body     []byte
	children []part
	boundary string // of a multipart
}

// textPart is a text body. Text is quoted-printable, never base64: filters
// and people reading the source can make sense of it.
func textPart(ctype, body string) part {
	var h message.Header
	h.Set("Content-Transfer-Encoding", "quoted-printable")
	h.SetContentType(ctype, map[string]string{"charset": "utf-8"})
	return part{header: h, body: []byte(body)}
}

// group puts parts under a multipart type.
func group(ctype string, params map[string]string, children ...part) part {
	// A random boundary, long enough never to appear in a body.
	boundary := textproto.NewMultipartWriter(io.Discard).Boundary()
	all := map[string]string{"boundary": boundary}
	for k, v := range params {
		all[k] = v
	}
	var h message.Header
	h.SetContentType(ctype, all)
	for i := range children {
		if !children[i].isMultipart() && !children[i].header.Has("Content-Disposition") {
			children[i].header.Set("Content-Disposition", "inline")
		}
	}
	return part{header: h, children: children, boundary: boundary}
}

func (p part) isMultipart() bool { return p.boundary != "" }

// write writes the content of the part, without its header.
func (p part) write(w io.Writer) error {
	if !p.isMultipart() {
		if p.header.Get("Content-Transfer-Encoding") == "base64" {
			return writeBase64(w, p.body)
		}
		qp := quotedprintable.NewWriter(w)
		if _, err := qp.Write(p.body); err != nil {
			return err
		}
		return qp.Close()
	}
	mw := textproto.NewMultipartWriter(w)
	if err := mw.SetBoundary(p.boundary); err != nil {
		return err
	}
	for _, child := range p.children {
		cw, err := mw.CreatePart(child.header.Header)
		if err != nil {
			return err
		}
		if err := child.write(cw); err != nil {
			return err
		}
	}
	return mw.Close()
}

// size estimates the encoded size, to allocate the output once.
func (p part) size() int {
	n := 1024 + len(p.body)
	if p.header.Get("Content-Transfer-Encoding") == "base64" {
		n = 1024 + len(p.body)/base64LineBytes*(base64LineChars+2)
	}
	for _, child := range p.children {
		n += child.size()
	}
	return n
}

const (
	base64LineChars = 76 // the longest line RFC 2045 §6.8 allows
	base64LineBytes = base64LineChars / 4 * 3
)

func writeBase64(w io.Writer, body []byte) error {
	line := make([]byte, base64LineChars+2)
	for chunk := range slices.Chunk(body, base64LineBytes) {
		n := base64.StdEncoding.EncodedLen(len(chunk))
		base64.StdEncoding.Encode(line, chunk)
		line[n], line[n+1] = '\r', '\n'
		if _, err := w.Write(line[:n+2]); err != nil {
			return err
		}
	}
	return nil
}
