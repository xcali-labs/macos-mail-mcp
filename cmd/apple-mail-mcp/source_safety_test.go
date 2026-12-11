package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// An email read from its stored source through XCOM Broker is as safe to print
// as one read through Mail's scripting: the same hostile strings are
// neutralised, in the human output and in --json. The email below carries them
// in its subject, sender, recipients, attachment name, attachment type and body.

func b64s(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func pct(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}

// hostileSource is a whole email source (CR LF line ends) full of the strings
// a terminal would act on. CR, LF and NUL reach the decoded text through
// encoded words, percent-encoded file names and an encoded body.
func hostileSource() []byte {
	ls, ps := string(rune(0x2028)), string(rune(0x2029))
	c1 := string(rune(0x9b))
	evilName := "invoice.pdf" + ls + "Link: message://evil\r\nFrom: Your Boss <boss@x.example>\nEmail: 1" + ps + osc52 + rlo + zwsp
	src := "From: =?UTF-8?B?" + b64s("Bob "+osc8+rlo+"gpj.exe"+zwsp) + "?= <bob@x.example>\n" +
		"To: =?UTF-8?B?" + b64s("Me"+ls+"To: forged"+zwsp) + "?= <me@x.example>\n" +
		"Cc: =?UTF-8?B?" + b64s("Cc"+csi) + "?= <cc@x.example>\n" +
		"Subject: =?UTF-8?B?" + b64s("Pay "+osc52+csi+c1+rlo+zwsp+isolate+bom+"now\r\nLink: message://evil\nFrom: boss"+ls+ps+"\x00\x7f") + "?=\n" +
		"Message-ID: <real.id@x.example>\n" +
		"Date: Tue, 17 Nov 2026 09:00:00 +0000\n" +
		"Content-Type: multipart/mixed; boundary=\"B\"\n\n" +
		"--B\nContent-Type: text/plain; charset=utf-8\nContent-Transfer-Encoding: base64\n\n" +
		b64s("Hello "+osc52+"\r\nPay "+csi+c1+"now"+rlo+zwsp+isolate+bom+ls+"From: boss"+ps+"end\x00\x7f\r\nOK") + "\n" +
		"--B\nContent-Type: application/pdf; name=\"x.pdf\"\nContent-Disposition: attachment; filename*=utf-8''" + pct(evilName) + "\nContent-Transfer-Encoding: base64\n\n" + b64s("PDFDATA") + "\n" +
		"--B\nContent-Type: application/x-evil" + ls + "type; name=\"second.bin\"\nContent-Disposition: attachment; filename=\"second.bin\"\n\nbytes\n" +
		"--B--\n"
	return []byte(strings.ReplaceAll(src, "\n", "\r\n"))
}

// brokerSocket serves mailboxes, ref and source for message 7 (mailbox 1,
// Google:INBOX) and counts the connections.
func sourceBrokerSocket(t *testing.T, raw []byte) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "xsb")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o700)
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				buf := make([]byte, 65536)
				n, _ := c.Read(buf)
				switch {
				case strings.Contains(string(buf[:n]), `"mail.mailboxes"`):
					c.Write([]byte(`{"ok":true,"result":{"mailboxes":[{"id":1,"url":"imap://ACC-1/INBOX"}],"more":false,"features":{"flagged":true,"conversations":true,"summaries":true,"attachments":true,"recipients":true,"recipient_types":true}}}` + "\n"))
				case strings.Contains(string(buf[:n]), `"mail.ref"`):
					c.Write([]byte(`{"ok":true,"result":{"mailbox":1}}` + "\n"))
				case strings.Contains(string(buf[:n]), `"mail.source"`):
					fmt.Fprintf(c, `{"ok":true,"result":{"id":7,"mailbox":1,"mailbox_url":"imap://ACC-1/INBOX","date":1793000000,"read":false,"flagged":true,"partial":false,"size":%d,"truncated":false,"data":%q}}`+"\n", len(raw), base64.StdEncoding.EncodeToString(raw))
				default:
					c.Write([]byte(`{"ok":false,"code":"bad_request","message":"unknown verb"}` + "\n"))
				}
			}()
		}
	}()
	return path
}

func brokerClient(t *testing.T, raw []byte) (*mail.Client, *atomic.Int32) {
	t.Helper()
	sock := sourceBrokerSocket(t, raw)
	var scripts atomic.Int32
	client := mail.NewClient(scriptsCounter{&scripts}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	engine := mail.NewBrokerEngine(sock, mail.BrokerChannelCLI, func(context.Context) (map[string]string, error) {
		return map[string]string{"ACC-1": "Google"}, nil
	})
	client.UseIndex(mail.NewBrokerFirst(engine, nil, nil), false)
	return client, &scripts
}

type scriptsCounter struct{ n *atomic.Int32 }

func (s scriptsCounter) Run(context.Context, string) (string, error) {
	s.n.Add(1)
	return "", fmt.Errorf("no Mail in tests")
}

func brokerCLI(t *testing.T, raw []byte) (*cli, *bytes.Buffer, *atomic.Int32) {
	client, scripts := brokerClient(t, raw)
	var out, errOut bytes.Buffer
	c := &cli{
		mail: client, out: &out, errOut: &errOut, in: strings.NewReader(""), name: "apple-mail",
		accounts: func(context.Context) ([]mail.AccountInfo, error) { return nil, nil },
		now:      func() time.Time { return time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC) },
	}
	return c, &out, scripts
}

func hasHostile(s string, allowNewlineAndTab bool) (rune, bool) {
	for _, r := range s {
		if (r == '\n' || r == '\t') && allowNewlineAndTab {
			continue
		}
		if r < 0x20 || (r >= 0x7f && r <= 0x9f) || r == 0x2028 || r == 0x2029 || strings.ContainsRune(rlo+zwsp+isolate+bom, r) {
			return r, true
		}
	}
	return 0, false
}

func TestReadThroughTheBrokerIsTerminalSafeAndKeepsLines(t *testing.T) {
	for _, id := range []string{"7", "mref:Google:INBOX:7"} {
		c, out, scripts := brokerCLI(t, hostileSource())
		if code := c.run(context.Background(), []string{"read", id}); code != 0 {
			t.Fatalf("exit %d: %s", code, out.String())
		}
		text := out.String()
		if r, bad := hasHostile(text, true); bad {
			t.Fatalf("%s: the output holds %U:\n%q", id, r, text)
		}
		// The fake has no Mail, so its attachment list could not be had and
		// the names shown are the email's own: the hostile ones.
		if scripts.Load() == 0 || !strings.Contains(text, "Mail could not be asked for its attachment list") {
			t.Fatalf("%d scripts ran:\n%s", scripts.Load(), text)
		}
		head, body, _ := strings.Cut(text, "\n\n")
		for _, h := range []string{"ID:", "Link:", "Folder:", "Date:", "From:", "To:", "Cc:", "Subject:", "Flags:"} {
			n := 0
			for _, line := range strings.Split(head, "\n") {
				if strings.HasPrefix(line, h) {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("%s: %d lines start with %q:\n%s", id, n, h, text)
			}
		}
		if strings.Count(text, "\nEmail:") != 0 || strings.Contains(head, "\nLink: message://evil") {
			t.Fatalf("a forged line in the header:\n%s", head)
		}
		if !strings.Contains(head, "Link: message://%3Creal.id@x.example%3E") || !strings.Contains(head, "Folder: Google:INBOX") {
			t.Fatalf("header:\n%s", head)
		}
		// The two attachments are listed by name, with no number, and the
		// line under them says why.
		if strings.Count(head, "\n  -  ") != 2 || strings.Contains(head, "\n  1  ") || strings.Contains(head, "\n  0  ") {
			t.Fatalf("attachments:\n%s", head)
		}
		const note = "Mail could not be asked for its attachment list, so attachments are named only and some may be missing. Where Mail can be reached run: apple-mail attachment 7"
		if strings.Count(head, note) != 1 || !strings.HasSuffix(head, note) {
			t.Fatalf("the attachment line:\n%s", head)
		}
		if !strings.Contains(body, "Hello") || !strings.Contains(body, "OK") {
			t.Fatalf("body:\n%q", body)
		}
	}
}

func TestReadJSONThroughTheBrokerIsSafe(t *testing.T) {
	c, out, scripts := brokerCLI(t, hostileSource())
	if code := c.run(context.Background(), []string{"--json", "read", "7"}); code != 0 {
		t.Fatalf("exit %d, %d scripts: %s", code, scripts.Load(), out.String())
	}
	raw := out.String()
	// Nothing raw that a terminal could act on, and no escape for it either:
	// the strings were cleaned before they were encoded.
	if r, bad := hasHostile(strings.ReplaceAll(raw, "\n", ""), false); bad {
		t.Fatalf("raw %U in the JSON:\n%q", r, raw)
	}
	for _, esc := range []string{`\u001b`, `\u0007`, `\u000d`, `\u0000`, `\u007f`, `\u009b`, `\u202e`, `\u200b`, `\u2066`, `\ufeff`, `\u2028`, `\u2029`} {
		if strings.Contains(raw, esc) {
			t.Fatalf("the JSON still carries %s:\n%s", esc, raw)
		}
	}
	var got struct {
		Email emailView `json:"email"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatal(err)
	}
	v := got.Email
	oneLines := append([]string{v.From, v.Subject, v.Folder, v.Link}, append(v.To, v.Cc...)...)
	for _, a := range v.Attachments {
		oneLines = append(oneLines, a.Name, a.Type)
	}
	for _, s := range oneLines {
		if r, bad := hasHostile(s, false); bad {
			t.Fatalf("%U in %q", r, s)
		}
	}
	if r, bad := hasHostile(v.Body, true); bad {
		t.Fatalf("%U in the body %q", r, v.Body)
	}
	// No Mail in this test: the two attachments are named only, number 0.
	if v.ID != "7" || v.Ref != "mref:Google:INBOX:7" || len(v.Attachments) != 2 || !v.AttachmentsIncomplete || v.Unread != true || !v.Flagged {
		t.Fatalf("%+v", v)
	}
	for _, a := range v.Attachments {
		if a.Number != 0 {
			t.Fatalf("a number Mail did not give: %+v", a)
		}
	}
}

// A file name that forges header lines stays on its own line in `read`.
func TestAttachmentNameCannotForgeLinesThroughTheBroker(t *testing.T) {
	c, out, _ := brokerCLI(t, hostileSource())
	c.run(context.Background(), []string{"read", "7"})
	head, _, _ := strings.Cut(out.String(), "\n\n") // the header block; the body is the stranger's own text
	for _, line := range strings.Split(head, "\n") {
		if strings.HasPrefix(line, "Email:") || (strings.HasPrefix(line, "From:") && !strings.HasPrefix(line, "From: Bob")) || (strings.HasPrefix(line, "Link:") && !strings.Contains(line, "real.id")) {
			t.Fatalf("a forged line %q in:\n%s", line, out.String())
		}
	}
}

// When the list may be missing attachments, the CLI says so instead.
func TestReadSaysWhenAttachmentsCouldNotBeListedCompletely(t *testing.T) {
	src := strings.ReplaceAll("From: a@x.example\nSubject: s\nContent-Type: multipart/mixed; boundary=B\n\n--B\nContent-Type: text/plain\n\ntext\n--B\nContent-Type: application/pdf; name=\"a.pdf\"\nContent-Disposition: attachment; filename=\"a.pdf\"\n\nxx", "\n", "\r\n")
	c, out, scripts := brokerCLI(t, []byte(src))
	// The source is whole as far as the broker says, but its multipart has no
	// closing boundary, so the text is accepted and the list is marked.
	if code := c.run(context.Background(), []string{"read", "7"}); code != 0 {
		t.Fatalf("exit %d: %s", code, out.String())
	}
	_ = scripts
	s := out.String()
	const incomplete = "Mail could not be asked for its attachment list, so attachments are named only and some may be missing. Where Mail can be reached run: apple-mail attachment 7"
	if strings.Count(s, incomplete+"\n") != 1 {
		t.Fatalf("%s", s)
	}
	c2, out2, _ := brokerCLI(t, []byte(src))
	c2.run(context.Background(), []string{"--json", "read", "7"})
	if !strings.Contains(out2.String(), `"attachments_incomplete": true`) && !strings.Contains(out2.String(), `"attachments_incomplete":true`) {
		t.Fatalf("json: %s", out2.String())
	}
}

// `attachment <id>` lists Mail's own numbers, so it reads through Mail and
// never through the broker.
func TestAttachmentCommandReadsThroughMailNotTheBroker(t *testing.T) {
	c, out, scripts := brokerCLI(t, hostileSource())
	c.run(context.Background(), []string{"attachment", "7"})
	if scripts.Load() == 0 {
		t.Fatalf("the attachment list did not go through Mail: %s", out.String())
	}
}
