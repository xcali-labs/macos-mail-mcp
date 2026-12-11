//go:build darwin || linux

package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"
)

// attachEnv is a temp home with the folders the rules talk about, a client
// that may attach from them, and a fake Mail that records every script.
type attachEnv struct {
	t       *testing.T
	home    string
	c       *Client
	mu      sync.Mutex
	scripts []string
	// draftAnswer builds the draft script's answer: status, id, rows.
	draftAnswer func(env *attachEnv, script string) string
}

func newAttachEnv(t *testing.T, listed ...string) *attachEnv {
	t.Helper()
	c, _, home := saveHome(t, listed...)
	env := &attachEnv{t: t, home: home, c: c}
	env.c.runner = &fakeRunner{runFunc: func(ctx context.Context, s string) (string, error) {
		env.mu.Lock()
		env.scripts = append(env.scripts, s)
		env.mu.Unlock()
		switch {
		case strings.Contains(s, "email addresses of acc"):
			return "me@example.com", nil
		case strings.Contains(s, "extract address from"):
			return "ivan@example.com" + FieldSep, nil
		case strings.Contains(s, "make new outgoing message"), strings.Contains(s, "reply msg opening window"):
			if env.draftAnswer != nil {
				return env.draftAnswer(env, s), nil
			}
		}
		return "", nil
	}}
	c.waitBudget = 0
	c.UseRecipientCheck(fakeRecipients{"ivan@example.com": true}, "")
	return env
}

func (e *attachEnv) draftScripts() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, s := range e.scripts {
		if strings.Contains(s, "make new outgoing message") || strings.Contains(s, "reply msg opening window") {
			out = append(out, s)
		}
	}
	return out
}

// file makes a file of size bytes (sparse: only the size is set).
func (e *attachEnv) file(rel string, size int64) string {
	e.t.Helper()
	path := filepath.Join(e.home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		e.t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		e.t.Fatal(err)
	}
	f.Close()
	return path
}

func rowsFor(files ...DraftFile) string {
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "%s%s%d%s", f.Name, SubSep, f.Size, ListSep)
	}
	return b.String()
}

func newDraftInput(paths ...string) ComposeInput {
	return ComposeInput{To: []string{"ivan@example.com"}, Subject: "Proof", Body: "Hello", Attachments: paths}
}

// ---- the file checks

func TestAttachFileChecks(t *testing.T) {
	env := newAttachEnv(t, "Documents/Inbox")
	ok1 := env.file("Downloads/a.pdf", 10)
	ok2 := env.file("Documents/Inbox/b.pdf", 20)
	ok3 := env.file("Downloads/Tax/c.pdf", 30)
	out := env.file("Documents/other.pdf", 5)
	lib := env.file("Library/LaunchAgents/x.plist", 5)
	ai := env.file("Work/agents/private/note.txt", 5)
	hiddenFolder := env.file("Downloads/.hid/x.pdf", 5)
	hiddenFile := env.file("Downloads/.secret.pdf", 5)
	empty := env.file("Downloads/empty.pdf", 0)
	if err := os.Symlink(ok1, filepath.Join(env.home, "Downloads", "link.pdf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(env.home, "Documents"), filepath.Join(env.home, "Downloads", "lnk")); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(env.home, "Downloads", "pipe.pdf")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	for _, good := range []string{ok1, ok2, ok3} {
		plan, err := env.c.prepareAttachments(ctx, []string{good})
		if err != nil || len(plan.files) != 1 || plan.files[0].Path != good {
			t.Fatalf("%s: %v %+v", good, err, plan)
		}
	}

	cases := []struct {
		name, path, want string
	}{
		{"outside the folders", out, "can be attached only from these folders"},
		{"library", lib, "can be attached only from these folders"},
		{"a protected tree", ai, "can be attached only from these folders"},
		{"hidden folder", hiddenFolder, "hidden folder"},
		{"hidden file", hiddenFile, "hidden file"},
		{"a link as the file", filepath.Join(env.home, "Downloads", "link.pdf"), "link"},
		{"a link in the folder path", filepath.Join(env.home, "Downloads", "lnk", "other.pdf"), "can be attached only from these folders"},
		{"a folder", filepath.Join(env.home, "Downloads", "Tax"), "folder"},
		{"an empty file", empty, "is empty"},
		{"a missing file", filepath.Join(env.home, "Downloads", "nothing.pdf"), "does not exist"},
		{"a relative path", "Downloads/a.pdf", "not a full path"},
		{"a dot dot part", env.home + "/Downloads/Tax/../a.pdf", "plain full path"},
		{"no name", filepath.Join(env.home, "Downloads") + "/", "no file name"},
		{"the home folder", filepath.Join(env.home, "x.pdf"), "can be attached only from these folders"},
		{"a name with a control character", filepath.Join(env.home, "Downloads", "a\x01b.pdf"), "control character"},
		{"a name over 255 bytes", filepath.Join(env.home, "Downloads", strings.Repeat("n", 256)), "longer than 255"},
	}
	for _, tc := range cases {
		_, err := env.c.prepareAttachments(ctx, []string{tc.path})
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}

	// A refusal for a folder lists the allowed ones, as the save path does.
	_, err := env.c.prepareAttachments(ctx, []string{out})
	if !errors.Is(err, errAttachNotAllowed) || !strings.Contains(err.Error(), filepath.Join(env.home, "Downloads")) || !strings.Contains(err.Error(), filepath.Join(env.home, "Documents/Inbox")) {
		t.Errorf("the refusal does not list the allowed folders: %v", err)
	}

	// A pipe must be looked at without waiting for a writer.
	done := make(chan error, 1)
	go func() {
		_, err := env.c.prepareAttachments(ctx, []string{fifo})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "not a plain file") {
			t.Errorf("a pipe: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a pipe made the check wait")
	}
}

func TestAttachClosedFoldersStayClosedEvenWhenListed(t *testing.T) {
	env := newAttachEnv(t, "Library/LaunchAgents", "Work/agents", "Downloads/.hid")
	lib := env.file("Library/LaunchAgents/x.plist", 5)
	ai := env.file("Work/agents/private/note.txt", 5)
	hid := env.file("Downloads/.hid/x.pdf", 5)
	for _, p := range []string{lib, ai, hid} {
		if _, err := env.c.prepareAttachments(context.Background(), []string{p}); err == nil {
			t.Errorf("%s was allowed", p)
		}
	}
}

func TestAttachUsesRealPathAndRealHome(t *testing.T) {
	env := newAttachEnv(t)
	a := env.file("Downloads/a.pdf", 7)
	// $HOME points elsewhere: ~/ is still the real home folder.
	t.Setenv("HOME", t.TempDir())
	plan, err := env.c.prepareAttachments(context.Background(), []string{"~/Downloads/a.pdf"})
	if err != nil || plan.files[0].Path != a {
		t.Fatalf("%v %+v, want %s", err, plan, a)
	}
	// A link to a folder inside Downloads is fine, and the path given to Mail
	// is the folder's real path, never the path as typed.
	if err := os.Symlink(filepath.Join(env.home, "Downloads", "Tax"), filepath.Join(env.home, "Downloads", "shortcut")); err != nil {
		t.Fatal(err)
	}
	env.file("Downloads/Tax/z.pdf", 3)
	plan, err = env.c.prepareAttachments(context.Background(), []string{filepath.Join(env.home, "Downloads", "shortcut", "z.pdf")})
	want := filepath.Join(env.home, "Downloads", "Tax", "z.pdf")
	if err != nil || plan.files[0].Path != want || plan.files[0].Folder != filepath.Join(env.home, "Downloads", "Tax") {
		t.Fatalf("%v %+v, want %s", err, plan, want)
	}
}

func TestAttachLimits(t *testing.T) {
	env := newAttachEnv(t)
	ctx := context.Background()
	var paths []string
	for i := 0; i < 11; i++ {
		paths = append(paths, env.file(fmt.Sprintf("Downloads/f%d.pdf", i), 1))
	}
	if _, err := env.c.prepareAttachments(ctx, paths[:10]); err != nil {
		t.Fatalf("10 files: %v", err)
	}
	if _, err := env.c.prepareAttachments(ctx, paths); err == nil || !strings.Contains(err.Error(), "at most 10 files") {
		t.Fatalf("11 files: %v", err)
	}
	// Two files with one name, whatever the case.
	a := env.file("Downloads/same.pdf", 1)
	b := env.file("Downloads/Tax/SAME.PDF", 1)
	if _, err := env.c.prepareAttachments(ctx, []string{a, b}); err == nil || !strings.Contains(err.Error(), "same name") {
		t.Fatalf("same name: %v", err)
	}
	// 25 MiB in all is the limit.
	big1 := env.file("Downloads/big1.bin", 13<<20)
	big2 := env.file("Downloads/big2.bin", 13<<20)
	if _, err := env.c.prepareAttachments(ctx, []string{big1, big2}); err == nil || !strings.Contains(err.Error(), "25 MB") {
		t.Fatalf("26 MiB: %v", err)
	}
	exact1 := env.file("Downloads/exact1.bin", maxDraftTotalBytes-1)
	one := env.file("Downloads/one.bin", 1)
	if _, err := env.c.prepareAttachments(ctx, []string{exact1, one}); err != nil {
		t.Fatalf("exactly 25 MiB: %v", err)
	}
	over := env.file("Downloads/over.bin", 2)
	if _, err := env.c.prepareAttachments(ctx, []string{exact1, over}); err == nil {
		t.Fatal("25 MiB and one byte was allowed")
	}
}

// ---- the gate, scripts off, no files

func TestAttachGateOffStopsBeforeAnyFileIsLookedAt(t *testing.T) {
	inner := &countRunner{}
	c := NewClient(&GatedRunner{Inner: inner, Gate: stubGate{ErrSwitchedOff{Channel: "mail.apple-mcp"}}}, nil)
	c.waitBudget = 0
	c.UseRecipientCheck(fakeRecipients{"ivan@example.com": true}, "")
	// The path does not exist and the folder is closed: a file that was looked
	// at would give another answer.
	missing := "/nowhere/at/all/secret.pdf"
	if _, err := c.CreateDraft(context.Background(), newDraftInput(missing)); !IsGateError(err) {
		t.Fatalf("create: %v", err)
	}
	if _, err := c.ReplyDraft(context.Background(), ReplyInput{MessageID: "mref:A:INBOX:1", Body: "x", Attachments: []string{missing}}); !IsGateError(err) {
		t.Fatalf("reply: %v", err)
	}
	if inner.n.Load() != 0 {
		t.Fatalf("%d scripts ran", inner.n.Load())
	}
}

func TestAttachWithScriptsOffFailsBeforeAnyFileIsLookedAt(t *testing.T) {
	c := NewClient(NoScriptRunner{}, nil)
	c.waitBudget = 0
	c.UseRecipientCheck(fakeRecipients{"ivan@example.com": true}, "")
	_, err := c.CreateDraft(context.Background(), newDraftInput("/nowhere/x.pdf"))
	if !errors.Is(err, ErrNoScripts) {
		t.Fatalf("with files: %v", err)
	}
	_, err = c.CreateDraft(context.Background(), newDraftInput())
	if !errors.Is(err, ErrNoScripts) {
		t.Fatalf("without files: %v", err)
	}
}

func TestDraftWithoutFilesIsUnchanged(t *testing.T) {
	in := ComposeInput{To: []string{"a@example.com"}, CC: []string{"b@example.com"}, Subject: "Hi \"there\"", Body: "line1\nline2", Account: "iCloud"}
	want, err := os.ReadFile("testdata/draft_noattach.applescript")
	if err != nil {
		t.Fatal(err)
	}
	if got := buildDraftScript(in); got != string(want) {
		t.Fatalf("the draft script changed:\n%s", got)
	}
	wantReply, err := os.ReadFile("testdata/reply_noattach.applescript")
	if err != nil {
		t.Fatal(err)
	}
	if got := buildReplyDraftScript("42", "iCloud", "INBOX", "Thanks\nbye"); got != string(wantReply) {
		t.Fatalf("the reply script changed:\n%s", got)
	}
	for _, bad := range []string{"findDraft", "draftIDs", "make new attachment", "delay"} {
		if strings.Contains(string(want), bad) || strings.Contains(string(wantReply), bad) {
			t.Fatalf("a draft without files holds %q", bad)
		}
	}
	// No file check and no new wait: it works on a client with no save folder
	// set up, and answers as it always did.
	c := newTestClient(mailScript("", ""))
	c.UseRecipientCheck(fakeRecipients{"ivan@example.com": true}, "")
	res, err := c.CreateDraft(context.Background(), ComposeInput{To: []string{"ivan@example.com"}, Subject: "s", Body: "b"})
	if err != nil || res.ID != "9" || res.Attached != nil {
		t.Fatalf("%+v %v", res, err)
	}
}

// ---- the script

func plannedFiles(paths ...string) *attachPlan {
	p := &attachPlan{}
	for _, path := range paths {
		quoted, err := quoteASPath(path)
		if err != nil {
			panic(err)
		}
		f := plannedFile{DraftFile: DraftFile{Name: filepath.Base(path), Size: 10}, Folder: filepath.Dir(path), Path: path, Quoted: quoted}
		p.files = append(p.files, f)
		p.total += f.Size
	}
	return p
}

func TestDraftScriptWithFiles(t *testing.T) {
	plan := plannedFiles("/Users/x/Downloads/a.pdf", "/Users/x/Documents/Inbox/b c.png")
	for name, script := range map[string]string{
		"new":   buildDraftScriptWith(ComposeInput{To: []string{"a@example.com"}, Subject: "Proof", Body: "Hi"}, plan),
		"reply": buildReplyDraftScriptWith("42", "iCloud", "INBOX", "Hi", plan),
	} {
		if n := strings.Count(script, "make new attachment"); n != 2 {
			t.Errorf("%s: %d attachment lines", name, n)
		}
		for _, p := range []string{"/Users/x/Downloads/a.pdf", "/Users/x/Documents/Inbox/b c.png"} {
			want := `make new attachment with properties {file name:(POSIX file "` + p + `")} at after the last paragraph`
			if !strings.Contains(script, want) {
				t.Errorf("%s: missing %q", name, want)
			}
		}
		if !strings.Contains(script, "delay 2\n") {
			t.Errorf("%s: no delay of 2 s", name)
		}
		if n := strings.Count(script, "save "); n != 1 {
			t.Errorf("%s: %d save commands in the text (one, inside the loop)", name, n)
		}
		if !strings.Contains(script, "repeat while saveCount < 3") || !strings.Contains(script, "findDraft(subjectText, beforeIDs, 2, 8)") {
			t.Errorf("%s: the save loop is not 3 saves of 8 s for 2 files", name)
		}
		if regexp.MustCompile(`(?m)(^|\s)send(\s|$)`).MatchString(script) {
			t.Errorf("%s: a send command", name)
		}
	}
	reply := buildReplyDraftScriptWith("42", "iCloud", "INBOX", "Hi", plan)
	if !strings.Contains(reply, `set beforeIDs to my draftIDs("")`) || !strings.Contains(reply, "set subjectText to (subject of replyMsg)") {
		t.Errorf("the reply script does not look for its own subject:\n%s", reply)
	}
}

func TestDraftDelayGrowsWithSize(t *testing.T) {
	for total, want := range map[int64]int{1: 2, 5<<20 - 1: 2, 5 << 20: 3, 25 << 20: 7, 60 << 20: 12, 1 << 40: 12} {
		if got := (&attachPlan{total: total}).delaySeconds(); got != want {
			t.Errorf("%d bytes: %d s, want %d", total, got, want)
		}
	}
}

func TestDraftScriptPathCannotBreakOut(t *testing.T) {
	hostile := "/Users/x/Downloads/a\"b\\c d\" & (do shell script \"x\") & \".pdf"
	script := buildDraftScriptWith(ComposeInput{To: []string{"a@example.com"}, Subject: "s", Body: "b"}, plannedFiles(hostile))
	var line string
	for _, l := range strings.Split(script, "\n") {
		if strings.Contains(l, "POSIX file") {
			line = l
		}
	}
	want := `make new attachment with properties {file name:(POSIX file "/Users/x/Downloads/a\"b\\c d\" & (do shell script \"x\") & \".pdf")} at after the last paragraph`
	if strings.TrimSpace(line) != want {
		t.Fatalf("the path line is\n%s\nwant\n%s", line, want)
	}
	if n := strings.Count(script, "do shell script"); n != 1 {
		t.Fatalf("%d", n)
	}
}

func TestNoDraftScriptCanSendWithFiles(t *testing.T) {
	plan := plannedFiles("/Users/x/Downloads/a.pdf")
	sendCmd := regexp.MustCompile(`(?m)(^|\s)send(\s|$)`)
	for _, s := range []string{
		buildDraftScriptWith(ComposeInput{To: []string{"a@example.com"}, Subject: "s", Body: "b", Account: "A"}, plan),
		buildDraftScriptWith(ComposeInput{To: []string{"a@example.com"}, Subject: "s", Body: "b"}, nil),
		buildReplyDraftScriptWith("1", "A", "INBOX", "b", plan),
		buildReplyDraftScriptWith("1", "A", "INBOX", "b", nil),
	} {
		if sendCmd.MatchString(s) || strings.Contains(s, "send newMessage") || strings.Contains(s, "send replyMsg") {
			t.Fatalf("a draft script holds a send command:\n%s", s)
		}
	}
}

// ---- the read-back

func TestCreateDraftWithFilesConfirmed(t *testing.T) {
	env := newAttachEnv(t)
	a := env.file("Downloads/Proof.pdf", 120<<10)
	b := env.file("Downloads/Tax/notes.txt", 4)
	env.draftAnswer = func(*attachEnv, string) string {
		// Mail may list them in another order.
		return strings.Join([]string{"found", "55", rowsFor(DraftFile{"notes.txt", 4}, DraftFile{"Proof.pdf", 120 << 10})}, FieldSep)
	}
	audit := filepath.Join(t.TempDir(), "audit.log")
	env.c.UseAuditFile(audit)
	res, err := env.c.CreateDraft(context.Background(), newDraftInput(a, b))
	if err != nil {
		t.Fatal(err)
	}
	if res.ID != "55" || len(res.Attached) != 2 || res.Attached[0].Name != "notes.txt" || res.Attached[1].Size != 120<<10 {
		t.Fatalf("%+v", res)
	}
	if got := DescribeFiles(res.Attached); got != "notes.txt (4 bytes), Proof.pdf (120 KB)" {
		t.Fatal(got)
	}
	data, _ := os.ReadFile(audit)
	line := string(data)
	var rec map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(line)), &rec); err != nil {
		t.Fatal(err)
	}
	files, _ := rec["files"].([]any)
	if rec["action"] != "create_draft" || len(files) != 2 || rec["files_confirmed"] != true {
		t.Fatalf("audit: %s", line)
	}
	for _, want := range []string{"Proof.pdf", "notes.txt", filepath.Join(env.home, "Downloads", "Tax"), `"size":4`} {
		if !strings.Contains(line, want) {
			t.Errorf("audit line has no %q: %s", want, line)
		}
	}
	if strings.Contains(line, "Hello") {
		t.Errorf("the audit holds the body: %s", line)
	}
}

func TestCreateDraftWithFilesNotConfirmed(t *testing.T) {
	cases := []struct {
		name   string
		answer string
		want   []string
	}{
		{"nothing seen", "none" + FieldSep + FieldSep, []string{"The draft was saved", "did not show it in Drafts"}},
		{"no file kept", "partial" + FieldSep + "5" + FieldSep, []string{"The draft was saved, but Mail did not keep any file", "It holds: no files"}},
		{"one of two", "partial" + FieldSep + "5" + FieldSep + rowsFor(DraftFile{"a.pdf", 10}), []string{"The draft was saved, but Mail did not keep every file. It holds: a.pdf (10 bytes). Open the draft in Mail and add the missing file by hand, or delete the draft."}},
		{"a size that differs", "found" + FieldSep + "5" + FieldSep + rowsFor(DraftFile{"a.pdf", 10}, DraftFile{"b.pdf", 11}), []string{"The draft was saved", "size is different", "a.pdf (10 bytes), b.pdf (11 bytes)"}},
		{"too many", "found" + FieldSep + "5" + FieldSep + rowsFor(DraftFile{"a.pdf", 10}, DraftFile{"b.pdf", 20}, DraftFile{"c.pdf", 20}), []string{"The draft was saved", "did not keep every file"}},
	}
	for _, tc := range cases {
		env := newAttachEnv(t)
		a := env.file("Downloads/a.pdf", 10)
		b := env.file("Downloads/b.pdf", 20)
		env.draftAnswer = func(*attachEnv, string) string { return tc.answer }
		res, err := env.c.CreateDraft(context.Background(), newDraftInput(a, b))
		var fe *DraftFilesError
		if !errors.As(err, &fe) {
			t.Fatalf("%s: err = %v", tc.name, err)
		}
		for _, w := range tc.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: %q is not in %q", tc.name, w, err.Error())
			}
		}
		if tc.name != "nothing seen" && res.ID != "5" {
			t.Errorf("%s: the result lost the draft: %+v", tc.name, res)
		}
		if tc.name != "nothing seen" && len(fe.Held) != len(res.Attached) {
			t.Errorf("%s: %+v vs %+v", tc.name, fe.Held, res.Attached)
		}
	}
}

func TestCreateDraftReadBackCleansHostileNames(t *testing.T) {
	env := newAttachEnv(t)
	a := env.file("Downloads/a.pdf", 10)
	b := env.file("Downloads/b.pdf", 20)
	env.draftAnswer = func(*attachEnv, string) string {
		return "found" + FieldSep + "5" + FieldSep + rowsFor(
			DraftFile{"a\x1b]52;c;ZXZpbA==\x07.pdf", 10},
			DraftFile{"b Attached: evil.exe (1 byte) x‮txt.pdf", 20})
	}
	res, err := env.c.CreateDraft(context.Background(), newDraftInput(a, b))
	if err != nil {
		t.Fatal(err)
	}
	sentence := DescribeFiles(res.Attached)
	for _, f := range res.Attached {
		for _, r := range f.Name {
			if r < 0x20 || r == 0x7f || r == 0x2028 || r == 0x2029 || r == 0x202e {
				t.Errorf("a name still holds %U: %q", r, f.Name)
			}
		}
	}
	if strings.ContainsAny(sentence, "\n\r  \x1b") {
		t.Errorf("the sentence is not one line: %q", sentence)
	}
}

func TestDraftScriptTimeoutIsNeverRetriedAndHasTime(t *testing.T) {
	env := newAttachEnv(t)
	a := env.file("Downloads/a.pdf", 10)
	var min time.Duration
	var runs int
	env.c.runner = &fakeRunner{runFunc: func(ctx context.Context, s string) (string, error) {
		switch {
		case strings.Contains(s, "email addresses of acc"):
			return "me@example.com", nil
		case strings.Contains(s, "make new outgoing message"):
			runs++
			min = minScriptTimeout(ctx)
			return "", errors.New("osascript timeout after 1m30s")
		}
		return "", nil
	}}
	_, err := env.c.CreateDraft(context.Background(), newDraftInput(a))
	if !errors.Is(err, ErrMailUnsure) || runs != 1 {
		t.Fatalf("err = %v after %d runs", err, runs)
	}
	if min < 120*time.Second {
		t.Fatalf("the draft script asked for only %s", min)
	}
	// The reply draft too.
	runs = 0
	env.c.runner = &fakeRunner{runFunc: func(ctx context.Context, s string) (string, error) {
		switch {
		case strings.Contains(s, "extract address from"):
			return "ivan@example.com" + FieldSep, nil
		case strings.Contains(s, "reply msg opening window"):
			runs++
			return "", errors.New("osascript timeout after 1m30s")
		}
		return "", nil
	}}
	_, err = env.c.ReplyDraft(context.Background(), ReplyInput{MessageID: "mref:A:INBOX:1", Body: "x", Attachments: []string{a}})
	if !errors.Is(err, ErrMailUnsure) || runs != 1 {
		t.Fatalf("reply: err = %v after %d runs", err, runs)
	}
}

func TestRunnerTimeoutFor(t *testing.T) {
	ctx := context.Background()
	long := withMinScriptTimeout(ctx, draftScriptTimeout)
	if got := (&OsaScriptRunner{timeout: 30 * time.Second}).timeoutFor(long); got != draftScriptTimeout {
		t.Errorf("30 s limit, draft with files: %s", got)
	}
	if got := (&OsaScriptRunner{timeout: 300 * time.Second}).timeoutFor(long); got != 300*time.Second {
		t.Errorf("a longer limit must stay: %s", got)
	}
	if got := (&OsaScriptRunner{timeout: 30 * time.Second}).timeoutFor(ctx); got != 30*time.Second {
		t.Errorf("other scripts keep the limit: %s", got)
	}
	if got := (*OsaScriptRunner)(nil).timeoutFor(ctx); got != defaultTimeout {
		t.Errorf("default: %s", got)
	}
}

func TestReplyDraftWithFilesConfirmedAndNot(t *testing.T) {
	env := newAttachEnv(t)
	a := env.file("Downloads/a.pdf", 10)
	env.draftAnswer = func(*attachEnv, string) string {
		return "ivan@example.com" + FieldSep + "found" + FieldSep + "8" + FieldSep + rowsFor(DraftFile{"a.pdf", 10})
	}
	res, err := env.c.ReplyDraft(context.Background(), ReplyInput{MessageID: "mref:A:INBOX:1", Body: "ok", Attachments: []string{a}})
	if err != nil || len(res.Attached) != 1 || res.Attached[0].Name != "a.pdf" || len(res.Recipients) != 1 || res.Recipients[0] != "ivan@example.com" {
		t.Fatalf("%+v %v", res, err)
	}
	env.draftAnswer = func(*attachEnv, string) string {
		return "ivan@example.com" + FieldSep + "partial" + FieldSep + "8" + FieldSep
	}
	res, err = env.c.ReplyDraft(context.Background(), ReplyInput{MessageID: "mref:A:INBOX:1", Body: "ok", Attachments: []string{a}})
	var fe *DraftFilesError
	if !errors.As(err, &fe) || len(res.Recipients) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
}

// ---- the path that was checked is, byte for byte, the path Mail gets

// scriptPaths gives every path in a POSIX file of the draft scripts that ran.
func scriptPaths(env *attachEnv) []string {
	var out []string
	for _, s := range env.draftScripts() {
		for _, x := range regexp.MustCompile(`POSIX file "((?:[^"\\]|\\.)*)"`).FindAllStringSubmatch(s, -1) {
			out = append(out, x[1])
		}
	}
	return out
}

func TestSECControlCharTraversal(t *testing.T) {
	for _, pair := range [][2]string{{"\x01..", "\x01.ssh"}, {"\x7f..", "\x7f.ssh"}, {"\x1f..", "\x1f.ssh"}, {"\x01..", "\x1f.ssh"}} {
		env := newAttachEnv(t)
		secret := env.file(".ssh/id_rsa", 2600)
		env.file("Downloads/"+pair[0]+"/"+pair[1]+"/id_rsa", 2600)
		given := env.home + "/Downloads/" + pair[0] + "/" + pair[1] + "/id_rsa"
		_, err := env.c.CreateDraft(context.Background(), newDraftInput(given))
		if err == nil || !strings.Contains(err.Error(), "has a control character in it") {
			t.Errorf("%q: %v", pair, err)
		}
		for _, p := range scriptPaths(env) {
			if filepath.Clean(p) == secret {
				t.Errorf("Mail is handed %q", p)
			}
		}
		if n := len(env.draftScripts()); n != 0 {
			t.Errorf("%q: %d draft scripts ran", pair, n)
		}
	}
}

func TestControlCharactersInAnyPartAreRefused(t *testing.T) {
	for name, ch := range map[string]string{"tab": "\t", "LF": "\n", "CR": "\r", "NEL": "\u0085", "line separator": "\u2028", "paragraph separator": "\u2029", "ESC": "\x1b", "NUL": "\x00x", "DEL": "\x7f"} {
		env := newAttachEnv(t)
		rel := "Downloads/a" + ch + "b/x.pdf"
		if strings.Contains(ch, "\x00") {
			continue // a NUL cannot be in a file name on disk; the given path check covers it below
		}
		env.file(rel, 10)
		_, err := env.c.CreateDraft(context.Background(), newDraftInput(env.home+"/"+rel))
		if err == nil || !strings.Contains(err.Error(), "has a control character in it") || len(env.draftScripts()) != 0 {
			t.Errorf("a folder with %s: %v (%d scripts)", name, err, len(env.draftScripts()))
		}
	}
	// A NUL, and bytes that are not text, in a path that does not exist: the
	// refusal comes first, not "does not exist".
	env := newAttachEnv(t)
	for name, given := range map[string]string{
		"a control character, no such folder": env.home + "/Downloads/nothing\x01/x.pdf",
		"a NUL":                               env.home + "/Downloads/a\x00b.pdf",
		"bytes that are not text":             env.home + "/Downloads/a\xff\xfeb.pdf",
		"a control character in a ~ path":     "~/Downloads/\x02/x.pdf",
	} {
		_, err := env.c.CreateDraft(context.Background(), newDraftInput(given))
		if err == nil || strings.Contains(err.Error(), "does not exist") || !strings.Contains(err.Error(), "nothing was saved: the path") || len(env.draftScripts()) != 0 {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A clean link points into a folder whose name holds a control character: the
// path as given is clean, the real path is not.
func TestCleanLinkIntoAFolderWithAControlCharacterIsRefused(t *testing.T) {
	env := newAttachEnv(t)
	env.file("Downloads/\x01dir/x.pdf", 10)
	if err := os.Symlink(filepath.Join(env.home, "Downloads", "\x01dir"), filepath.Join(env.home, "Downloads", "clean")); err != nil {
		t.Fatal(err)
	}
	given := env.home + "/Downloads/clean/x.pdf"
	_, err := env.c.CreateDraft(context.Background(), newDraftInput(given))
	if err == nil || !strings.Contains(err.Error(), "is really") || !strings.Contains(err.Error(), `\x01dir`) || len(env.draftScripts()) != 0 {
		t.Fatalf("%v (%d scripts)", err, len(env.draftScripts()))
	}
	// The same through the plan, so nothing is created.
	if _, err := env.c.prepareAttachments(context.Background(), []string{given}); err == nil {
		t.Fatal("the plan was made")
	}
}

func TestFileNamesWithFormatCharactersAreRefusedAndOthersKept(t *testing.T) {
	env := newAttachEnv(t)
	for name, file := range map[string]string{"right-to-left override": "a\u202efdp.exe", "zero-width space": "a\u200bb.pdf", "BOM": "a\ufeffb.pdf"} {
		env.file("Downloads/"+file, 10)
		_, err := env.c.prepareAttachments(context.Background(), []string{env.home + "/Downloads/" + file})
		if err == nil || !strings.Contains(err.Error(), "invisible formatting character") {
			t.Errorf("%s: %v", name, err)
		}
	}
	for _, file := range []string{"é à.pdf", "日本語.pdf", "a b.pdf", "it's.pdf", `say "hi".pdf`, `back\slash.pdf`, "a:b.pdf", "emoji 😀.pdf"} {
		path := env.file("Downloads/"+file, 10)
		plan, err := env.c.prepareAttachments(context.Background(), []string{path})
		if err != nil {
			t.Errorf("%q: %v", file, err)
			continue
		}
		want := strings.ReplaceAll(strings.ReplaceAll(path, `\`, `\\`), `"`, `\"`)
		script := buildDraftScriptWith(newDraftInput(), plan)
		if !strings.Contains(script, `POSIX file "`+want+`"`) {
			t.Errorf("%q: the script does not hold %s", file, want)
		}
	}
}

// unquoteAS undoes quoteASPath: \\ and \" only.
func unquoteAS(q string) (string, bool) {
	if len(q) < 2 || q[0] != '"' || q[len(q)-1] != '"' {
		return "", false
	}
	var b strings.Builder
	for i := 1; i < len(q)-1; i++ {
		if q[i] == '\\' {
			i++
			if i >= len(q)-1 || (q[i] != '\\' && q[i] != '"') {
				return "", false
			}
		} else if q[i] == '"' {
			return "", false
		}
		b.WriteByte(q[i])
	}
	return b.String(), true
}

func TestQuoteASPathRoundTrip(t *testing.T) {
	alphabet := []rune("ab /.-_\"\\'é日本😀:;&()$`{}[]*?~#%\u00a0\u200bx")
	rng := rand.New(rand.NewSource(193))
	accepted, refused := 0, 0
	check := func(p string) {
		q, err := quoteASPath(p)
		bad := !utf8.ValidString(p)
		for _, r := range p {
			if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
				bad = true
			}
		}
		if bad {
			refused++
			if err == nil || q != "" {
				t.Errorf("%q: refused path gave %q, %v", p, q, err)
			}
			return
		}
		accepted++
		got, ok := unquoteAS(q)
		if err != nil || !ok || got != p {
			t.Errorf("%q: quoted %q, back %q (%v %v)", p, q, got, ok, err)
		}
	}
	for _, p := range []string{"/Users/x/Downloads/a.pdf", `/a"b\c`, `/a\"b`, `/trailing\`, `/é/日本/😀`, "/" + strings.Repeat("x", 4000), "/a\x01b", "/a\tb", "/a\nb", "/a\rb", "/a\x7fb", "/a\u0085b", "/a\u2028b", "/a\u2029b", "/a\xffb", ""} {
		check(p)
	}
	for i := 0; i < 600; i++ {
		var b strings.Builder
		b.WriteByte('/')
		for n := rng.Intn(60); n >= 0; n-- {
			if rng.Intn(40) == 0 {
				b.WriteRune(rune(rng.Intn(0xa0))) // now and then a control character
			} else {
				b.WriteRune(alphabet[rng.Intn(len(alphabet))])
			}
		}
		check(b.String())
	}
	if accepted < 300 || refused < 20 {
		t.Errorf("the generated paths were not mixed enough: %d accepted, %d refused", accepted, refused)
	}
}

// attachLines must write the stored quoted path and quote nothing itself.
func TestAttachLinesWritesTheStoredPathAndDoesNotQuote(t *testing.T) {
	plan := &attachPlan{files: []plannedFile{{
		DraftFile: DraftFile{Name: "a.pdf", Size: 1},
		Path:      "/other/path/a.pdf",
		Quoted:    `"/STORED/PATH/a.pdf"`,
	}}, total: 1}
	script := buildDraftScriptWith(newDraftInput(), plan)
	if !strings.Contains(script, `(POSIX file "/STORED/PATH/a.pdf")`) || strings.Contains(script, "/other/path") {
		t.Fatalf("the script does not hold the stored path:\n%s", script)
	}
	if quoteAS(plan.files[0].Path) == plan.files[0].Quoted {
		t.Fatal("the fixture does not tell quoteAS from the stored path")
	}
	// A file with no stored path never gets its Path quoted by the script builder.
	plan.files[0].Quoted = ""
	if script := buildReplyDraftScriptWith("1", "A", "INBOX", "b", plan); strings.Contains(script, "/other/path") {
		t.Fatalf("an unquoted path reached the script:\n%s", script)
	}
}
