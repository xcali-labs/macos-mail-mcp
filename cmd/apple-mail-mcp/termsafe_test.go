package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// Synthetic hostile strings, as an email could carry them in a subject,
// a sender name or a body. Non-ASCII ones are built from code points so that
// this file holds no invisible characters.
var (
	osc52   = "\x1b]52;c;ZWNobyBoaQ==\x07"         // writes the clipboard
	osc8    = "\x1b]8;;https://evil.example\x1b\\" // a hidden link
	csi     = "\x1b[2K\x1b[1A"                     // erase line, cursor up
	c1CSI   = string(rune(0x9b)) + "2J"            // 8-bit CSI as UTF-8
	rlo     = string(rune(0x202e))                 // right-to-left override
	zwsp    = string(rune(0x200b))                 // zero-width space
	isolate = string(rune(0x2066))                 // left-to-right isolate
	bom     = string(rune(0xfeff))
	// Every character that must never reach the terminal.
	bad = "\x1b\x07\r\x00\x7f" + string(rune(0x9b)) + rlo + zwsp + isolate + bom
)

var hostile = "Pay " + osc52 + osc8 + csi + c1CSI + rlo + zwsp + isolate + bom + "now\r\x00\x7f"

func TestTerminalSafeDropsControlsAndFormatCharacters(t *testing.T) {
	got := terminalSafe(hostile)
	if strings.ContainsAny(got, bad) {
		t.Fatalf("left a control or format character: %q", got)
	}
	if !strings.HasPrefix(got, "Pay ") || !strings.Contains(got, "now") {
		t.Fatalf("lost the visible text: %q", got)
	}
	e, han := string(rune(0xe9)), string(rune(0x4e2d))
	for in, want := range map[string]string{
		"a\tb\nc":                              "a\tb\nc", // tab and newline stay
		"line" + string(rune(0x2028)) + "next": "line\nnext",
		"para" + string(rune(0x2029)) + "next": "para\nnext",
		"caf" + e + " " + han:                  "caf" + e + " " + han,                 // ordinary text is untouched
		"bad\x9bbyte":                          "bad" + string(rune(0xfffd)) + "byte", // a lone C1 byte is not UTF-8
		"":                                     "",
	} {
		if got := terminalSafe(in); got != want {
			t.Errorf("terminalSafe(%q) = %q, want %q", in, got, want)
		}
	}
	for r := rune(0); r < 0x20; r++ {
		if r == '\n' || r == '\t' {
			continue
		}
		if got := terminalSafe("x" + string(r) + "y"); got != "xy" {
			t.Errorf("C0 %#x kept: %q", r, got)
		}
	}
	for r := rune(0x7f); r <= 0x9f; r++ {
		if got := terminalSafe("x" + string(r) + "y"); got != "xy" {
			t.Errorf("C1 %#x kept: %q", r, got)
		}
	}
}

func hostileSummary(engine string) mail.SearchResult {
	return mail.SearchResult{Engine: engine, Messages: []mail.MessageSummary{{
		ID: "mref:Work:INBOX:7", Subject: hostile, Sender: "Bob " + rlo + "gpj.exe <bob@x.example>",
		Date: time.Date(2026, 11, 6, 14, 54, 0, 0, time.UTC), Mailbox: "INBOX", Account: "Work",
	}}}
}

func assertTerminalSafe(t *testing.T, what, out string) {
	t.Helper()
	if strings.ContainsAny(out, bad) {
		t.Fatalf("%s printed a control or format character:\n%q", what, out)
	}
	if !strings.Contains(out, "Pay ") {
		t.Fatalf("%s lost the subject:\n%s", what, out)
	}
}

// search, read and thread print through the filter, whichever engine found
// the email.
func TestSearchReadAndThreadAreTerminalSafeForBothEngines(t *testing.T) {
	msg := mail.Message{Subject: hostile, Sender: "Bob " + rlo + "gpj.exe <bob@x.example>", Mailbox: "INBOX",
		Body: "Hello " + osc52 + "\nPay " + csi + "now", Recipients: []string{"me" + zwsp + "@work.example"}}
	for _, engine := range []string{"index", "mail"} {
		f := &fakeMail{index: engine == "index", search: hostileSummary(engine),
			messages: map[string]mail.Message{"mref:Work:INBOX:7": msg},
			thread:   mail.SearchResult{Messages: []mail.MessageSummary{{ID: "mref:Work:INBOX:7", Account: "Work"}}}}
		_, out, _ := run(t, f, "search", "pay")
		assertTerminalSafe(t, engine+" search", out)
		_, out, _ = run(t, f, "read", "mref:Work:INBOX:7")
		assertTerminalSafe(t, engine+" read", out)
		_, out, _ = run(t, f, "thread", "mref:Work:INBOX:7")
		assertTerminalSafe(t, engine+" thread", out)
	}
}

// An error can quote what an email or the broker said; it is filtered too.
func TestErrorTextIsTerminalSafe(t *testing.T) {
	c, _, errOut := newTestCLI(&fakeMail{})
	c.failText("bad " + osc52 + rlo + "thing")
	if s := errOut.String(); strings.ContainsAny(s, "\x1b\x07"+rlo) || !strings.Contains(s, "Error: bad") {
		t.Fatalf("error text: %q", s)
	}
}

// A subject cannot forge a header line under it (E-5).
func TestOneLineFieldsCannotForgeLines(t *testing.T) {
	ls, ps := string(rune(0x2028)), string(rune(0x2029))
	forged := "Invoice" + ls + "Link: message://evil" + ps + "From: Your Boss <boss@x.example>\n\tTo: you\r\nCc: x"
	msg := mail.Message{Subject: forged, Sender: "Bob\n<bob@x.example>", Mailbox: "IN\tBOX", MessageIDHeader: "abc@x.example",
		Recipients:  []string{"me@x.example" + ls + "Subject: fake"},
		Attachments: []mail.Attachment{{Number: 1, Name: "a.pdf" + ls + "Link: x", Type: "application/pdf\n2", Size: 10}}}
	f := &fakeMail{index: true, messages: map[string]mail.Message{"mref:Work:INBOX:7": msg},
		search: mail.SearchResult{Engine: "index", Messages: []mail.MessageSummary{{ID: "mref:Work:INBOX:7", Subject: forged, Sender: "Bob\n<b@x.example>", Mailbox: "INBOX", Account: "Work"}}}}
	_, out, _ := run(t, f, "read", "mref:Work:INBOX:7")
	for _, head := range []string{"Link:", "From:", "To:", "Subject:", "Folder:"} {
		n := 0
		for _, line := range strings.Split(out, "\n") {
			if strings.HasPrefix(line, head) {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%d lines start with %q:\n%s", n, head, out)
		}
	}
	if !strings.Contains(out, "Subject: Invoice Link: message://evil From: Your Boss <boss@x.example> To: you Cc: x") {
		t.Fatalf("the subject was not kept on one line:\n%s", out)
	}
	_, out, _ = run(t, f, "search", "invoice")
	if lines := strings.Count(strings.TrimRight(out, "\n"), "\n"); lines != 1 {
		t.Fatalf("a search row broke into %d lines:\n%s", lines+1, out)
	}
	for in, want := range map[string]string{"a\n\n\tb": "a b", "a" + ls + ps + "b": "a b", "plain": "plain", "x\r\ny": "x y"} {
		if got := oneLine(in); got != want {
			t.Errorf("oneLine(%q) = %q, want %q", in, got, want)
		}
	}
}

// --json carries the same text with DEL, C1 and Cf escaped (E-6).
func TestJSONEscapesWhatATerminalWouldActOn(t *testing.T) {
	tag := string(rune(0xe0041)) // a Unicode tag character, Cf above U+FFFF
	subject := "a\x7fb" + string(rune(0x85)) + string(rune(0x9b)) + "c" + rlo + zwsp + bom + tag + "d"
	f := &fakeMail{index: true, search: mail.SearchResult{Engine: "index", Messages: []mail.MessageSummary{{ID: "mref:Work:INBOX:7", Subject: subject, Mailbox: "INBOX", Account: "Work"}}}}
	_, out, _ := run(t, f, "--json", "search", "x")
	if strings.ContainsAny(out, "\x7f"+string(rune(0x85))+string(rune(0x9b))+rlo+zwsp+bom+tag) {
		t.Fatalf("raw characters in JSON: %q", out)
	}
	for _, esc := range []string{"007f", "0085", "009b", "202e", "200b", "feff", "db40", "dc41"} {
		if !strings.Contains(out, "\\"+"u"+esc) {
			t.Fatalf("no escape for %s in %q", esc, out)
		}
	}
	var got emailList
	if err := json.Unmarshal([]byte(out), &got); err != nil || got.Emails[0].Subject != subject {
		t.Fatalf("the JSON does not mean the same: %v %q", err, out)
	}
}

// The single-attachment view keeps the name and type on their lines
// (G-3).
func TestSingleAttachmentViewCannotForgeLines(t *testing.T) {
	ls := string(rune(0x2028))
	msg := mail.Message{Subject: "s", Mailbox: "INBOX", Attachments: []mail.Attachment{{Number: 1,
		Name: "invoice.pdf" + ls + "Link: message://evil" + ls + "From: boss" + ls + "Email: 1",
		Type: "application/pdf\nLink: x", Size: 10}}}
	f := &fakeMail{index: true, messages: map[string]mail.Message{"mref:Work:INBOX:7": msg}}
	_, out, _ := run(t, f, "attachment", "mref:Work:INBOX:7", "1")
	starts := map[string]int{}
	for _, line := range strings.Split(out, "\n") {
		for _, head := range []string{"Link:", "From:", "Email:", "Name:", "Type:"} {
			if strings.HasPrefix(line, head) {
				starts[head]++
			}
		}
	}
	if starts["Link:"] != 0 || starts["From:"] != 0 || starts["Email:"] != 1 || starts["Name:"] != 1 || starts["Type:"] != 1 {
		t.Fatalf("forged lines %v:\n%s", starts, out)
	}
}
