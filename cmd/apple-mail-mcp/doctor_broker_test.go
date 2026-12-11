package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

func TestDoctorSaysHowTheXcomBrokerIs(t *testing.T) {
	old := brokerHealth
	defer func() { brokerHealth = old }()
	for _, tc := range []struct {
		status mail.BrokerStatus
		state  string
		text   string
	}{
		{mail.BrokerStatus{State: mail.BrokerNotInstalled}, "not_installed", "XCOM Broker: not installed."},
		{mail.BrokerStatus{State: mail.BrokerNoAnswer}, "no_answer", "XCOM Broker: does not answer."},
		{mail.BrokerStatus{State: mail.BrokerRefuses, Enforced: false, MailIndex: true}, "refuses", "XCOM Broker: answers, but refuses to serve search because its switches are not enforced."},
		{mail.BrokerStatus{State: mail.BrokerRefuses, Enforced: true, MailIndex: false}, "refuses", "XCOM Broker: answers, but it cannot read the mail index."},
		{mail.BrokerStatus{State: mail.BrokerWorking, Enforced: true, MailIndex: true}, "working", "XCOM Broker: working."},
	} {
		brokerHealth = func(context.Context) mail.BrokerStatus { return tc.status }
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		home := t.TempDir()
		r := runDoctor(ctx, home, home+"/accounts.json", saveFolders(home), mail.BrokerChannelCLI)
		if r.XcomBrokerState != tc.state {
			t.Fatalf("state %q, want %q", r.XcomBrokerState, tc.state)
		}
		var b bytes.Buffer
		printDoctor(&b, r)
		if !strings.Contains(b.String(), tc.text) {
			t.Fatalf("doctor text lacks %q:\n%s", tc.text, b.String())
		}
		js, _ := json.Marshal(r)
		if !strings.Contains(string(js), `"xcom_broker_state":"`+tc.state+`"`) || !strings.Contains(string(js), `"xcom_broker":"`) {
			t.Fatalf("doctor json: %s", js)
		}
		for _, bad := range []string{"—", "--", "/Users", "/tmp", "ai.xcali"} {
			if strings.Contains(r.XcomBroker, bad) {
				t.Fatalf("the broker line holds %q: %s", bad, r.XcomBroker)
			}
		}
	}
}

// Fast search comes through XCOM Broker. The app that runs this tool must
// never be told to get Full Disk Access: that is the one grant the setup is
// built to avoid.
func TestDoctorNeverSendsTheUserToFullDiskAccessForTheHostApp(t *testing.T) {
	old := brokerHealth
	defer func() { brokerHealth = old }()
	for _, tc := range []struct {
		status mail.BrokerStatus
		why    string // "" when search is fast and nothing is to fix
	}{
		{mail.BrokerStatus{State: mail.BrokerNotInstalled}, "which is not installed;"},
		{mail.BrokerStatus{State: mail.BrokerNoAnswer}, "which does not answer;"},
		{mail.BrokerStatus{State: mail.BrokerRefuses, Enforced: false, MailIndex: true}, "which refuses to serve search until its switches are protected;"},
		{mail.BrokerStatus{State: mail.BrokerRefuses, Enforced: true, MailIndex: false}, "which cannot read the mail index;"},
		{mail.BrokerStatus{State: mail.BrokerWorking, Enforced: true, MailIndex: true}, ""},
	} {
		brokerHealth = func(context.Context) mail.BrokerStatus { return tc.status }
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		home := t.TempDir() // no mail index in it: this app cannot read one
		r := runDoctor(ctx, home, home+"/accounts.json", saveFolders(home), mail.BrokerChannelCLI)
		var b bytes.Buffer
		printDoctor(&b, r)
		text := b.String()
		for _, bad := range []string{"Give Full Disk Access", "Privacy & Security > Full Disk Access"} {
			if strings.Contains(text, bad) {
				t.Fatalf("%s: the doctor says %q:\n%s", tc.status.State, bad, text)
			}
		}
		if r.Index != "not readable" {
			t.Fatalf("%s: index = %q", tc.status.State, r.Index)
		}
		var slow []string
		for _, f := range r.Fixes {
			if strings.Contains(f, "Search is slow") {
				slow = append(slow, f)
			}
		}
		for _, bad := range []string{"—", "--", "/Users", "/tmp"} {
			if strings.Contains(r.SearchEngine+strings.Join(slow, ""), bad) {
				t.Fatalf("%s: the search texts hold %q: %s | %v", tc.status.State, bad, r.SearchEngine, slow)
			}
		}
		if tc.why == "" {
			if len(slow) != 0 {
				t.Fatalf("working broker, but the doctor still lists a search fix: %v", slow)
			}
			if !strings.HasPrefix(r.SearchEngine, "XCOM Broker: every folder") {
				t.Fatalf("search line with a working broker: %q", r.SearchEngine)
			}
			if !strings.Contains(text, "Mail index: not readable by this app (XCOM Broker reads it instead)\n") {
				t.Fatalf("index line with a working broker:\n%s", text)
			}
			continue
		}
		if len(slow) != 1 || !strings.Contains(slow[0], tc.why) || !strings.Contains(slow[0], "is not needed and is not the fix.") {
			t.Fatalf("%s: search fix = %v, want one that says %q", tc.status.State, slow, tc.why)
		}
		if !strings.HasPrefix(r.SearchEngine, "mail scripting:") {
			t.Fatalf("%s: search line %q", tc.status.State, r.SearchEngine)
		}
		if !strings.Contains(text, "Mail index: not readable by this app\n") {
			t.Fatalf("%s: index line:\n%s", tc.status.State, text)
		}
	}
}

// No text this tool ships (the Go sources, the skill embedded in the binary,
// the README, the install checklist and every other .md file) may tell the
// user, or an agent, that the app running it needs Full Disk Access.
// Every sentence that names Full Disk Access must be on the
// reviewed list below (E-7): a new one fails until it is reviewed
// and added. Markdown wraps lines, so a .md file is read as one text with its
// spaces collapsed, sentence by sentence; a .go file line by line.
func TestNoTextAsksForFullDiskAccess(t *testing.T) {
	if s := mail.ErrNeedsIndex.Error(); strings.Contains(s, "Full Disk Access") || !strings.HasPrefix(s, "needs_index: ") {
		t.Fatalf("ErrNeedsIndex: %s", s)
	}
	seen := map[string]bool{}
	checked := map[string]int{}
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == ".git" || name == "dist" || name == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(path)
		if (ext != ".go" && ext != ".md") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		checked[ext]++
		rel := strings.TrimPrefix(filepath.ToSlash(path), "../../")
		for _, s := range fullDiskAccessSentences(string(data), ext == ".go") {
			key := rel + " | " + s
			seen[key] = true
			if !reviewedFullDiskAccessSentences[key] {
				t.Errorf("not on the reviewed list (add it only after review):\n\t%q,", key)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked[".go"] < 20 || checked[".md"] < 5 {
		t.Fatalf("too few files were checked: %v", checked)
	}
	for key := range reviewedFullDiskAccessSentences {
		if !seen[key] {
			t.Errorf("on the reviewed list but no longer in the text (remove it): %q", key)
		}
	}
	// The splitter itself, and the spellings that once slipped through (G-4).
	if got := fullDiskAccessSentences("Run it. Give\nFull Disk Access to Jan. Done.", false); len(got) != 1 || got[0] != "Give Full Disk Access to Jan" {
		t.Fatalf("splitter: %q", got)
	}
	nbsp := string(rune(0xa0))
	for _, probe := range []struct {
		text  string
		goSrc bool
	}{
		{"Grant FDA to Terminal.", false},
		{"Give Terminal full-disk access.", false},
		{"Turn on FullDiskAccess for cmux.", false},
		{"Add it under AllFiles.", false},
		{"Give Full" + nbsp + "Disk Access to Jan.", false},
		{"package x\n// Then give Jan Full\n// Disk Access.\nfunc f() {}\n", true},
		{"package x\nvar s = \"grant full disk access\"\n", true},
	} {
		if len(fullDiskAccessSentences(probe.text, probe.goSrc)) == 0 {
			t.Fatalf("missed: %q", probe.text)
		}
	}
}

var (
	goComment = regexp.MustCompile(`^\s*// ?`)
	// Every way of naming the permission (G-4): spaces, hyphens or
	// nothing between the words, the short form, and macOS's own name.
	fdaName  = regexp.MustCompile(`(?i)full[\s\-]*disk[\s\-]*access|\bFDA\b|AllFiles`)
	sentence = regexp.MustCompile(`[.!?|](\s|$)`)
)

// fullDiskAccessSentences returns every sentence of text that names Full
// Disk Access, with its spaces collapsed (any Unicode space, NBSP included).
// In Go source each run of // comment lines is read as one text, so a line
// break inside a comment hides nothing; a code line is read on its own.
func fullDiskAccessSentences(text string, goSource bool) []string {
	var out []string
	add := func(t string) {
		flat := strings.Join(strings.Fields(t), " ")
		for _, s := range sentence.Split(flat, -1) {
			if fdaName.MatchString(s) {
				out = append(out, strings.TrimSpace(s))
			}
		}
	}
	if !goSource {
		add(text)
		return out
	}
	var block []string
	flush := func() {
		if len(block) > 0 {
			add(strings.Join(block, " "))
			block = nil
		}
	}
	for _, line := range strings.Split(text, "\n") {
		if goComment.MatchString(line) {
			block = append(block, goComment.ReplaceAllString(line, ""))
			continue
		}
		flush()
		if fdaName.MatchString(line) {
			out = append(out, strings.Join(strings.Fields(line), " "))
		}
	}
	flush()
	return out
}

// reviewedFullDiskAccessSentences is every sentence that names Full Disk
// Access, by file, as reviewed. None tells anyone to give it to the app that
// runs this tool.
var reviewedFullDiskAccessSentences = map[string]bool{
	"cmd/apple-mail-mcp/doctor.go | Fast search comes through XCOM Broker, never through Full Disk Access for the app that runs this tool, so nothing here may suggest that grant":                                                                      true,
	"cmd/apple-mail-mcp/doctor.go | hostApp names the nearest app above this process: the one macOS checks Full Disk Access and Automation for":                                                                                                         true,
	"cmd/apple-mail-mcp/doctor.go | return fmt.Sprintf(\"Search is slow and sees inboxes only. Fast search comes through XCOM Broker, which %s; the XCOM menu shows what to do. Full Disk Access for %s is not needed and is not the fix.\", why, app)": true,
	"FORK.md | - **Fast search through XCOM Broker (v0.8.0, v0.8.1).** `internal/mail/broker.go` is a client for the XCOM Broker, a separate program that may hold Full Disk Access so this tool need not":                                              true,
	"FORK.md | Do not give the client app Full Disk Access for search": true,
	"FORK.md | Fast index search comes through XCOM Broker (v0.8.0), the one program that may hold Full Disk Access; without the broker, search falls back to Mail scripting":                                true,
	"FORK.md | If the index cannot be read (no Full Disk Access, unknown layout), it falls back to Mail scripting (engine `mail`: inbox only by default, stops after 45 s) and adds a note":                  true,
	"FORK.md | The bytes come from the message's raw `source` through scripting, parsed with Go's standard MIME packages: Mail writes no file and no Full Disk Access is needed":                             true,
	"internal/mail/attachments.go | Nothing is written by Mail and no Full Disk Access is needed":                                                                                                            true,
	"internal/mail/broker.go | This file is the client of the XCOM Broker: a small program that may hold Full Disk Access, so that this tool does not need it":                                               true,
	"internal/mail/profile.go | return nil, errors.New(\"reading sent mail is not available on this setup: XCOM Broker does not serve sent mail yet. Tell the user; do not ask them for Full Disk Access\")": true,
	"README.md | It can hold the Full Disk Access permission, so this tool does not need it":                                                                                                                 true,
	"README.md | It comes through XCOM Broker (see below), so the app that runs this tool needs no Full Disk Access":                                                                                         true,
}
