// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"strings"
	"testing"

	"github.com/riverqueue/river"

	"github.com/SeeMyPing/postier/internal/accept"
	"github.com/SeeMyPing/postier/internal/domain"
	"github.com/SeeMyPing/postier/internal/httpapi"
	"github.com/SeeMyPing/postier/internal/httpapi/gen"
	"github.com/SeeMyPing/postier/internal/kumo"
	"github.com/SeeMyPing/postier/internal/suppression"
)

// TestAttachmentReachesTheMTA follows a file of the largest size allowed from
// the API request to what dispatch injects, through the database.
func TestAttachmentReachesTheMTA(t *testing.T) {
	e := newEnv(t)
	srv := httptest.NewServer(httpapi.New(accept.NewAuthenticator(e.app), e.service(), suppression.NewService(e.app), e.app, quiet).Handler())
	defer srv.Close()
	key := e.issueKey(t, accept.ScopeSend)

	file := make([]byte, accept.DefaultLimits().MaxAttachmentBytes)
	_, _ = rand.Read(file) // incompressible: the worst case for the database
	const name = "Facture n°48213 – décembre.pdf"
	body, err := json.Marshal(map[string]any{
		"from": "Acme <no-reply@acme.test>", "to": []string{"alice@example.org"},
		"subject": "Votre facture", "text": "Ci-joint.",
		"attachments": []map[string]string{{
			"filename": name, "content_type": "application/pdf", "content": base64.StdEncoding.EncodeToString(file),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var sent gen.SendEmailResponse
	if resp := call(t, srv, http.MethodPost, "/v1/emails", key, string(body), &sent); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("status %d", resp.StatusCode)
	}

	k := &fakeKumo{}
	if err := e.worker(t, k).Work(context.Background(), job(sent.Messages[0].Id, 1, 0)); err != nil {
		t.Fatal(err)
	}
	if k.count() != 1 {
		t.Fatalf("%d injections", k.count())
	}
	msg, err := mail.ReadMessage(bytes.NewReader(k.calls[0].Content))
	if err != nil {
		t.Fatal(err)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	if _, err := mr.NextPart(); err != nil { // the text
		t.Fatal(err)
	}
	part, err := mr.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if part.FileName() != name {
		t.Errorf("filename = %q", part.FileName())
	}
	got, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
	if err != nil || !bytes.Equal(got, file) {
		t.Errorf("file altered: %d bytes, sent %d, %v", len(got), len(file), err)
	}
}

// TestMessageTooLargeOnceEncoded: every part is within its own limit, but
// the message they make is above what Postier sends. Nothing is stored.
func TestMessageTooLargeOnceEncoded(t *testing.T) {
	e := newEnv(t)
	req := validRequest("alice@example.org")
	req.Text = strings.Repeat("é", 2<<20) // 4 MiB, 12 once quoted-printable
	req.Attachments = []accept.Attachment{{
		Filename: "a.bin", ContentType: "application/octet-stream", Content: make([]byte, 14<<20),
	}}
	_, _, err := e.service().Send(context.Background(), e.principal, req, apiOpts("key-1"))
	if codeOf(err) != domain.CodePayloadTooLarge {
		t.Fatalf("err = %v", err)
	}
	for _, table := range []string{"messages", "message_contents", "idempotency_keys", "river_job"} {
		if n := e.count(t, "SELECT count(*) FROM "+table); n != 0 {
			t.Errorf("%d rows in %s after a refusal", n, table)
		}
	}
}

// TestLargeMessagesAreInjectedFewAtATime: a large file sent to many
// recipients must not fill the memory of dispatch, nor hold up small
// messages.
func TestLargeMessagesAreInjectedFewAtATime(t *testing.T) {
	const slots = 4
	e := newEnv(t)
	ctx := context.Background()
	req := validRequest("r1@example.org", "r2@example.org", "r3@example.org", "r4@example.org", "r5@example.org")
	req.Attachments = []accept.Attachment{{
		Filename: "a.bin", ContentType: "application/octet-stream", Content: make([]byte, 2<<20),
	}}
	res, _, err := e.service().Send(ctx, e.principal, req, apiOpts(""))
	if err != nil {
		t.Fatal(err)
	}

	// Four injections that do not end until told to.
	k := &blockingKumo{started: make(chan struct{}), release: make(chan struct{})}
	w := e.worker(t, k)
	done := make(chan error)
	for _, m := range res.Messages[:slots] {
		go func() { done <- w.Work(ctx, job(m.ID, 1, 0)) }()
	}
	for range slots {
		<-k.started
	}

	// The fifth goes back to the queue, without failing.
	last := res.Messages[slots].ID
	var snooze *river.JobSnoozeError
	if err := w.Work(ctx, job(last, 1, 0)); !errors.As(err, &snooze) {
		t.Fatalf("fifth large message: err = %v, want a snooze", err)
	}
	// A small one goes through.
	small := e.sendOne(t, "small@example.org")
	go func() { done <- w.Work(ctx, job(small, 1, 0)) }()
	<-k.started

	close(k.release)
	for range slots + 1 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	// The slots are free again.
	go func() { <-k.started }()
	if err := w.Work(ctx, job(last, 1, 0)); err != nil {
		t.Errorf("fifth large message, once the others are gone: %v", err)
	}
}

// blockingKumo holds every injection until release is closed.
type blockingKumo struct{ started, release chan struct{} }

func (b *blockingKumo) Inject(context.Context, kumo.Injection) error {
	b.started <- struct{}{}
	<-b.release
	return nil
}
