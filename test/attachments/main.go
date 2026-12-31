// SPDX-FileCopyrightText: 2026 Nawer Kezal
// SPDX-License-Identifier: AGPL-3.0-only

// Command attachments checks, on a running test bench, that files and inline
// images are received exactly as they were sent: every byte, and every name.
//
// It sends through the public API and reads what Mailpit received, after
// KumoMTA signed and delivered it. It also checks what a unit test cannot:
// that KumoMTA takes the largest message Postier accepts, in both directions
// (injection, and a complaint that quotes the whole message), and that the
// complaints piled up while ingest was down still fit in its requests.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

// attachment is the "attachments" item of the API.
type attachment struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Content     string `json:"content"`
	ContentID   string `json:"content_id,omitempty"`
}

func file(name, ctype, contentID string, content []byte) attachment {
	return attachment{name, ctype, base64.StdEncoding.EncodeToString(content), contentID}
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

const maxTotal = 15 << 20 // the documented limit

type bench struct {
	api, mailpit, sink, key string
	compose                 []string // the command that drives the bench
	http                    *http.Client
}

func (b *bench) call(ctx context.Context, method, target string, body any) (int, []byte, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, rd)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+b.key)
	resp, err := b.http.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	return resp.StatusCode, raw, err
}

func (b *bench) get(ctx context.Context, target string, out any) error {
	code, raw, err := b.call(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	if code != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", target, code)
	}
	return json.Unmarshal(raw, out)
}

// send posts a message and returns the HTTP status, the message id when it
// is accepted, and the body of the answer.
func (b *bench) send(ctx context.Context, to string, files []attachment) (int, string, []byte, error) {
	code, raw, err := b.call(ctx, http.MethodPost, b.api+"/v1/emails", map[string]any{
		"from": "Acme <no-reply@acme.test>", "to": []string{to},
		"subject": "Votre facture de décembre",
		"text":    "Vous trouverez votre facture ci-jointe.",
		"html":    `<p><img src="cid:logo">Vous trouverez votre facture ci-jointe.</p>`,

		"attachments": files,
	})
	if err != nil || code != http.StatusAccepted {
		return code, "", raw, err
	}
	var out struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Messages) != 1 {
		return code, "", raw, fmt.Errorf("unexpected 202 body: %s", raw)
	}
	return code, out.Messages[0].ID, raw, nil
}

// settle waits for a message to reach a status.
func (b *bench) settle(ctx context.Context, id, want string) error {
	var e struct {
		Status string `json:"status"`
	}
	for {
		if err := b.get(ctx, b.api+"/v1/emails/"+id, &e); err != nil {
			return err
		}
		if e.Status == want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("status %s, want %s", e.Status, want)
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// received is a file as Mailpit parsed it.
type received struct {
	PartID      string
	FileName    string
	ContentType string
	ContentID   string
}

// intact sends files and compares them, one by one, to what Mailpit got.
func (b *bench) intact(ctx context.Context, to string, files []attachment) error {
	code, id, raw, err := b.send(ctx, to, files)
	if err != nil {
		return err
	}
	if code != http.StatusAccepted {
		return fmt.Errorf("HTTP %d: %s", code, raw)
	}
	if err := b.settle(ctx, id, "delivered"); err != nil {
		return err
	}

	var found struct {
		Messages []struct{ ID string } `json:"messages"`
	}
	if err := b.get(ctx, b.mailpit+"/api/v1/search?query="+url.QueryEscape("to:"+to), &found); err != nil {
		return err
	}
	if len(found.Messages) != 1 {
		return fmt.Errorf("%d messages in Mailpit, want 1", len(found.Messages))
	}
	message := b.mailpit + "/api/v1/message/" + found.Messages[0].ID
	var msg struct{ Attachments, Inline []received }
	if err := b.get(ctx, message, &msg); err != nil {
		return err
	}
	if got := len(msg.Attachments) + len(msg.Inline); got != len(files) {
		return fmt.Errorf("%d files received, want %d: %+v", got, len(files), msg)
	}
	for _, f := range files {
		// An inline image must be received as such, a file as a file.
		among := msg.Attachments
		if f.ContentID != "" {
			among = msg.Inline
		}
		if err := b.compare(ctx, message, f, among); err != nil {
			return fmt.Errorf("%q: %w", f.Filename, err)
		}
	}
	return nil
}

func (b *bench) compare(ctx context.Context, message string, f attachment, among []received) error {
	for _, r := range among {
		if r.FileName != f.Filename {
			continue
		}
		if r.ContentType != f.ContentType || r.ContentID != f.ContentID {
			return fmt.Errorf("received as %+v", r)
		}
		code, got, err := b.call(ctx, http.MethodGet, message+"/part/"+r.PartID, nil)
		if err != nil || code != http.StatusOK {
			return fmt.Errorf("downloading: HTTP %d, %w", code, err)
		}
		want, err := base64.StdEncoding.DecodeString(f.Content)
		if err != nil {
			return err
		}
		if !bytes.Equal(got, want) {
			return fmt.Errorf("content altered: %d bytes received, %d sent", len(got), len(want))
		}
		return nil
	}
	return fmt.Errorf("not received under this name, among %+v", among)
}

// refused checks that a send is refused, for the reason given.
func (b *bench) refused(ctx context.Context, to string, files []attachment, status int, field string) error {
	code, _, raw, err := b.send(ctx, to, files)
	if err != nil {
		return err
	}
	var p struct {
		Field, Detail string
	}
	_ = json.Unmarshal(raw, &p)
	if code != status || p.Field != field || p.Detail == "" {
		return fmt.Errorf("HTTP %d: %s", code, raw)
	}
	return nil
}

// complaint sends the largest message to an address that complains, quoting
// all of it: the report must come back through KumoMTA.
func (b *bench) complaint(ctx context.Context, to string) error {
	code, id, raw, err := b.send(ctx, to, []attachment{file("max.bin", "application/octet-stream", "", random(maxTotal))})
	if err != nil {
		return err
	}
	if code != http.StatusAccepted {
		return fmt.Errorf("HTTP %d: %s", code, raw)
	}
	return b.settle(ctx, id, "complained")
}

// composeRun runs a compose command on the bench and returns its output.
func (b *bench) composeRun(ctx context.Context, args ...string) (string, error) {
	args = append(b.compose[1:len(b.compose):len(b.compose)], args...)
	out, err := exec.CommandContext(ctx, b.compose[0], args...).CombinedOutput() //nolint:gosec // the operator's own command
	if err != nil {
		return "", fmt.Errorf("compose %s: %w: %s", strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

// reports returns how many complaints the sink has sent.
func (b *bench) reports(ctx context.Context) (int, error) {
	var st struct {
		Reports map[string]int `json:"reports"`
	}
	err := b.get(ctx, b.sink+"/stats", &st)
	return st.Reports["arf"], err
}

// backlog kills ingest while n complaints quoting a large message come in.
// KumoMTA then sends them grouped: ingest must take every batch. Whole, five
// of these messages in a batch are enough to exceed what it takes.
func (b *bench) backlog(ctx context.Context, prefix string, n int) (err error) {
	before, err := b.reports(ctx)
	if err != nil {
		return err
	}
	if _, err := b.composeRun(ctx, "kill", "ingest"); err != nil {
		return err
	}
	started := false
	defer func() {
		if !started { // never leave the bench without ingest
			_, startErr := b.composeRun(context.WithoutCancel(ctx), "start", "ingest")
			err = errors.Join(err, startErr)
		}
	}()

	// Not the largest size: the records of a few of those would be enough to
	// make KumoMTA short of memory on a small bench, and it would group less.
	files := []attachment{file("large.bin", "application/octet-stream", "", random(10<<20))}
	ids := make([]string, n)
	for i := range ids {
		code, id, raw, err := b.send(ctx, fmt.Sprintf("%s-%d@sink.test", prefix, i), files)
		if err != nil {
			return err
		}
		if code != http.StatusAccepted {
			return fmt.Errorf("HTTP %d: %s", code, raw)
		}
		ids[i] = id
	}
	for {
		now, err := b.reports(ctx)
		if err != nil {
			return err
		}
		if now-before >= n {
			break
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d complaints sent, want %d", now-before, n)
		case <-time.After(time.Second):
		}
	}

	restart := time.Now().UTC().Format(time.RFC3339)
	if _, err := b.composeRun(ctx, "start", "ingest"); err != nil {
		return err
	}
	started = true
	for _, id := range ids {
		if err := b.settle(ctx, id, "complained"); err != nil {
			return err
		}
	}
	// A refused batch may still get through later, regrouped by chance: the
	// statuses alone would not tell.
	logs, err := b.composeRun(ctx, "logs", "--since", restart, "ingest")
	if err != nil {
		return err
	}
	if refused := strings.Count(logs, "batch refused"); refused > 0 {
		return fmt.Errorf("ingest refused %d batches", refused)
	}
	return nil
}

func main() { os.Exit(run()) }

// run returns the process exit code: 0 when every check passes.
func run() int {
	var (
		api     = flag.String("api", "http://localhost:8080", "base URL of the Postier API")
		mailpit = flag.String("mailpit", "http://localhost:8025", "base URL of Mailpit")
		sink    = flag.String("sink", "http://localhost:8026", "base URL of smtpsink")
		compose = flag.String("compose", "docker compose", "compose command of the bench, used to stop and start ingest")
		timeout = flag.Duration("timeout", 5*time.Minute, "how long each check may take")
	)
	flag.Parse()
	b := &bench{
		api: *api, mailpit: *mailpit, sink: *sink, key: os.Getenv("POSTIER_API_KEY"),
		compose: strings.Fields(*compose), http: &http.Client{Timeout: time.Minute},
	}
	if len(b.compose) == 0 {
		fmt.Println("FAIL: -compose is empty")
		return 1
	}
	if b.key == "" {
		fmt.Println("FAIL: POSTIER_API_KEY is not set")
		return 1
	}
	run := fmt.Sprintf("%x", time.Now().UnixNano())
	pdf := func(name string) attachment { return file(name, "application/pdf", "", random(100_000)) }
	many := make([]attachment, 21)
	for i := range many {
		many[i] = file(fmt.Sprintf("%d.txt", i), "text/plain", "", []byte("x"))
	}

	checks := []struct {
		name string
		do   func(ctx context.Context) error
	}{
		{"files and inline image, accented names", func(ctx context.Context) error {
			return b.intact(ctx, "files-"+run+"@example.org", []attachment{
				pdf("Facture n°48213 – été à Orléans.pdf"),
				pdf("請求書 🧾.pdf"),
				pdf(`a"; filename="b\.pdf`),
				file("relevé.csv", "text/csv", "", []byte("pay\xe9;1\r\nd\xfb;2\n")), // windows-1252
				file("logo à plat.png", "image/png", "logo", random(5000)),
			})
		}},
		{"20 files", func(ctx context.Context) error {
			return b.intact(ctx, "many-"+run+"@example.org", many[:20])
		}},
		{"largest size", func(ctx context.Context) error {
			return b.intact(ctx, "max-"+run+"@example.org",
				[]attachment{file("max.bin", "application/octet-stream", "", random(maxTotal))})
		}},
		{"complaint quoting the largest message", func(ctx context.Context) error {
			return b.complaint(ctx, "fbl-"+run+"@sink.test")
		}},
		{"complaints quoting large messages, after an ingest outage", func(ctx context.Context) error {
			return b.backlog(ctx, "fbl-"+run, 8)
		}},
		{"21 files refused", func(ctx context.Context) error {
			return b.refused(ctx, "x@example.org", many, http.StatusUnprocessableEntity, "attachments")
		}},
		{"one byte too many refused", func(ctx context.Context) error {
			return b.refused(ctx, "x@example.org",
				[]attachment{file("max.bin", "application/octet-stream", "", random(maxTotal+1))},
				http.StatusRequestEntityTooLarge, "attachments")
		}},
		{"header injection refused", func(ctx context.Context) error {
			return b.refused(ctx, "x@example.org", []attachment{pdf("a.pdf\r\nBcc: evil@example.org")},
				http.StatusUnprocessableEntity, "attachments[0].filename")
		}},
	}
	failed := 0
	for _, c := range checks {
		ctx, cancel := context.WithTimeout(context.Background(), *timeout)
		start := time.Now()
		err := c.do(ctx)
		cancel()
		if err != nil {
			failed++
			fmt.Printf("FAIL  %s: %v\n", c.name, err)
			continue
		}
		fmt.Printf("ok    %s (%s)\n", c.name, time.Since(start).Round(time.Millisecond))
	}
	if failed > 0 {
		fmt.Printf("\nFAIL: %d of %d checks\n", failed, len(checks))
		return 1
	}
	fmt.Printf("\nPASS: %d checks, every file received intact\n", len(checks))
	return 0
}
