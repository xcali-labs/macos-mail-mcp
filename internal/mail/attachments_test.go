package mail

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// All fixtures are invented: no real mail, names or addresses.

type fakeCommands struct {
	calls []string
	stdin [][]byte
	fn    func(name string, args []string, stdin []byte) ([]byte, error)
}

func (f *fakeCommands) Run(ctx context.Context, stdin []byte, name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, name+" "+strings.Join(args, " "))
	f.stdin = append(f.stdin, stdin)
	if f.fn == nil {
		return nil, nil
	}
	return f.fn(name, args, stdin)
}

type fixturePart struct {
	header string // Content-Type and Content-Disposition lines
	body   []byte
	enc    string // base64, quoted-printable or empty
}

// rawMessage builds a multipart/mixed message with a text body and parts.
func rawMessage(parts ...fixturePart) string {
	var b strings.Builder
	b.WriteString("From: Sender <sender@example.com>\r\nTo: me@example.com\r\nSubject: Fixture\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=\"BOUND\"\r\n\r\n")
	b.WriteString("--BOUND\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPlease find attached.\r\n")
	for _, p := range parts {
		b.WriteString("--BOUND\r\n" + p.header + "\r\n")
		body := string(p.body)
		if p.enc == "base64" {
			b.WriteString("Content-Transfer-Encoding: base64\r\n")
			enc := base64.StdEncoding.EncodeToString(p.body)
			var lines []string
			for len(enc) > 76 {
				lines = append(lines, enc[:76])
				enc = enc[76:]
			}
			body = strings.Join(append(lines, enc), "\r\n")
		} else if p.enc != "" {
			b.WriteString("Content-Transfer-Encoding: " + p.enc + "\r\n")
		}
		b.WriteString("\r\n" + body + "\r\n")
	}
	b.WriteString("--BOUND--\r\n")
	return b.String()
}

func attachmentPayload(count int, name, ctype, downloaded string, sameBefore int, source string) string {
	return strings.Join([]string{strconv.Itoa(count), name, ctype, downloaded, strconv.Itoa(sameBefore), source}, FieldSep)
}

func attachmentClient(t *testing.T, payload string, cmds *fakeCommands) (*Client, *[]string) {
	t.Helper()
	var scripts []string
	c := newTestClient(func(ctx context.Context, script string) (string, error) {
		scripts = append(scripts, script)
		return payload, nil
	})
	if cmds != nil {
		c.commands = cmds
	}
	return c, &scripts
}

var pdfBytes = []byte("%PDF-1.4 invented fixture")

func pdfCommands(text string) *fakeCommands {
	return &fakeCommands{fn: func(name string, args []string, stdin []byte) ([]byte, error) {
		if name != "/usr/bin/osascript" {
			return nil, errors.New("unexpected command " + name)
		}
		return []byte("OK:2:" + text + "\n"), nil
	}}
}

func TestGetMessageListsAttachments(t *testing.T) {
	att := strings.Join([]string{
		"1" + SubSep + "invoice.pdf" + SubSep + "application/pdf" + SubSep + "24576",
		"broken row",
		"3" + SubSep + "photo.jpg" + SubSep + "IMAGE/JPEG" + SubSep + "1.2E+6",
		"4" + SubSep + "scan.PDF" + SubSep + "" + SubSep + "900",
	}, ListSep)
	c := newTestClient(func(ctx context.Context, script string) (string, error) {
		fields := []string{"7", "Subj", "Sender", "a@example.com", "", "1700000000", "Body", "INBOX", "true", "false", att, "<abc@example.com>"}
		return strings.Join(fields, FieldSep), nil
	})
	msg, err := c.GetMessage(context.Background(), "7", true)
	if err != nil {
		t.Fatal(err)
	}
	want := []Attachment{{1, "invoice.pdf", "application/pdf", 24576}, {3, "photo.jpg", "image/jpeg", 1200000}, {4, "scan.PDF", "application/pdf", 900}}
	if len(msg.Attachments) != 3 || msg.Attachments[0] != want[0] || msg.Attachments[1] != want[1] || msg.Attachments[2] != want[2] {
		t.Fatalf("attachments = %+v, want %+v", msg.Attachments, want)
	}
}

func TestGetMessageScriptListsAttachmentsSafely(t *testing.T) {
	s := buildGetMessageScript("7", "Work", "INBOX", true)
	for _, want := range []string{"every mail attachment of msg", "my clean(attName)", "on clean(t)", "& fieldSep & attRows"} {
		if !strings.Contains(s, want) {
			t.Fatalf("get_message script lacks %q", want)
		}
	}
}

func TestReadAttachmentPDF(t *testing.T) {
	src := rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"invoice.pdf\"\r\nContent-Disposition: attachment; filename=\"invoice.pdf\"", body: pdfBytes, enc: "base64"})
	cmds := pdfCommands("Invoice 42\fTotal EUR 118.50")
	c, scripts := attachmentClient(t, attachmentPayload(1, "invoice.pdf", "application/pdf", "true", 0, src), cmds)

	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != kindPDF || res.Pages != 2 || res.Text != "Invoice 42\nTotal EUR 118.50" || res.Unreadable != "" || res.Name != "invoice.pdf" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if len(cmds.stdin) != 1 || !bytes.Equal(cmds.stdin[0], pdfBytes) {
		t.Fatalf("PDFKit did not get the decoded attachment on stdin: %q", cmds.stdin)
	}
	if !strings.Contains(cmds.calls[0], "-l JavaScript") {
		t.Fatalf("unexpected command: %s", cmds.calls[0])
	}
	if len(*scripts) != 1 || !strings.Contains((*scripts)[0], "set attNumber to 1") || !strings.Contains((*scripts)[0], "source of msg") {
		t.Fatalf("unexpected script: %v", *scripts)
	}
}

func TestReadAttachmentPicksTheRightOneOfSameNamedParts(t *testing.T) {
	src := rawMessage(
		fixturePart{header: "Content-Type: text/plain; name=\"image001.txt\"", body: []byte("first")},
		fixturePart{header: "Content-Type: text/plain; name=\"notes.txt\"", body: []byte("notes")},
		fixturePart{header: "Content-Type: text/plain; name=\"image001.txt\"", body: []byte("second")},
	)
	c, _ := attachmentClient(t, attachmentPayload(3, "image001.txt", "text/plain", "true", 1, src), nil)
	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "second" {
		t.Fatalf("picked %q, want the second image001.txt", res.Text)
	}
}

func TestReadAttachmentFallsBackToPositionWhenNamesDiffer(t *testing.T) {
	// Mail decoded a charset this parser does not know, so names differ.
	src := rawMessage(
		fixturePart{header: "Content-Type: text/plain; name=\"=?iso-8859-2?Q?zmluva=B9.txt?=\"", body: []byte("one")},
		fixturePart{header: "Content-Type: text/csv; name=\"=?iso-8859-2?Q?v=FDpis.csv?=\"", body: []byte("a;b\n1;2")},
	)
	c, _ := attachmentClient(t, attachmentPayload(2, "výpis.csv", "text/csv", "true", 0, src), nil)
	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 2, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "a;b\n1;2" || res.Name != "výpis.csv" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestReadAttachmentDecodesEncodedNames(t *testing.T) {
	src := rawMessage(
		fixturePart{header: "Content-Type: text/plain\r\nContent-Disposition: attachment; filename*=UTF-8''Fakt%C3%BAra%207.txt", body: []byte("rfc 2231")},
		fixturePart{header: "Content-Type: text/plain; name=\"=?UTF-8?B?w4l0w6kgMjAyNi50eHQ=?=\"", body: []byte("rfc 2047")},
	)
	// Mail lists three here (it counts something this parser does not), so
	// only a name match can find each part.
	for _, tc := range []struct{ name, want string }{{"Faktúra 7.txt", "rfc 2231"}, {"été 2026.txt", "rfc 2047"}} {
		c, _ := attachmentClient(t, attachmentPayload(3, tc.name, "text/plain", "true", 0, src), nil)
		res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if res.Text != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, res.Text, tc.want)
		}
	}
}

func TestReadAttachmentQuotedPrintableLatin1(t *testing.T) {
	src := rawMessage(fixturePart{header: "Content-Type: text/plain; charset=iso-8859-1; name=\"note.txt\"", body: []byte("caf=E9 cr=E8me"), enc: "quoted-printable"})
	c, _ := attachmentClient(t, attachmentPayload(1, "note.txt", "text/plain", "true", 0, src), nil)
	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "café crème" {
		t.Fatalf("got %q", res.Text)
	}
}

func TestReadAttachmentDocumentGoesThroughTextutilOnStdin(t *testing.T) {
	docx := []byte("PK invented docx")
	src := rawMessage(fixturePart{header: "Content-Type: application/octet-stream; name=\"zmluva.docx\"", body: docx, enc: "base64"})
	cmds := &fakeCommands{fn: func(name string, args []string, stdin []byte) ([]byte, error) {
		return []byte("Zmluva o dielo\r\n"), nil
	}}
	c, _ := attachmentClient(t, attachmentPayload(1, "zmluva.docx", "application/octet-stream", "true", 0, src), cmds)
	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != kindDocument || res.Text != "Zmluva o dielo" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if cmds.calls[0] != "/usr/bin/textutil -stdin -stdout -format docx -convert txt -encoding UTF-8" || !bytes.Equal(cmds.stdin[0], docx) {
		t.Fatalf("unexpected call %q", cmds.calls[0])
	}
}

func TestReadAttachedEmail(t *testing.T) {
	inner := "From: Ivan <ivan@example.com>\r\nSubject: =?UTF-8?Q?Ob=C4=9Bd?=\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nPrídeš v sobotu?\r\n"
	src := rawMessage(fixturePart{header: "Content-Type: message/rfc822", body: []byte(inner)})
	c, _ := attachmentClient(t, attachmentPayload(1, "Oběd.eml", "message/rfc822", "true", 0, src), nil)
	res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kind != kindEmail || !strings.Contains(res.Text, "Subject: Oběd") || !strings.Contains(res.Text, "Prídeš v sobotu?") {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestUnreadableKindsNeverRunAConverter(t *testing.T) {
	for _, tc := range []struct{ name, ctype, want string }{
		{"photo.jpg", "image/jpeg", "picture"},
		{"budget.xlsx", "application/octet-stream", "spreadsheet"},
		{"deck.pptx", "", "presentation"},
		{"files.zip", "application/zip", "archive"},
		{"tool.bin", "application/octet-stream", "file"},
	} {
		header := "Content-Type: " + tc.ctype + "; name=\"" + tc.name + "\""
		if tc.ctype == "" {
			header = "Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"" + tc.name + "\""
		}
		src := rawMessage(fixturePart{header: header, body: []byte("bytes"), enc: "base64"})
		cmds := &fakeCommands{}
		c, _ := attachmentClient(t, attachmentPayload(1, tc.name, tc.ctype, "true", 0, src), cmds)
		res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if res.Unreadable != tc.want || res.Text != "" || len(cmds.calls) != 0 {
			t.Fatalf("%s: got %+v with calls %v", tc.name, res, cmds.calls)
		}
	}
}

func TestPDFWithoutTextOrWithPassword(t *testing.T) {
	src := rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"scan.pdf\"", body: pdfBytes, enc: "base64"})
	for _, tc := range []struct{ out, want string }{{"OK:3:\n\n", "scan"}, {"ERR:locked", "locked"}, {"ERR:open", "damaged"}} {
		cmds := &fakeCommands{fn: func(string, []string, []byte) ([]byte, error) { return []byte(tc.out), nil }}
		c, _ := attachmentClient(t, attachmentPayload(1, "scan.pdf", "application/pdf", "true", 0, src), cmds)
		res, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:7", 1, 0)
		if err != nil {
			t.Fatal(err)
		}
		if res.Unreadable != tc.want {
			t.Fatalf("PDFKit said %q: got %q, want %q", tc.out, res.Unreadable, tc.want)
		}
	}
}

func TestLongAttachmentIsReadInWindowsFromOneFetch(t *testing.T) {
	long := strings.Repeat("ab", 22500) // 45,000 characters
	src := rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"contract.pdf\"", body: pdfBytes, enc: "base64"})
	cmds := pdfCommands(long)
	c, scripts := attachmentClient(t, attachmentPayload(1, "contract.pdf", "application/pdf", "true", 0, src), cmds)
	ctx := context.Background()

	var got strings.Builder
	start := 0
	for i := 0; i < 5; i++ {
		res, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 1, start)
		if err != nil {
			t.Fatal(err)
		}
		if len([]rune(res.Text)) > maxBodyRunes || res.TotalChars != 45000 || res.Start != start {
			t.Fatalf("window %d: %d chars, total %d, start %d", i, len([]rune(res.Text)), res.TotalChars, res.Start)
		}
		got.WriteString(res.Text)
		if res.NextStart == 0 {
			break
		}
		start = res.NextStart
	}
	if got.String() != long {
		t.Fatalf("windows do not add up to the whole text (%d of %d)", got.Len(), len(long))
	}
	if len(*scripts) != 1 || len(cmds.calls) != 1 {
		t.Fatalf("Mail asked %d times and PDFKit %d times, want once each", len(*scripts), len(cmds.calls))
	}
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 1, 45001); err == nil {
		t.Fatal("expected an error for a start past the end")
	}
}

func TestAttachmentErrors(t *testing.T) {
	ctx := context.Background()
	c := newTestClient(func(context.Context, string) (string, error) {
		return "", &ExecError{ExitCode: 1, Stderr: "execution error: attachment_not_found:2 (-2700)"}
	})
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 5, 0); err == nil || !strings.Contains(err.Error(), "from 1 to 2") {
		t.Fatalf("got %v", err)
	}
	c = newTestClient(func(context.Context, string) (string, error) {
		return "", &ExecError{ExitCode: 1, Stderr: "execution error: attachment_not_found:0 (-2700)"}
	})
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 1, 0); err == nil || !strings.Contains(err.Error(), "no attachments") {
		t.Fatalf("got %v", err)
	}
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 0, 0); err == nil {
		t.Fatal("expected an error for number 0")
	}

	noPart := rawMessage()
	c, _ = attachmentClient(t, attachmentPayload(1, "big.pdf", "application/pdf", "false", 0, noPart), nil)
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 1, 0); !errors.Is(err, ErrNotDownloaded) {
		t.Fatalf("got %v, want ErrNotDownloaded", err)
	}
	c, _ = attachmentClient(t, attachmentPayload(1, "big.pdf", "application/pdf", "true", 0, noPart), nil)
	if _, err := c.ReadAttachment(ctx, "mref:Work:INBOX:7", 1, 0); !errors.Is(err, errAttachmentMissing) {
		t.Fatalf("got %v, want errAttachmentMissing", err)
	}
}

func TestSignaturesAndBodiesAreNotAttachments(t *testing.T) {
	src := rawMessage(
		fixturePart{header: "Content-Type: text/html; charset=utf-8", body: []byte("<p>body</p>")},
		fixturePart{header: "Content-Type: application/pkcs7-signature; name=\"smime.p7s\"\r\nContent-Disposition: attachment; filename=\"smime.p7s\"", body: []byte("sig")},
		fixturePart{header: "Content-Type: image/png", body: []byte("png")},
	)
	parts := parseMIMEAttachments(src)
	if len(parts) != 1 || parts[0].ctype != "image/png" {
		t.Fatalf("parts = %+v", parts)
	}
}

func TestSaveAttachment(t *testing.T) {
	dir := t.TempDir()
	audit := filepath.Join(t.TempDir(), "actions.log")
	payload := attachmentPayload(1, "../../Library/evil‮fdp.command", "application/pdf", "true", 0,
		rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"x.pdf\"", body: pdfBytes, enc: "base64"}))
	c, _ := attachmentClient(t, payload, nil)
	c.UseSaveDir(dir)
	c.UseAuditFile(audit)
	var quarantined []string
	c.quarantine = func(ctx context.Context, path string) error {
		quarantined = append(quarantined, path)
		return nil
	}
	ctx := context.Background()

	first, err := c.SaveAttachment(ctx, "mref:Work:INBOX:7", 1)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.SaveAttachment(ctx, "mref:Work:INBOX:7", 1)
	if err != nil {
		t.Fatal(err)
	}
	if first.Name != "-..-Library-evilfdp.command" || second.Name != "-..-Library-evilfdp 2.command" {
		t.Fatalf("names = %q, %q", first.Name, second.Name)
	}
	realDir, _ := filepath.EvalSymlinks(dir)
	for _, s := range []SavedAttachment{first, second} {
		if filepath.Dir(s.Path) != realDir {
			t.Fatalf("saved outside the folder: %s", s.Path)
		}
		data, err := os.ReadFile(s.Path)
		if err != nil || !bytes.Equal(data, pdfBytes) {
			t.Fatalf("file content wrong: %v", err)
		}
		info, _ := os.Stat(s.Path)
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %v", info.Mode().Perm())
		}
	}
	if len(quarantined) != 2 || quarantined[0] != first.Path {
		t.Fatalf("quarantine calls = %v", quarantined)
	}
	log, _ := os.ReadFile(audit)
	if strings.Count(string(log), `"action":"save_attachment"`) != 2 || strings.Contains(string(log), "invented fixture") {
		t.Fatalf("audit log = %s", log)
	}
}

func TestSaveAttachmentNeverFollowsAPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "target.txt")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "report.pdf")); err != nil {
		t.Fatal(err)
	}
	payload := attachmentPayload(1, "report.pdf", "application/pdf", "true", 0,
		rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"report.pdf\"", body: pdfBytes, enc: "base64"}))
	c, _ := attachmentClient(t, payload, nil)
	c.UseSaveDir(dir)
	c.quarantine = func(context.Context, string) error { return nil }
	saved, err := c.SaveAttachment(context.Background(), "mref:Work:INBOX:7", 1)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Name != "report 2.pdf" {
		t.Fatalf("name = %q", saved.Name)
	}
	if data, _ := os.ReadFile(outside); string(data) != "keep" {
		t.Fatal("the symlink target was overwritten")
	}
}

func TestSaveAttachmentRemovesTheFileWhenQuarantineFails(t *testing.T) {
	dir := t.TempDir()
	payload := attachmentPayload(1, "a.pdf", "application/pdf", "true", 0,
		rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"a.pdf\"", body: pdfBytes, enc: "base64"}))
	c, _ := attachmentClient(t, payload, nil)
	c.UseSaveDir(dir)
	c.quarantine = func(context.Context, string) error { return errors.New("xattr failed") }
	if _, err := c.SaveAttachment(context.Background(), "mref:Work:INBOX:7", 1); err == nil {
		t.Fatal("expected an error")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("file left behind: %v", entries)
	}
}

func TestSaveAttachmentNeedsAFolder(t *testing.T) {
	c, scripts := attachmentClient(t, "", nil)
	if _, err := c.SaveAttachment(context.Background(), "mref:Work:INBOX:7", 1); err == nil {
		t.Fatal("expected an error")
	}
	if len(*scripts) != 0 {
		t.Fatal("Mail was asked although nothing can be saved")
	}
}

func TestQuarantineUsesXattr(t *testing.T) {
	cmds := &fakeCommands{}
	c := newTestClient(nil)
	c.commands = cmds
	if err := c.quarantine(context.Background(), "/Users/x/Downloads/a.pdf"); err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^/usr/bin/xattr -w com\.apple\.quarantine 0081;[0-9a-f]{8};apple-mail-mcp; /Users/x/Downloads/a\.pdf$`).MatchString(cmds.calls[0]) {
		t.Fatalf("call = %q", cmds.calls[0])
	}
}

func TestSafeFileName(t *testing.T) {
	long := strings.Repeat("ž", 150) + ".pdf"
	for _, tc := range []struct{ in, want string }{
		{"invoice.pdf", "invoice.pdf"},
		{"../../.ssh/authorized_keys", "-..-.ssh-authorized_keys"},
		{".hidden", "hidden"},
		{"a:b\\c/d.txt", "a-b-c-d.txt"},
		{"‮gnp.exe", "gnp.exe"},
		{"tab\there\x00.txt", "tabhere.txt"},
		{" ... ", "attachment 4.pdf"},
		{"", "attachment 4.pdf"},
		{"CLAUDE.md", "attachment CLAUDE.md"},
		{"claude.local.md", "attachment claude.local.md"},
		{"AGENTS.md", "attachment AGENTS.md"},
		{"Agents.Override.md", "attachment Agents.Override.md"},
		{"GEMINI.md", "attachment GEMINI.md"},
		{"SKILL.md", "attachment SKILL.md"},
		{"copilot-instructions.md", "attachment copilot-instructions.md"},
		{" .AGENTS.md. ", "attachment AGENTS.md"},
		{"sub/CLAUDE.md", "sub-CLAUDE.md"},
		{"CLAUDE.md.pdf", "CLAUDE.md.pdf"},
		{"notes.md", "notes.md"},
	} {
		if got := safeFileName(tc.in, 4, "application/pdf"); got != tc.want {
			t.Errorf("safeFileName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	got := safeFileName(long, 1, "")
	if len(got) > maxFileNameBytes || !strings.HasSuffix(got, ".pdf") || !strings.HasPrefix(got, "žž") {
		t.Errorf("long name cut badly: %d bytes, %q", len(got), got[len(got)-8:])
	}
}

func TestAttachmentScriptChangesNothing(t *testing.T) {
	s := buildAttachmentScript("7", "Work", "INBOX", 2)
	changes := regexp.MustCompile(`(?m)(^|\s)(save|send|move|delete|make|set (read|flagged) status)(\s|$)`)
	if m := changes.FindString(s); m != "" {
		t.Fatalf("attachment script contains %q", m)
	}
	if !strings.HasSuffix(strings.TrimSpace(s), "& fieldSep & msgSource") {
		t.Fatal("the source must come last: it can contain any character")
	}
}
