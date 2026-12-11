package mail

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Gmail keeps every message once, in All Mail; its inbox is a label that only
// Mail's own listing knows (SEC ruling 2026-11-29, options B). Every name,
// address and subject here is made up.

const gmailAllMail = "[Gmail]/All Mail"

func gmailRef(path string, id int) string {
	return fmt.Sprintf("mref:Google:%s:%d", url.QueryEscape(path), id)
}

func gmailRow(path string, id int, age time.Duration) MessageSummary {
	return MessageSummary{
		ID: gmailRef(path, id), Subject: fmt.Sprintf("Offers %d", id), Sender: "Shop News <news@shop.example>",
		Date: batchNow.Add(-age), Mailbox: path, Account: "Google", Read: true,
	}
}

// newGmailFixture is the usual fixture with six newsletters in Google's All
// Mail, of which Mail's INBOX list holds 101, 102 and 103.
func newGmailFixture(t *testing.T) *batchFixture {
	t.Helper()
	fx := newBatchFixture(t)
	for id := 101; id <= 106; id++ {
		row := gmailRow(gmailAllMail, id, time.Duration(id-100)*100*time.Hour)
		fx.m.gmail = append(fx.m.gmail, row)
		fx.m.bulk[row.ID] = true
	}
	fx.m.googleInbox = []int{101, 102, 103}
	return fx
}

func (fx *batchFixture) listings() int {
	n := 0
	for _, s := range fx.m.scripts {
		if strings.Contains(s, inboxListMarker) {
			n++
		}
	}
	return n
}

func itemIDs(items []BatchItem) string {
	var out []string
	for _, it := range items {
		out = append(out, it.ID)
	}
	return strings.Join(out, ",")
}

// ---- C1: the trigger is the account's shape

func TestBatchLabelPathIsTheAccountsShape(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Path != batchPathLabel || p.Count != 3 {
		t.Fatalf("a Gmail account: path %q count %d err %v", p.Path, p.Count, err)
	}

	// The same words in other accounts never trigger it: a folder called All
	// Mail in iCloud, or one that is not under [Gmail]/ in Google.
	fx = newBatchFixture(t)
	fx.m.index = append(usualIndex(), Mailbox{Account: "iCloud", Name: "All Mail"}, Mailbox{Account: "iCloud", Name: "Old/All Mail"})
	p, err = fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	if err != nil || p.Path != batchPathInbox || p.Count != 3 {
		t.Fatalf("iCloud with a folder named All Mail: path %q count %d err %v", p.Path, p.Count, err)
	}
	if fx.listings() != 0 {
		t.Fatal("the inbox of iCloud was listed: a user folder called All Mail triggered the label path")
	}

	// The other spelling of the prefix works too.
	fx = newGmailFixture(t)
	other := "[Google Mail]/All Mail"
	fx.m.index = []Mailbox{
		{Account: "iCloud", Name: "INBOX"}, {Account: "iCloud", Name: "Sent Messages"},
		{Account: "Google", Name: "INBOX"}, {Account: "Google", Name: "[Google Mail]/Sent Mail"}, {Account: "Google", Name: other},
	}
	fx.m.sentIn = map[string]string{"iCloud": "Sent Messages", "Google": other}
	fx.m.gmail = nil
	for id := 101; id <= 103; id++ {
		row := gmailRow(other, id, time.Duration(id-100)*100*time.Hour)
		fx.m.gmail = append(fx.m.gmail, row)
		fx.m.bulk[row.ID] = true
	}
	p, err = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Path != batchPathLabel || p.Count != 3 {
		t.Fatalf("[Google Mail]: path %q count %d err %v", p.Path, p.Count, err)
	}

	// Zero All Mail folders in a Gmail-shaped account, or two: refused.
	fx = newGmailFixture(t)
	fx.m.index = []Mailbox{
		{Account: "iCloud", Name: "INBOX"}, {Account: "iCloud", Name: "Sent Messages"},
		{Account: "Google", Name: "INBOX"}, {Account: "Google", Name: "[Gmail]/Sent Mail"}, {Account: "Google", Name: "[Gmail]/Drafts"},
	}
	fx.m.sentIn = map[string]string{"iCloud": "Sent Messages", "Google": "[Gmail]/Sent Mail"}
	_, err = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	wantRefusal(t, err, "exactly one All Mail")
	fx = newGmailFixture(t)
	fx.m.index = append(usualIndex(), Mailbox{Account: "Google", Name: "[Google Mail]/All Mail"})
	_, err = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	wantRefusal(t, err, "exactly one All Mail")
}

// ---- C2: the set decides

func TestBatchLabelPathKeepsOnlyRowsInTheInboxSet(t *testing.T) {
	fx := newGmailFixture(t)
	// 104 is archived (not in Mail's list); 105 is in the list but is another
	// account's row; 106 is in the list but sits in another folder.
	fx.m.gmail[4].Account = "Other"
	fx.m.gmail[5].Mailbox = "Projects"
	fx.m.googleInbox = []int{101, 102, 103, 105, 106}
	p, err := fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := itemIDs(p.Items); got != "101,102,103" && got != "103,102,101" {
		t.Fatalf("items %q", got)
	}
	// Rows that are not in this account's inbox are archived mail: counted on
	// their own, not kept back.
	if p.ArchivedCount != 3 || p.KeptCount != 0 {
		t.Fatalf("archived %d kept %d: %+v", p.ArchivedCount, p.KeptCount, p.Kept)
	}
	// The search is for that account's All Mail only, by its exact path.
	asked := false
	for _, q := range fx.m.queries {
		if q.Account == "Google" && q.Mailbox == gmailAllMail && q.MailboxExact && q.SenderContains == "shop" {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("no search was made of Google's All Mail by its exact path: %+v", fx.m.queries)
	}
}

// ---- C5: newest first on the label path only

func TestBatchLabelPathReadsNewestFirstAndTheInboxPathDoesNot(t *testing.T) {
	fx := newGmailFixture(t)
	if _, err := fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, q := range fx.m.queries {
		if q.Account == "Google" && q.Mailbox == gmailAllMail && q.Ascending {
			t.Fatalf("the label path asked oldest first: %+v", q)
		}
	}
	fx = newBatchFixture(t)
	if _, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", ""); err != nil {
		t.Fatal(err)
	}
	for _, q := range fx.m.queries {
		if q.Account == "iCloud" && q.Mailbox == "INBOX" && !q.Ascending {
			t.Fatalf("the inbox path no longer reads oldest first: %+v", q)
		}
	}
	// A batch smaller than the match keeps the newest on the label path.
	fx = newGmailFixture(t)
	p, err := fx.b.ProposeUpTo(context.Background(), BatchTrash, "Google", "from:shop", "", "", 1)
	if err != nil || itemIDs(p.Items) != "101" || !p.More {
		t.Fatalf("%q more=%v err=%v", itemIDs(p.Items), p.More, err)
	}
}

// ---- run: the set is read again; the path is decided again

func TestBatchRunChecksTheInboxSetAgain(t *testing.T) {
	fx := newGmailFixture(t)
	p, err := fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Count != 3 {
		t.Fatalf("%+v %v", p, err)
	}
	// 102 was archived from a phone after the proposal.
	fx.m.googleInbox = []int{101, 103}
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal")
	if len(fx.dialogs) != 0 {
		t.Fatal("the owner was asked about a batch that no longer matched")
	}
	for _, s := range fx.m.scripts {
		if strings.Contains(s, "set idList to") {
			t.Fatal("a script that touches mail ran after the set changed")
		}
	}
	if fx.listings() != 2 {
		t.Fatalf("%d listings: propose and run should each take one", fx.listings())
	}

	// With the set unchanged the run goes through, and the log says which path.
	fx = newGmailFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", "")
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || rec.Done != 3 || rec.Path != batchPathLabel {
		t.Fatalf("%+v %v", rec, err)
	}
}

func TestBatchRunRefusesAChangedPath(t *testing.T) {
	fx := newGmailFixture(t)
	p, err := fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Path != batchPathLabel {
		t.Fatalf("%+v %v", p, err)
	}
	// Between propose and run the account no longer looks like Gmail's.
	fx.m.index = []Mailbox{
		{Account: "iCloud", Name: "INBOX"}, {Account: "iCloud", Name: "Sent Messages"},
		{Account: "Google", Name: "INBOX"}, {Account: "Google", Name: "Sent Mail"},
	}
	fx.m.sentIn = map[string]string{"iCloud": "Sent Messages", "Google": "Sent Mail"}
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "the way this account's inbox is read changed")
	if len(fx.dialogs) != 0 || len(fx.m.scripts) != 1 { // the one script is the listing of propose
		t.Fatalf("windows %d scripts %d", len(fx.dialogs), len(fx.m.scripts))
	}
}

// ---- C3: the listing fails closed

func TestBatchInboxListingFailsClosed(t *testing.T) {
	ctx := context.Background()
	raw := func(s string) *string { return &s }
	for name, set := range map[string]func(f *fakeBatchMail){
		"an error":              func(f *fakeBatchMail) { f.listErr = errors.New("Apple Mail timed out (-1712)") },
		"a word":                func(f *fakeBatchMail) { f.listOut = raw("101,abc,103") },
		"an empty entry":        func(f *fakeBatchMail) { f.listOut = raw("101,,103") },
		"zero":                  func(f *fakeBatchMail) { f.listOut = raw("101,0") },
		"a negative number":     func(f *fakeBatchMail) { f.listOut = raw("101,-5") },
		"a fraction":            func(f *fakeBatchMail) { f.listOut = raw("101,1.5") },
		"spaces for commas":     func(f *fakeBatchMail) { f.listOut = raw("101 102 103") },
		"a number too big":      func(f *fakeBatchMail) { f.listOut = raw("101,99999999999999999999") },
		"an error text":         func(f *fakeBatchMail) { f.listOut = raw("missing value") },
		"a trailing comma":      func(f *fakeBatchMail) { f.listOut = raw("101,102,") },
		"a plus sign":           func(f *fakeBatchMail) { f.listOut = raw("101,+102") },
		"a leading zero number": func(f *fakeBatchMail) { f.listOut = raw("101,0102") },
	} {
		fx := newGmailFixture(t)
		set(fx.m)
		p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
		var r BatchRefusal
		if !errors.As(err, &r) || !strings.Contains(r.Msg, "inbox") || p.Count != 0 || p.ID != "" {
			t.Errorf("%s at propose: count %d id %q err %v", name, p.Count, p.ID, err)
		}
	}

	// An empty list is an empty inbox: it selects nothing, and never means no check.
	fx := newGmailFixture(t)
	fx.m.listOut = raw("\n")
	p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Count != 0 || p.ArchivedCount != 6 || p.ID != "" {
		t.Fatalf("empty list: count %d archived %d id %q err %v", p.Count, p.ArchivedCount, p.ID, err)
	}

	// At run: the listing fails after a good proposal. No window, no mail script.
	fx = newGmailFixture(t)
	p, _ = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	fx.m.listErr = errors.New("Apple Mail timed out (-1712)")
	_, err = fx.b.Run(ctx, p.ID)
	wantRefusal(t, err, "inbox")
	if len(fx.dialogs) != 0 {
		t.Fatal("a window was shown with no inbox list")
	}

	// Inside the run: a chunk script that fails stops the batch, and nothing moves.
	fx = newGmailFixture(t)
	p, _ = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	fx.m.result = func(script string) (string, error) {
		if strings.Contains(script, "-- look only") {
			return allDone(script), nil
		}
		return "", errors.New("Apple Mail refused the script")
	}
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil || rec.Done != 0 {
		t.Fatalf("%+v %v", rec, err)
	}
	for _, it := range rec.Items {
		if it.Status != "not_run" {
			t.Errorf("email %s is %q", it.ID, it.Status)
		}
	}
}

// ---- C4: the check is inside the chunk script, before the action

func TestBatchLabelScriptsCheckInsideTheChunk(t *testing.T) {
	items := []BatchItem{{ID: "101"}, {ID: "102"}}
	for _, c := range []struct {
		action BatchAction
		target string
		act    string
	}{
		{batchLook, "", "-- look only"}, {BatchTrash, "Trash", "move cand to targetBox"}, {BatchMove, "Shop", "move cand to targetBox"},
		{BatchRead, "", "set read status of cand to true"}, {BatchUnread, "", "set read status of cand to false"},
	} {
		s, err := buildBatchScriptFor(c.action, "Google", "INBOX", c.target, scriptOpts{inboxGuard: true}, items)
		if err != nil {
			t.Fatal(err)
		}
		list := strings.Index(s, "set inboxIds to id of every message of srcBox")
		src := strings.Index(s, "set srcBox to")
		loop := strings.Index(s, "repeat with idItem in idList")
		guard := strings.Index(s, "idNum is in inboxIds")
		act := strings.Index(s, c.act)
		if src < 0 || list < src || loop < list {
			t.Errorf("%s: the inbox list must be taken after srcBox is set and before the loop (src %d list %d loop %d)", c.action, src, list, loop)
		}
		if guard < loop || act < guard {
			t.Errorf("%s: the guard must sit inside the loop and before the action (loop %d guard %d act %d)", c.action, loop, guard, act)
		}
		// Not a second script, and not Go: the listing and the guard are in this very script.
		if strings.Count(s, "tell application \"Mail\"") != 1 {
			t.Errorf("%s: more than one tell block", c.action)
		}
		plain, _ := buildBatchScript(c.action, "Google", "INBOX", c.target, items)
		if strings.Contains(plain, "inboxIds") {
			t.Errorf("%s: the inbox path script changed", c.action)
		}
	}
	// A run on the label path puts the check in every script that touches mail.
	fx := newGmailFixture(t)
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "Google", "from:shop", "", "")
	if _, err := fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	seen := 0
	for _, s := range fx.m.scripts {
		if !strings.Contains(s, "repeat with idItem in idList") {
			continue
		}
		seen++
		if !strings.Contains(s, "set inboxIds to id of every message of srcBox") || !strings.Contains(s, "idNum is in inboxIds") {
			t.Errorf("a script of the run has no inbox check:\n%s", s)
		}
	}
	if seen != 2 { // the look pass and one chunk of three emails
		t.Fatalf("%d scripts touch mail", seen)
	}
	// On an inbox-path account no script has it.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	if _, err := fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	for _, s := range fx.m.scripts {
		if strings.Contains(s, "inboxIds") {
			t.Fatalf("the inbox path changed:\n%s", s)
		}
	}
}

// ---- S1: restore on the label path checks Trash the same way

func TestBatchRestoreOnTheLabelPathChecksTrash(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	p, _ := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil || rec.Path != batchPathLabel {
		t.Fatalf("%+v %v", rec, err)
	}
	r, err := fx.b.Propose(ctx, BatchRestore, "", "", "", "")
	if err != nil || r.Path != batchPathLabel || r.Count != 3 {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := fx.b.Run(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	s := fx.m.scripts[len(fx.m.scripts)-1]
	list := strings.Index(s, "set trashIds to id of every message of srcBox")
	loop := strings.Index(s, "repeat with pairItem in idList")
	if list < 0 || loop < list || strings.Count(s, "is in trashIds") < 2 {
		t.Fatalf("restore on the label path has no Trash check:\n%s", s)
	}
	if strings.Contains(s, "inboxIds") {
		t.Fatal("a restore must check Trash, not the inbox")
	}
	// An inbox-path batch restores as before.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	fx.b.Run(ctx, p.ID)
	fx.m.inbox = nil
	r, _ = fx.b.Propose(ctx, BatchRestore, "", "", "", "")
	fx.b.Run(ctx, r.ID)
	if strings.Contains(fx.m.scripts[len(fx.m.scripts)-1], "trashIds") {
		t.Fatal("the inbox path restore changed")
	}
}

// ---- C6: the window tells the truth at trash time

func TestBatchLabelPathTrashWindowSaysWhatGmailDoes(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	p, _ := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if _, err := fx.b.Run(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	text := fx.dialogs[0].Text
	for _, want := range []string{"Gmail removes their labels in Trash; a restore puts them back in the inbox only.", "Account: Google, inbox only"} {
		if !strings.Contains(text, want) {
			t.Errorf("the window lacks %q:\n%s", want, text)
		}
	}
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	fx.b.Run(ctx, p.ID)
	if strings.Contains(fx.dialogs[0].Text, "Gmail removes") {
		t.Error("the Gmail sentence is in the window of an iCloud batch")
	}
}

// ---- every script compiles

func TestBatchGmailScriptsCompile(t *testing.T) {
	if os.Getenv("APPLE_MAIL_TEST_OSACOMPILE") != "1" {
		t.Skip("set APPLE_MAIL_TEST_OSACOMPILE=1 to compile the scripts with osacompile")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	items := []BatchItem{{ID: "12", MessageID: "a@x.example"}, {ID: "13", MessageID: "b@x.example"}}
	scripts := map[string]string{}
	for _, a := range []BatchAction{batchLook, BatchTrash, BatchMove, BatchRead, BatchUnread, BatchRestore} {
		for _, guard := range []bool{false, true} {
			source, target := "INBOX", "Deleted Messages"
			if a == BatchRestore {
				source, target = target, source
			}
			s, err := buildBatchScriptFor(a, "Google", source, target, scriptOpts{inboxGuard: guard}, items)
			if err != nil {
				t.Fatal(err)
			}
			scripts[fmt.Sprintf("%s-guard-%v", a, guard)] = s
		}
	}
	list, err := buildInboxListScript(`Goo"gle`)
	if err != nil {
		t.Fatal(err)
	}
	scripts["list"] = list
	mk, err := buildCreateFolderScript("Google", `Invoices "2025"`)
	if err != nil {
		t.Fatal(err)
	}
	scripts["create"] = mk
	for name, s := range scripts {
		src := filepath.Join(dir, name+".applescript")
		if err := os.WriteFile(src, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(dir, name+".scpt"), src).CombinedOutput(); err != nil {
			t.Errorf("%s does not compile: %s", name, out)
		}
	}
}

func TestBatchInboxListScript(t *testing.T) {
	s, err := buildInboxListScript(`Goo"gle`)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{inboxListMarker, `set accountName to "Goo\"gle"`, `id of every message of mailbox "INBOX" of account accountName`} {
		if !strings.Contains(s, part) {
			t.Errorf("the listing script lacks %q", part)
		}
	}
	for _, bad := range []string{"a\nb", ""} {
		if _, err := buildInboxListScript(bad); err == nil {
			t.Errorf("a listing script was made for the account %q", bad)
		}
	}
	for _, word := range []string{"move ", "delete", "erase", "set read status", "make new"} {
		if strings.Contains(s, word) {
			t.Errorf("the listing script has %q: it must only read", word)
		}
	}
}

// ---- a new folder is made by its own script, once, before the first move

func TestBatchCreatesTheFolderBeforeTheFirstMoveAndLogsIt(t *testing.T) {
	ctx := context.Background()
	fx := newBatchFixture(t)
	p, err := fx.proposeCreate(t, "Invoices 2025")
	if err != nil {
		t.Fatal(err)
	}
	// A no: no script of any kind, so nothing is created.
	fx.confirm = false
	if _, err := fx.b.Run(ctx, p.ID); err == nil {
		t.Fatal("ran without a yes")
	}
	if len(fx.m.scripts) != 0 {
		t.Fatalf("%d scripts ran after a no", len(fx.m.scripts))
	}
	// A yes: the window says it, no script ran before it.
	fx.now = fx.now.Add(11 * time.Minute) // the pause after a no
	p, err = fx.proposeCreate(t, "Invoices 2025")
	if err != nil {
		t.Fatal(err)
	}
	fx.confirm = true
	scriptsAtWindow := -1
	fx.confirmFn = func() { scriptsAtWindow = len(fx.m.scripts) }
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil || rec.Done != 3 || !rec.NewFolder || rec.FolderResult != "created" {
		t.Fatalf("%+v %v", rec, err)
	}
	if scriptsAtWindow != 0 {
		t.Fatalf("%d scripts ran before the window was answered", scriptsAtWindow)
	}
	d := fx.dialogs[len(fx.dialogs)-1]
	for _, want := range []string{"Create the folder Invoices 2025", "does not exist", "will be created", "iCloud", "New folder: a new folder named Invoices 2025"} {
		if !strings.Contains(d.Text+d.Button+d.Title, want) {
			t.Errorf("the window does not say %q:\n%s\n[%s]", want, d.Text, d.Button)
		}
	}
	// Three scripts, in this order: look, make the folder, move. Only the second makes anything.
	if len(fx.m.scripts) != 3 {
		t.Fatalf("%d scripts", len(fx.m.scripts))
	}
	look, mk, move := fx.m.scripts[0], fx.m.scripts[1], fx.m.scripts[2]
	if !strings.Contains(look, "-- look only") || !strings.Contains(mk, createFolderMarker) || !strings.Contains(move, "move cand to targetBox") {
		t.Fatalf("order of scripts: look %v make %v move %v", strings.Contains(look, "-- look only"), strings.Contains(mk, createFolderMarker), strings.Contains(move, "move cand"))
	}
	if !strings.Contains(mk, "make new mailbox with properties {name:targetName} at acc") || strings.Contains(mk, "move cand") {
		t.Errorf("make script:\n%s", mk)
	}
	for _, s := range []string{look, move} {
		if strings.Contains(s, "make new mailbox") {
			t.Errorf("a script that is not the folder script makes a folder:\n%s", s)
		}
	}
	for _, s := range fx.m.scripts {
		if strings.Contains(s, "delete") || strings.Contains(s, "erase") {
			t.Errorf("a script deletes:\n%s", s)
		}
	}
	// The log has it: a line before the move (the intent) and one after (what happened).
	raw, err := os.ReadFile(fx.b.logPath())
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"new_folder":true`) || strings.Contains(lines[0], "folder_result") || !strings.Contains(lines[1], `"folder_result":"created"`) {
		t.Fatalf("log lines: %q", lines)
	}
}

func TestBatchMovesNothingWhenTheFolderCannotBeMade(t *testing.T) {
	ctx := context.Background()
	for name, set := range map[string]func(m *fakeBatchMail){
		"an error":          func(m *fakeBatchMail) { m.createErr = errors.New("Apple Mail refused") },
		"no answer":         func(m *fakeBatchMail) { m.createErr = fmt.Errorf("%w: timed out", ErrMailUnsure) },
		"an odd answer":     func(m *fakeBatchMail) { m.createOut = "something else" },
		"an empty answer":   func(m *fakeBatchMail) { m.createOut = " " },
		"another folder id": func(m *fakeBatchMail) { m.createOut = "created, then moved" },
	} {
		fx := newBatchFixture(t)
		p, err := fx.proposeCreate(t, "Invoices 2025")
		if err != nil {
			t.Fatal(err)
		}
		set(fx.m)
		rec, err := fx.b.Run(ctx, p.ID)
		if err != nil || rec.Done != 0 || rec.FolderResult == "created" || rec.FolderResult == "" {
			t.Errorf("%s: %+v %v", name, rec, err)
		}
		for _, it := range rec.Items {
			if it.Status != "not_run" {
				t.Errorf("%s: email %s is %q", name, it.ID, it.Status)
			}
		}
		for _, s := range fx.m.scripts {
			if strings.Contains(s, "move cand") {
				t.Errorf("%s: a move ran after the folder could not be made", name)
			}
		}
	}
	// The folder appeared a moment ago: it is used, and the log says it existed.
	fx := newBatchFixture(t)
	p, _ := fx.proposeCreate(t, "Invoices 2025")
	fx.m.createOut = "existed"
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil || rec.Done != 3 || rec.FolderResult != "existed" {
		t.Fatalf("%+v %v", rec, err)
	}
}

func TestBatchCreateFolderScript(t *testing.T) {
	s, err := buildCreateFolderScript("iCloud", `Fol"der\`)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{createFolderMarker, `set accountName to "iCloud"`, `set targetName to "Fol\"der\\"`,
		"make new mailbox with properties {name:targetName} at acc", `error "target_mailbox_not_found"`} {
		if !strings.Contains(s, part) {
			t.Errorf("script lacks %q", part)
		}
	}
	for _, word := range []string{"delete", "erase", "move cand", "read status"} {
		if strings.Contains(s, word) {
			t.Errorf("the folder script has %q", word)
		}
	}
	for _, bad := range [][2]string{{"", "F"}, {"iCloud", ""}, {"i\nCloud", "F"}, {"iCloud", "F\nG"}} {
		if _, err := buildCreateFolderScript(bad[0], bad[1]); err == nil {
			t.Errorf("a folder script was made for %q %q", bad[0], bad[1])
		}
	}
}

// A '/' makes a nested Gmail label or an IMAP sub-folder. This tool makes top
// level folders only, so it refuses the name: it never guesses a parent.
func TestBatchNewFolderRefusesASlashAndSpecialPrefixes(t *testing.T) {
	for _, bad := range []string{
		"a/b", "/a", "a/", "[Gmail]/Mine", "Parent/Child", `a\b`,
		"[Gmail] Mine", "[gmail]x", "[Google Mail]", "[Google Mail] Mine", " [Gmail]x",
		"Lixo Eletrónico 2", "Indesejados", "Junk E-mail", "Junk Mail", "Spam 2025", "Courrier indésirable", "Werbung",
		"Deleted", "Trash 2", "Papierkorb", "Sent Messages", "Sent", "Drafts", "Outbox", "Rascunhos", "Lixeira",
	} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, bad); err == nil {
			t.Errorf("the folder name %q was accepted: %+v", bad, p)
		}
	}
	// A slash is refused with its own reason.
	fx := newBatchFixture(t)
	_, err := fx.proposeCreate(t, "Parent/Child")
	wantRefusal(t, err, "path separator")
	for _, good := range []string{"Invoices 2025", "Receipts", "Gmail receipts", "Travel (2025)"} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, good); err != nil || !p.NewFolder {
			t.Errorf("the folder name %q was refused: %v", good, err)
		}
	}
}
