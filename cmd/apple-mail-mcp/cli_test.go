package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
	"github.com/maximbilan/apple-mail-mcp-go/skill"
)

// All data here is invented.

type fakeMail struct {
	index      bool
	search     mail.SearchResult
	thread     mail.SearchResult
	threadErr  error
	messages   map[string]mail.Message
	att        mail.AttachmentText
	bytes      []byte
	saved      mail.SavedAttachment
	reply      mail.ReplyResult
	draftFiles []mail.DraftFile
	err        error

	lastQuery mail.SearchQuery
	lastDir   string
	lastDraft mail.ComposeInput
	lastReply mail.ReplyInput
	lastMove  [2]string
	calls     []string
}

func (f *fakeMail) ListMailboxes(ctx context.Context, account string) ([]mail.Mailbox, error) {
	f.calls = append(f.calls, "folders:"+account)
	return []mail.Mailbox{{Account: account, Name: "INBOX", UnreadCount: 2}, {Account: account, Name: "Archive"}}, f.err
}
func (f *fakeMail) SearchMessages(ctx context.Context, q mail.SearchQuery) (mail.SearchResult, error) {
	f.lastQuery = q
	return f.search, f.err
}
func (f *fakeMail) GetMessageUncut(ctx context.Context, id string, body bool) (mail.Message, error) {
	f.calls = append(f.calls, "get:"+id)
	m, ok := f.messages[id]
	if !ok {
		return mail.Message{}, errors.New("osascript failed (exit=1): execution error: message_not_found:" + id + " (-2700)")
	}
	return m, f.err
}
func (f *fakeMail) GetMessageUncutViaMail(ctx context.Context, id string, body bool) (mail.Message, error) {
	return f.GetMessageUncut(ctx, id, body)
}
func (f *fakeMail) Thread(ctx context.Context, id string) (mail.SearchResult, error) {
	return f.thread, f.threadErr
}
func (f *fakeMail) Ref(ctx context.Context, id string) (string, error) {
	if strings.HasPrefix(id, "mref:") || !f.index {
		return id, nil
	}
	return "mref:Work:INBOX:" + id, nil
}
func (f *fakeMail) AttachmentFullText(ctx context.Context, id string, n int) (mail.AttachmentText, error) {
	return f.att, f.err
}
func (f *fakeMail) AttachmentBytes(ctx context.Context, id string, n int) (string, string, []byte, error) {
	return "a.pdf", "application/pdf", f.bytes, f.err
}
func (f *fakeMail) SaveAttachmentTo(ctx context.Context, id string, n int, dir string) (mail.SavedAttachment, error) {
	f.lastDir = dir
	return f.saved, f.err
}
func (f *fakeMail) CreateDraft(ctx context.Context, in mail.ComposeInput) (mail.DraftResult, error) {
	f.lastDraft = in
	return mail.DraftResult{ID: "77", Attached: f.draftFiles}, f.err
}
func (f *fakeMail) ReplyDraft(ctx context.Context, in mail.ReplyInput) (mail.ReplyResult, error) {
	f.lastReply = in
	return f.reply, f.err
}
func (f *fakeMail) MoveMessage(ctx context.Context, id, target string) error {
	f.lastMove = [2]string{id, target}
	return f.err
}
func (f *fakeMail) GetUnreadCount(ctx context.Context, account string) (mail.UnreadCounts, error) {
	return mail.UnreadCounts{Total: 3, Mailboxes: []mail.MailboxCount{{Account: "Work", Mailbox: "INBOX", Unread: 3}, {Account: "Work", Mailbox: "Archive"}}}, f.err
}
func (f *fakeMail) HasIndex() bool { return f.index }

var testAccounts = []mail.AccountInfo{{ID: "A1", Name: "Work", Addresses: []string{"me@work.example"}, Enabled: true}, {ID: "A2", Name: "Home", Addresses: []string{"me@home.example"}, Enabled: true}}

func newTestCLI(f *fakeMail) (*cli, *bytes.Buffer, *bytes.Buffer) {
	var out, errOut bytes.Buffer
	c := &cli{
		mail:     f,
		accounts: func(context.Context) ([]mail.AccountInfo, error) { return testAccounts, nil },
		doctor: func(context.Context) doctorReport {
			return doctorReport{Version: "t", Index: "readable", Fixes: []string{}}
		},
		out:       &out,
		errOut:    &errOut,
		in:        strings.NewReader("body from stdin"),
		name:      "apple-mail",
		downloads: "/Users/x/Downloads",
		saveFolders: func() mail.SaveFolderReport {
			return mail.SaveFolderReport{ListFile: "/Users/x/list.json", Folders: []mail.SaveFolderStatus{
				{Path: "/Users/x/Downloads", Usable: true, Default: true},
				{Path: "/Users/x/Documents/In box", Usable: true},
				{Path: "/Users/x/Work/agents", Problem: "attachments are never saved there"},
			}}
		},
		now: func() time.Time { return time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC) },
	}
	return c, &out, &errOut
}

func run(t *testing.T, f *fakeMail, args ...string) (int, string, string) {
	t.Helper()
	c, out, errOut := newTestCLI(f)
	code := c.run(context.Background(), args)
	return code, out.String(), errOut.String()
}

var sample = mail.SearchResult{Engine: "index", More: true, Messages: []mail.MessageSummary{{
	ID: "mref:Work:INBOX:112424", Subject: "Tax documents required for payment of your performance", Sender: "Alice <alice@work.example>",
	Date: time.Date(2026, 11, 6, 14, 54, 0, 0, time.UTC), Mailbox: "INBOX", Account: "Work", Flagged: true, HasAttachment: true,
}}}

func TestSearchTextAndJSON(t *testing.T) {
	f := &fakeMail{index: true, search: sample}
	code, out, _ := run(t, f, "search", "tax", "--filter", "has:attachment newer_than:30d", "--in", "me@work.example:Archive", "--page", "2")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	q := f.lastQuery
	if q.Account != "Work" || q.Mailbox != "Archive" || !q.MailboxExact || !q.HasAttachment || q.Offset != 50 || q.Limit != 50 || len(q.Words) != 1 || q.Words[0] != "tax" || q.DateFrom == nil {
		t.Fatalf("query = %+v", q)
	}
	for _, want := range []string{"ID", "112424", "Alice <alice@work.example>", "Work:INBOX", "unread,flagged,attachment", "More results: --page 3"} {
		if !strings.Contains(out, want) {
			t.Fatalf("text output lacks %q:\n%s", want, out)
		}
	}

	code, out, _ = run(t, f, "--json", "search", "--filter", "from:alice")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	var got emailList
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	e := got.Emails[0]
	if e.ID != "112424" || e.Ref != "mref:Work:INBOX:112424" || e.Date != "2026-11-06T14:54:00Z" || !e.Unread || !e.HasAttachment || !got.More || got.Engine != "index" {
		t.Fatalf("json = %+v", got)
	}
	if !strings.Contains(e.Subject, "your performance") {
		t.Fatal("JSON must carry the full subject, not a clipped one")
	}
}

func TestEmailsDefaultsToEveryInboxAndPositionalScope(t *testing.T) {
	f := &fakeMail{index: true}
	if code, out, _ := run(t, f, "emails"); code != 0 || !strings.Contains(out, "No emails found.") {
		t.Fatalf("exit %d: %s", code, out)
	}
	if q := f.lastQuery; q.Mailbox != "INBOX" || !q.MailboxExact || q.Account != "" {
		t.Fatalf("query = %+v", q)
	}
	run(t, f, "emails", "Home")
	if q := f.lastQuery; q.Account != "Home" || q.Mailbox != "" {
		t.Fatalf("query = %+v", q)
	}
	if code, _, errOut := run(t, f, "emails", "a", "b"); code != 2 || !strings.Contains(errOut, "use search") {
		t.Fatalf("exit %d: %s", code, errOut)
	}
}

func TestSlowEngineNoteIsAlwaysShown(t *testing.T) {
	f := &fakeMail{search: mail.SearchResult{Engine: "mail", Messages: sample.Messages}}
	_, out, _ := run(t, f, "search", "--filter", "from:alice")
	if !strings.Contains(out, "only inboxes were searched") || !strings.Contains(out, "mref:Work:INBOX:112424") {
		t.Fatalf("slow engine output must warn and show full refs:\n%s", out)
	}
}

func TestReadShowsLinkAttachmentsAndWholeBody(t *testing.T) {
	body := strings.Repeat("long text ", 3000)
	f := &fakeMail{index: true, messages: map[string]mail.Message{"mref:Work:INBOX:5": {
		Subject: "Docs", Sender: "Alice <alice@work.example>", Recipients: []string{"me@work.example"}, Mailbox: "INBOX",
		Date: time.Date(2026, 11, 6, 14, 54, 0, 0, time.UTC), Body: body, MessageIDHeader: "abc@work.example",
		Attachments: []mail.Attachment{{Number: 1, Name: "Form21.pdf", Type: "application/pdf", Size: 245000}},
	}}}
	code, out, _ := run(t, f, "read", "5")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, want := range []string{"ID: 5", "Link: message://%3Cabc@work.example%3E", "Folder: Work:INBOX", "To: me@work.example", "1  Form21.pdf  application/pdf  240 KB", body[:200]} {
		if !strings.Contains(out, want) {
			t.Fatalf("read lacks %q", want)
		}
	}
	if !strings.Contains(out, strings.TrimSpace(body)) {
		t.Fatal("read must print the whole body")
	}
	code, out, _ = run(t, f, "read", "--json", "5")
	var got struct{ Email emailView }
	if code != 0 || json.Unmarshal([]byte(out), &got) != nil || got.Email.Link == "" || got.Email.Account != "Work" || len(got.Email.Attachments) != 1 {
		t.Fatalf("json read: %d %s", code, out[:200])
	}
}

func TestThreadFallsBackToOneEmail(t *testing.T) {
	msg := mail.Message{Subject: "One", Mailbox: "INBOX", Body: "hello"}
	f := &fakeMail{messages: map[string]mail.Message{"mref:Work:INBOX:5": msg}, threadErr: mail.ErrNeedsIndex}
	code, out, _ := run(t, f, "thread", "mref:Work:INBOX:5")
	if code != 0 || !strings.Contains(out, "Thread: 1 emails") || !strings.Contains(out, "showing this one email only") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	f = &fakeMail{index: true, messages: map[string]mail.Message{"mref:Work:INBOX:5": msg, "mref:Work:Sent:6": {Subject: "Re: One", Mailbox: "Sent", Body: "reply"}},
		thread: mail.SearchResult{Messages: []mail.MessageSummary{{ID: "mref:Work:INBOX:5", Account: "Work"}, {ID: "mref:Work:Sent:6", Account: "Work"}}}}
	code, out, _ = run(t, f, "thread", "5")
	if code != 0 || !strings.Contains(out, "== 1/2 ==") || !strings.Contains(out, "== 2/2 ==") || strings.Index(out, "hello") > strings.Index(out, "reply") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}

func TestAttachmentModes(t *testing.T) {
	msg := mail.Message{Attachments: []mail.Attachment{{Number: 1, Name: "Form21.pdf", Type: "application/pdf", Size: 2048}}}
	f := &fakeMail{index: true, messages: map[string]mail.Message{"mref:Work:INBOX:5": msg},
		att:   mail.AttachmentText{Name: "Form21.pdf", Kind: "pdf", Pages: 2, Text: "Form 21 text", TotalChars: 12},
		saved: mail.SavedAttachment{Path: "/tmp/x/Form21.pdf", Name: "Form21.pdf", Size: 2048}, bytes: []byte("%PDF-raw")}

	if _, out, _ := run(t, f, "attachment", "5"); !strings.Contains(out, "Form21.pdf") || !strings.Contains(out, "2 KB") {
		t.Fatalf("list:\n%s", out)
	}
	if _, out, _ := run(t, f, "attachment", "5", "1", "--text"); strings.TrimSpace(out) != "Form 21 text" {
		t.Fatalf("text: %q", out)
	}
	if _, out, _ := run(t, f, "attachment", "--save", "5", "1"); !strings.Contains(out, "Saved: /tmp/x/Form21.pdf") || f.lastDir != "/Users/x/Downloads" {
		t.Fatalf("save: %q dir %q", out, f.lastDir)
	}
	run(t, f, "attachment", "5", "1", "--save", "--dir", "/tmp/x")
	if f.lastDir != "/tmp/x" {
		t.Fatalf("dir = %q", f.lastDir)
	}
	if _, out, _ := run(t, f, "attachment", "5", "1", "--stream"); out != "%PDF-raw" {
		t.Fatalf("stream: %q", out)
	}
	c, _, errOut := newTestCLI(f)
	c.outIsTTY = true
	if code := c.run(context.Background(), []string{"attachment", "5", "1", "--stream"}); code != 2 || !strings.Contains(errOut.String(), "redirect") {
		t.Fatalf("stream to a terminal must be refused: %d %s", code, errOut)
	}
	if _, out, _ := run(t, f, "attachment", "5", "1"); !strings.Contains(out, "Name: Form21.pdf") {
		t.Fatalf("details: %q", out)
	}
	if code, _, _ := run(t, f, "attachment", "5", "9"); code != 1 {
		t.Fatal("unknown attachment number must fail")
	}
	for _, bad := range [][]string{{"attachment", "5", "1", "--text", "--save"}, {"attachment", "5", "--text"}, {"attachment", "5", "x"}, {"attachment", "5", "1", "--dir", "/tmp"}} {
		if code, _, _ := run(t, f, bad...); code != 2 {
			t.Fatalf("%v: exit %d, want 2", bad, code)
		}
	}
	f.att = mail.AttachmentText{Unreadable: "scan"}
	if _, out, _ := run(t, f, "attachment", "5", "1", "--text"); !strings.Contains(out, "No text: scan") {
		t.Fatalf("scan: %q", out)
	}
}

func TestDraftRules(t *testing.T) {
	f := &fakeMail{index: true, reply: mail.ReplyResult{Recipients: []string{"alice@work.example"}, Warning: "check To"}}
	code, out, _ := run(t, f, "draft", "--reply-to", "5", "--body", "Friday works.")
	if code != 0 || f.lastReply.MessageID != "mref:Work:INBOX:5" || f.lastReply.Body != "Friday works." || !strings.Contains(out, "Warning: check To") || !strings.Contains(out, "Nothing was sent") {
		t.Fatalf("reply: %d %+v\n%s", code, f.lastReply, out)
	}
	code, _, _ = run(t, f, "draft", "--to", "a@work.example,b@work.example", "--cc", "c@work.example", "--subject", "Hi", "--body-file", "-", "--account", "me@home.example")
	if code != 0 || len(f.lastDraft.To) != 2 || f.lastDraft.CC[0] != "c@work.example" || f.lastDraft.Body != "body from stdin" || f.lastDraft.Account != "Home" {
		t.Fatalf("new: %d %+v", code, f.lastDraft)
	}
	for _, bad := range [][]string{
		{"draft", "--reply-to", "5", "--to", "x@y.example", "--body", "b"},
		{"draft", "--to", "x@y.example", "--body", "b"},
		{"draft", "--reply-to", "5"},
		{"draft", "--reply-to", "5", "--body", "b", "--body-file", "-"},
		{"draft", "--reply-to", "5", "--body", "b", "stray"},
		{"draft", "--send"},
	} {
		if code, _, _ := run(t, f, bad...); code != 2 {
			t.Fatalf("%v: exit %d, want 2", bad, code)
		}
	}
}

func TestErrorsAreJSONWithJSONFlag(t *testing.T) {
	f := &fakeMail{index: true, messages: map[string]mail.Message{}}
	code, out, errOut := run(t, f, "read", "--json", "404")
	var got struct {
		Error struct{ Message string }
	}
	if code != 1 || errOut != "" || json.Unmarshal([]byte(out), &got) != nil || !strings.Contains(got.Error.Message, "not found") {
		t.Fatalf("exit %d out %q err %q", code, out, errOut)
	}
	code, _, errOut = run(t, f, "read", "404")
	if code != 1 || !strings.HasPrefix(errOut, "Error: that email was not found") {
		t.Fatalf("text error: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, f, "frobnicate"); code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Fatalf("unknown command: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, f, "search", "--nope"); code != 2 || !strings.Contains(errOut, "unknown option") {
		t.Fatalf("unknown option: %d %q", code, errOut)
	}
	if code, _, errOut := run(t, f, "search", "--filter", "category:news"); code != 2 || !strings.Contains(errOut, "not a supported operator") {
		t.Fatalf("bad filter: %d %q", code, errOut)
	}
}

func TestFriendlyErrors(t *testing.T) {
	for in, want := range map[string]string{
		"osascript failed (exit=1): execution error: Not authorized to send Apple events to Mail. (-1743)": "not allowed to control Mail",
		"osascript failed (exit=1): execution error: account_not_found:Nope (-2700)":                       "no such account",
		"osascript failed (exit=1): execution error: Mail got an error: something odd (-10000)":            "Apple Mail said: Mail got an error",
		"needs_index: this search needs the fast mail index":                                               "needs_index",
	} {
		if got := friendly(in, "apple-mail"); !strings.Contains(got, want) {
			t.Errorf("friendly(%q) = %q", in, got)
		}
	}
}

func TestFoldersAccountsUnreadMoveSkillHelpVersion(t *testing.T) {
	f := &fakeMail{index: true}
	if _, out, _ := run(t, f, "accounts"); !strings.Contains(out, "me@home.example") {
		t.Fatalf("accounts:\n%s", out)
	}
	if _, out, _ := run(t, f, "folders", "me@work.example"); !strings.Contains(out, "Work:INBOX") || len(f.calls) != 1 {
		t.Fatalf("folders:\n%s %v", out, f.calls)
	}
	if code, _, _ := run(t, f, "folders", "Nobody"); code != 1 {
		t.Fatal("unknown account must fail")
	}
	if _, out, _ := run(t, f, "unread"); !strings.Contains(out, "Unread: 3") || strings.Contains(out, "Archive") {
		t.Fatalf("unread:\n%s", out)
	}
	if code, out, _ := run(t, f, "move", "5", "Receipts"); code != 0 || f.lastMove != [2]string{"mref:Work:INBOX:5", "Receipts"} || !strings.Contains(out, "Moved email 5") {
		t.Fatalf("move: %d %v %s", code, f.lastMove, out)
	}
	if _, out, _ := run(t, f, "skill"); out != skill.AppleMail || !strings.HasPrefix(out, "---\nname: apple-mail") {
		t.Fatal("skill must print the embedded guide")
	}
	if _, out, _ := run(t, f); !strings.Contains(out, "It can never send") || !strings.Contains(out, "has:attachment") {
		t.Fatalf("help:\n%s", out)
	}
	if _, out, _ := run(t, f, "help", "attachment"); !strings.Contains(out, "-stream") {
		t.Fatalf("command help:\n%s", out)
	}
	if _, out, _ := run(t, f, "version"); strings.TrimSpace(out) != version {
		t.Fatalf("version: %q", out)
	}
	if _, out, _ := run(t, f, "doctor", "--json"); !strings.Contains(out, `"index": "readable"`) {
		t.Fatalf("doctor json: %s", out)
	}
}

func TestSaveFoldersCommand(t *testing.T) {
	f := &fakeMail{}
	code, out, _ := run(t, f, "save-folders")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{
		"  /Users/x/Downloads  (used when --dir is not given)\n",
		"  /Users/x/Documents/In box\n",
		"Not used:\n  /Users/x/Work/agents: attachments are never saved there\n",
		"The owner of this Mac chooses the list. Do not change it yourself.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("save-folders lacks %q:\n%s", want, out)
		}
	}
	code, out, _ = run(t, f, "save-folders", "--json")
	var got struct {
		Folders []struct {
			Path    string `json:"path"`
			Usable  bool   `json:"usable"`
			Default bool   `json:"default"`
			Problem string `json:"problem"`
		} `json:"save_folders"`
		ListFile string `json:"list_file"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("json: %v\n%s", err, out)
	}
	if len(got.Folders) != 3 || !got.Folders[0].Default || !got.Folders[1].Usable || got.Folders[2].Usable || got.Folders[2].Problem == "" || got.ListFile != "/Users/x/list.json" {
		t.Fatalf("json = %+v", got)
	}
	if code, _, errOut := run(t, f, "save-folders", "add", "/tmp"); code != 2 || !strings.Contains(errOut, "takes no arguments") {
		t.Fatalf("an argument must be refused: exit %d, %s", code, errOut)
	}
	if len(f.calls) != 0 {
		t.Fatalf("save-folders asked Mail: %v", f.calls)
	}
}

func TestSaveFoldersCommandSaysWhenTheListIsDamaged(t *testing.T) {
	c, out, _ := newTestCLI(&fakeMail{})
	c.saveFolders = func() mail.SaveFolderReport {
		return mail.SaveFolderReport{ListProblem: "the list of save folders is damaged", Folders: []mail.SaveFolderStatus{{Path: "/Users/x/Downloads", Usable: true, Default: true}}}
	}
	if code := c.run(context.Background(), []string{"save-folders"}); code != 0 || !strings.Contains(out.String(), "Problem: the list of save folders is damaged. Only the first folder is used") {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
}

func TestSaveFoldersCommandSaysWhenTheProtectedFileIsDamaged(t *testing.T) {
	c, out, _ := newTestCLI(&fakeMail{})
	c.saveFolders = func() mail.SaveFolderReport {
		return mail.SaveFolderReport{ProtectedProblem: "the list of protected folders (/etc/p.json) is damaged", Folders: []mail.SaveFolderStatus{{Path: "/Users/x/Downloads", Default: true, Problem: "damaged"}}}
	}
	if code := c.run(context.Background(), []string{"save-folders"}); code != 0 || !strings.Contains(out.String(), "Problem: the list of protected folders (/etc/p.json) is damaged. Nothing is saved or attached") || !strings.Contains(out.String(), "none: nothing can be saved right now") {
		t.Fatalf("exit %d:\n%s", code, out.String())
	}
}

func TestSaveFoldersFromTheHomeFolder(t *testing.T) {
	if got := saveFolders(""); got != (mail.SaveFolders{}) {
		t.Fatalf("with no home folder saving must be off: %+v", got)
	}
	got := saveFolders("/Users/x")
	if got.Home != "/Users/x" || got.Default != "/Users/x/Downloads" || got.List != "/Users/x/Library/Application Support/apple-mail-mcp/save-folders.json" || got.Protected != "/private/etc/apple-mail-mcp/protected-folders.json" {
		t.Fatalf("%+v", got)
	}
}

func TestDoctorReportsSaveFolders(t *testing.T) {
	home := t.TempDir()
	inbox := filepath.Join(home, "Documents", "Inbox")
	for _, dir := range []string{filepath.Join(home, "Downloads"), inbox} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	save := saveFolders(home)
	save.List = filepath.Join(home, "list.json")
	save.Protected = filepath.Join(home, "absent", "protected-folders.json") // no such folder: no extra trees
	list, _ := json.Marshal(map[string]any{"version": 1, "folders": []string{inbox, filepath.Join(home, "Missing")}})
	if err := os.WriteFile(save.List, list, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the Mail checks are not what is tested here
	r := runDoctor(ctx, home, filepath.Join(home, "accounts.json"), save, mail.BrokerChannelCLI)
	if len(r.SaveFolders) != 2 || !strings.HasSuffix(r.SaveFolders[0], "/Downloads") || !strings.HasSuffix(r.SaveFolders[1], "/Documents/Inbox") || r.Downloads != r.SaveFolders[0] {
		t.Fatalf("save folders = %v, downloads = %q", r.SaveFolders, r.Downloads)
	}
	found := false
	for _, fix := range r.Fixes {
		found = found || strings.Contains(fix, "Missing is not used: this folder does not exist")
	}
	if !found {
		t.Fatalf("fixes do not name the missing folder: %v", r.Fixes)
	}
	var b bytes.Buffer
	printDoctor(&b, r)
	if !strings.Contains(b.String(), "Save folders: "+r.SaveFolders[0]+", "+r.SaveFolders[1]) {
		t.Fatalf("doctor text:\n%s", b.String())
	}
}

func TestNoSendCommandAnywhere(t *testing.T) {
	for _, cmd := range commands {
		// "senders" counts who wrote to the owner; it reads the index and
		// sends nothing. It is the one name allowed to contain "send".
		if strings.Contains(cmd.name, "send") && cmd.name != "senders" {
			t.Fatalf("command %q", cmd.name)
		}
	}
	fs := (&command{name: "draft"}).flags()
	for _, name := range []string{"send", "bcc"} {
		if fs.Lookup(name) != nil {
			t.Fatalf("draft has --%s", name)
		}
	}
	// 0.10.0: files can be attached to a draft, so --attach exists now.
	if fs.Lookup("attach") == nil {
		t.Fatal("draft has no --attach")
	}
}

func TestParseArgsMixesFlagsAndWords(t *testing.T) {
	var f searchFlags
	fs := newSearchFlagSet(&f)
	pos, err := parseArgs(fs, []string{"tax", "--in", "Work", "documents", "--page=2", "--", "--literal"})
	if err != nil || strings.Join(pos, "|") != "tax|documents|--literal" || f.in != "Work" || f.page != 2 {
		t.Fatalf("pos %v flags %+v err %v", pos, f, err)
	}
	if _, err := parseArgs(newSearchFlagSet(&f), []string{"--in"}); err == nil {
		t.Fatal("a missing value must fail")
	}
}

func TestDraftAttachPassesPathsWholeAndPrintsWhatIsOnTheDraft(t *testing.T) {
	f := &fakeMail{draftFiles: []mail.DraftFile{{Name: "Proof, final.pdf", Size: 120 << 10}, {Name: "n.txt", Size: 4}}}
	code, out, errOut := run(t, f, "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/Proof, final.pdf", "--attach", "/Users/x/Downloads/n.txt")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	if got := f.lastDraft.Attachments; len(got) != 2 || got[0] != "/Users/x/Downloads/Proof, final.pdf" {
		t.Fatalf("paths were split or lost: %q", got)
	}
	for _, want := range []string{"Attached: Proof, final.pdf (120 KB)\n", "Attached: n.txt (4 bytes)\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("no %q in:\n%s", want, out)
		}
	}
	code, out, _ = run(t, f, "--json", "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/n.txt")
	var v struct {
		Draft struct {
			Attachments []struct {
				Name string `json:"name"`
				Size int64  `json:"size"`
			} `json:"attachments"`
		} `json:"draft"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || code != 0 || len(v.Draft.Attachments) != 2 || v.Draft.Attachments[1].Name != "n.txt" || v.Draft.Attachments[1].Size != 4 {
		t.Fatalf("json: %v %s", err, out)
	}
	// A reply takes files too.
	f.reply = mail.ReplyResult{Recipients: []string{"a@work.example"}, Sender: "a@work.example", Attached: []mail.DraftFile{{Name: "n.txt", Size: 4}}}
	code, out, _ = run(t, f, "draft", "--reply-to", "5", "--body", "ok", "--attach", "/Users/x/Downloads/n.txt")
	if code != 0 || len(f.lastReply.Attachments) != 1 || !strings.Contains(out, "Attached: n.txt (4 bytes)") {
		t.Fatalf("reply %d: %s", code, out)
	}
	// No file asked for: the output is what it was.
	f.draftFiles = nil
	_, out, _ = run(t, f, "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x")
	if strings.Contains(out, "Attached") {
		t.Fatalf("a draft with no files says Attached:\n%s", out)
	}
	_, out, _ = run(t, f, "--json", "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x")
	if strings.Contains(out, "attachments") {
		t.Fatalf("a draft with no files has an attachments field:\n%s", out)
	}
}

func TestDraftAttachCleansHostileNamesFromMail(t *testing.T) {
	hostile := []mail.DraftFile{{Name: "a\x1b]52;c;ZXZpbA==\x07.pdf", Size: 5}, {Name: "b Attached: evil.exe (1 byte) x‮.pdf", Size: 6}}
	f := &fakeMail{draftFiles: hostile}
	_, out, _ := run(t, f, "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/a.pdf", "--attach", "/Users/x/Downloads/b.pdf")
	if n := strings.Count(out, "Attached:"); n != 3 {
		// Two real lines, and the forged text stays inside the second line.
		t.Fatalf("%d Attached: in:\n%s", n, out)
	}
	if strings.Count(out, "\nAttached:") != 2 {
		t.Fatalf("a name started a line of its own:\n%q", out)
	}
	if strings.ContainsAny(out, "\x1b\x07  ‮") {
		t.Fatalf("control characters reach the terminal: %q", out)
	}
	_, out, _ = run(t, f, "--json", "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/a.pdf", "--attach", "/Users/x/Downloads/b.pdf")
	if strings.ContainsAny(out, "\x1b\x07  ‮") {
		t.Fatalf("json holds raw control characters: %q", out)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil || strings.Contains(out, "\\u001b") || strings.Contains(out, "\\u2028") {
		t.Fatalf("json: %v %s", err, out)
	}
}

func TestDraftWithFilesMailDidNotKeepExitsNonZero(t *testing.T) {
	msg := "The draft was saved, but Mail did not keep every file. It holds: a.pdf (10 bytes). Open the draft in Mail and add the missing file by hand, or delete the draft."
	f := &fakeMail{err: &mail.DraftFilesError{Message: msg}}
	code, out, errOut := run(t, f, "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/a.pdf")
	if code == 0 || !strings.Contains(errOut, msg) || strings.Contains(out, "Saved unsent") {
		t.Fatalf("exit %d\nout: %s\nerr: %s", code, out, errOut)
	}
	code, out, _ = run(t, f, "--json", "draft", "--to", "a@work.example", "--subject", "Hi", "--body", "x", "--attach", "/Users/x/Downloads/a.pdf")
	if code == 0 || !strings.Contains(out, "The draft was saved") {
		t.Fatalf("json exit %d: %s", code, out)
	}
}
