// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package render

import (
	"errors"
	"fmt"
	"mime"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/emersion/go-message"
)

// Attachment is a file sent with a message.
type Attachment struct {
	Filename    string
	ContentType string // media type, with optional parameters
	// ContentID, when set, makes it an inline image: the HTML body shows it
	// with <img src="cid:ContentID">.
	ContentID string
	Content   []byte
}

const (
	maxFilenameBytes    = 255
	maxContentTypeBytes = 255
)

// reContentID keeps to characters that mean the same thing in a header and,
// without escaping, in a cid: URL.
var reContentID = regexp.MustCompile(`^[A-Za-z0-9._+@-]{1,128}$`)

// CheckFilename validates the name of an attachment. Any script is welcome;
// control characters are not, line breaks first: they are how a value turns
// into an extra header.
func CheckFilename(name string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return errors.New("a filename is required")
	case len(name) > maxFilenameBytes:
		return fmt.Errorf("longer than %d bytes", maxFilenameBytes)
	case !utf8.ValidString(name):
		return errors.New("must be valid UTF-8")
	case strings.ContainsFunc(name, unicode.IsControl):
		return errors.New("must not contain control characters")
	}
	return nil
}

// CheckContentType validates the media type of an attachment.
func CheckContentType(ctype string) error {
	_, err := formatContentType(ctype)
	return err
}

func formatContentType(ctype string) (string, error) {
	switch {
	case ctype == "":
		return "", errors.New("a content type is required, for example application/pdf")
	case len(ctype) > maxContentTypeBytes:
		return "", fmt.Errorf("longer than %d bytes", maxContentTypeBytes)
	case !utf8.ValidString(ctype) || strings.ContainsFunc(ctype, unicode.IsControl):
		return "", errors.New("must not contain control characters")
	}
	mediaType, params, err := mime.ParseMediaType(ctype)
	if err != nil || !strings.Contains(mediaType, "/") {
		return "", errors.New("must be a media type, for example application/pdf")
	}
	if strings.HasPrefix(mediaType, "multipart/") || strings.HasPrefix(mediaType, "message/") {
		// RFC 2045 §6.4 forbids base64 on these two, and Postier sends
		// nothing else: a relay may break them.
		return "", fmt.Errorf("%s cannot be attached: use application/octet-stream", mediaType)
	}
	// Written again from its parsed form, never copied from the request.
	formatted := mime.FormatMediaType(mediaType, params)
	if formatted == "" {
		return "", errors.New("must be a media type, for example application/pdf")
	}
	return formatted, nil
}

// CheckContentID validates the identifier of an inline image.
func CheckContentID(id string) error {
	if !reContentID.MatchString(id) {
		return errors.New("1 to 128 characters among letters, digits, '.', '_', '+', '@' and '-', without the angle brackets")
	}
	return nil
}

// attachmentPart renders one attachment. The checks are made again here, so
// that no caller can write an unchecked value into a header.
func attachmentPart(a Attachment) (part, error) {
	if err := CheckFilename(a.Filename); err != nil {
		return part{}, fmt.Errorf("render: attachment filename: %w", err)
	}
	ctype, err := formatContentType(a.ContentType)
	if err != nil {
		return part{}, fmt.Errorf("render: attachment content type: %w", err)
	}
	disposition := "attachment"
	var h message.Header
	if a.ContentID != "" {
		if err := CheckContentID(a.ContentID); err != nil {
			return part{}, fmt.Errorf("render: attachment content id: %w", err)
		}
		disposition = "inline"
		h.Set("Content-Id", "<"+a.ContentID+">")
	}
	// The mime package writes an accented name in the RFC 2231 form
	// (filename*=utf-8''…). SetContentDisposition would put an encoded-word
	// between quotes, which RFC 2047 §5 forbids and strict readers display raw.
	h.Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": a.Filename}))
	h.Set("Content-Transfer-Encoding", "base64")
	h.Set("Content-Type", ctype)
	return part{header: h, body: a.Content}, nil
}
