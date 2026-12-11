package mail

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Every address, name and subject in this file is made up.

var batchNow = time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)

type fakeBatchMail struct {
	inbox    []MessageSummary // the inbox of the account "iCloud"
	sentTo   map[string]bool  // addresses the owner has written to
	bulk     map[string]bool  // refs whose source carries a newsletter marker
	boxes    []string         // folder names of the account
	scripts  []string         // every script that was run
	result   func(script string) (string, error)
	notes    []string
	searches int
	engine   string
	index    []Mailbox // what the index lists; nil = the usual folders of both accounts
	indexErr error
	unscoped int // searches for a recipient that were not scoped to one folder
	// Where the mail the owner sent really is, per account ("" = the account
	// never sent any). Nil = iCloud in "Sent Messages", Google in All Mail
	// (as Gmail keeps it: its Sent Mail folder holds nothing of its own).
	sentIn map[string]string
	ownErr error // what a search for the owner's own mail answers
	// ownSlow is what such a search answers when it has no date window: the
	// whole-folder search that can outlast the broker's time limit.
	ownSlow error

	// Google as Gmail keeps it (Gmail option B): every message once, in All
	// Mail; the inbox is a label that only Mail's own listing knows.
	gmail       []MessageSummary // what the index returns for a search of Google's All Mail
	googleInbox []int            // the ids Mail lists as the INBOX of Google
	listOut     *string          // when set, what the inbox listing answers, raw
	listErr     error            // when set, what the inbox listing fails with
	queries     []SearchQuery    // every search that was asked
	createOut   string           // what the folder-making script answers (default: created)
	createErr   error
}

func (f *fakeBatchMail) sentPlace(account string) string {
	if f.sentIn != nil {
		return f.sentIn[account]
	}
	return map[string]string{"iCloud": "Sent Messages", "Google": "[Gmail]/All Mail"}[account]
}

func usualIndex() []Mailbox {
	return []Mailbox{
		{Account: "iCloud", Name: "INBOX"}, {Account: "iCloud", Name: "Sent Messages"},
		{Account: "Google", Name: "INBOX"}, {Account: "Google", Name: "[Gmail]/Sent Mail"}, {Account: "Google", Name: "[Gmail]/All Mail"},
		{Account: "Google", Name: "Projects"},
	}
}

func (f *fakeBatchMail) IndexMailboxes(ctx context.Context) ([]Mailbox, error) {
	if f.indexErr != nil {
		return nil, f.indexErr
	}
	if f.index != nil {
		return f.index, nil
	}
	return usualIndex(), nil
}

func (f *fakeBatchMail) SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error) {
	f.searches++
	f.queries = append(f.queries, q)
	engine := f.engine
	if engine == "" {
		engine = "index"
	}
	if q.To != "" {
		res := SearchResult{Engine: engine}
		if !q.MailboxExact || q.Mailbox == "" {
			// Every folder at once: the index would report a labelled Gmail
			// copy under its label, so this path proves nothing. Count it.
			f.unscoped++
			return res, nil
		}
		// The owner wrote to this address from Google. Gmail keeps that mail in
		// All Mail only: asking its Sent Mail folder finds nothing.
		if f.sentTo[q.To] && q.Mailbox == f.sentPlace("Google") {
			res.Messages = []MessageSummary{{ID: "mref:Google:Projects:9", Mailbox: "Projects", Account: "Google"}}
		}
		return res, nil
	}
	if strings.HasPrefix(q.SenderContains, "owner@") {
		// A search for the owner's own mail in one account.
		if f.ownErr != nil {
			return SearchResult{}, f.ownErr
		}
		if f.ownSlow != nil && q.DateFrom == nil {
			return SearchResult{}, f.ownSlow
		}
		res := SearchResult{Engine: engine}
		place := f.sentPlace(q.Account)
		if place != "" && (q.Mailbox == "" || q.Mailbox == place) {
			res.Messages = []MessageSummary{{ID: "mref:" + q.Account + ":x:8", Mailbox: place, Account: q.Account}}
		}
		return res, nil
	}
	if q.Account == "Google" && q.MailboxExact && strings.HasSuffix(strings.ToLower(q.Mailbox), "/all mail") && f.gmail != nil {
		// The index is asked for All Mail only, newest first or oldest first.
		var hits []MessageSummary
		for _, m := range f.gmail {
			if q.SenderContains != "" && !strings.Contains(strings.ToLower(m.Sender), strings.ToLower(q.SenderContains)) {
				continue
			}
			hits = append(hits, m)
		}
		sort.SliceStable(hits, func(i, j int) bool {
			if q.Ascending {
				return hits[i].Date.Before(hits[j].Date)
			}
			return hits[i].Date.After(hits[j].Date)
		})
		res := SearchResult{Engine: engine}
		if q.Offset < len(hits) {
			end := min(q.Offset+q.Limit, len(hits))
			res.Messages = hits[q.Offset:end]
			res.More = end < len(hits)
		}
		return res, nil
	}
	var hits []MessageSummary
	for _, m := range f.inbox {
		if q.SenderContains != "" && !strings.Contains(strings.ToLower(m.Sender), strings.ToLower(q.SenderContains)) {
			continue
		}
		hits = append(hits, m)
	}
	res := SearchResult{Engine: engine}
	if q.Offset < len(hits) {
		end := min(q.Offset+q.Limit, len(hits))
		res.Messages = hits[q.Offset:end]
		res.More = end < len(hits)
	}
	return res, nil
}

func (f *fakeBatchMail) GetMessageUncut(ctx context.Context, id string, body bool) (Message, error) {
	return Message{ID: id, FromBroker: true, Bulk: f.bulk[id]}, nil
}

func (f *fakeBatchMail) ListMailboxes(ctx context.Context, account string) ([]Mailbox, error) {
	var out []Mailbox
	for _, n := range f.boxes {
		out = append(out, Mailbox{Account: account, Name: n})
	}
	return out, nil
}

func (f *fakeBatchMail) RunBatchScript(ctx context.Context, script string) (string, error) {
	f.scripts = append(f.scripts, script)
	if strings.Contains(script, inboxListMarker) {
		if f.listErr != nil {
			return "", f.listErr
		}
		if f.listOut != nil {
			return *f.listOut, nil
		}
		ids := make([]string, len(f.googleInbox))
		for i, id := range f.googleInbox {
			ids[i] = strconv.Itoa(id)
		}
		return strings.Join(ids, ",") + "\n", nil
	}
	if strings.Contains(script, createFolderMarker) {
		if f.createOut != "" || f.createErr != nil {
			return f.createOut, f.createErr
		}
		return "created\n", nil
	}
	if f.result != nil {
		return f.result(script)
	}
	return allDone(script), nil
}

func (f *fakeBatchMail) NoteBatch(action string, fields map[string]any) {
	f.notes = append(f.notes, action)
}

// allDone answers a batch script as Mail would when every email was there.
func allDone(script string) string {
	var out strings.Builder
	line := ""
	for _, l := range strings.Split(script, "\n") {
		if strings.HasPrefix(l, "set idList to {") {
			line = strings.TrimSuffix(strings.TrimPrefix(l, "set idList to {"), "}")
		}
	}
	for _, part := range strings.Split(line, ", ") {
		id := strings.Trim(part, "{}")
		if strings.HasPrefix(part, "\"") || id == "" {
			continue // the Message-ID half of a restore pair
		}
		fmt.Fprintf(&out, "%s\x1fdone\x1fmid-%s@x.example\x1e", id, id)
	}
	return out.String()
}

func newsletter(n int, age time.Duration) MessageSummary {
	return MessageSummary{
		ID: fmt.Sprintf("mref:iCloud:INBOX:%d", n), Subject: fmt.Sprintf("Offers of week %d", n),
		Sender: "Shop News <news@shop.example>", Date: batchNow.Add(-age), Mailbox: "INBOX", Account: "iCloud", Read: true,
	}
}

type batchFixture struct {
	b       *Batcher
	m       *fakeBatchMail
	confirm bool
	dialogs []BatchDialog
	gateErr error
	// gateCalls counts the gate's questions; the call number gateFailAt (when
	// not 0) gets a no, and every other call the usual answer.
	gateCalls  int
	gateFailAt int
	now        time.Time
	confirmFn  func()
}

func newBatchFixture(t *testing.T) *batchFixture {
	t.Helper()
	t.Setenv(NoScriptsEnv, "") // a run of the tests with it set must not change what they prove
	fx := &batchFixture{confirm: true, now: batchNow}
	fx.m = &fakeBatchMail{
		sentTo: map[string]bool{},
		bulk:   map[string]bool{},
		boxes:  []string{"INBOX", "Deleted Messages", "Junk", "Sent Messages", "Newsletters"},
	}
	for i := 1; i <= 3; i++ {
		m := newsletter(i, time.Duration(i)*100*time.Hour)
		fx.m.inbox = append(fx.m.inbox, m)
		fx.m.bulk[m.ID] = true
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	fx.b = &Batcher{
		Mail: fx.m,
		Accounts: func(context.Context) ([]AccountInfo, error) {
			return []AccountInfo{
				{ID: "a1", Name: "iCloud", Addresses: []string{"owner@icloud.example"}, Enabled: true},
				{ID: "a2", Name: "Google", Addresses: []string{"owner@gmail.example"}, Enabled: true},
			}, nil
		},
		Gate: func(context.Context) error {
			fx.gateCalls++
			if fx.gateFailAt != 0 && fx.gateCalls == fx.gateFailAt {
				return ErrGateRefused{Channel: BatchChannel, Reason: "no answer within 8s"}
			}
			return fx.gateErr
		},
		Confirm: func(ctx context.Context, d BatchDialog) (bool, error) {
			fx.dialogs = append(fx.dialogs, d)
			if fx.confirmFn != nil {
				fx.confirmFn()
			}
			return fx.confirm, nil
		},
		Dir: filepath.Join(dir, "batches"),
		Now: func() time.Time { return fx.now },
	}
	return fx
}

func wantRefusal(t *testing.T, err error, part string) {
	t.Helper()
	var r BatchRefusal
	if !errors.As(err, &r) {
		t.Fatalf("want a refusal with %q, got %v", part, err)
	}
	if !strings.Contains(r.Msg, part) {
		t.Fatalf("refusal %q does not say %q", r.Msg, part)
	}
}

// Acceptance 1: propose newsletters, confirm, run: they go to Trash, the
// count matches and the log has the batch with every email.
func TestBatchTrashProposeConfirmRun(t *testing.T) {
	fx := newBatchFixture(t)
	p, err := fx.b.Propose(context.Background(), BatchTrash, "icloud", "from:shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Count != 3 || p.ID == "" || p.Target != "Deleted Messages" || p.Account != "iCloud" {
		t.Fatalf("proposal: %+v", p)
	}
	if len(fx.m.scripts) != 0 {
		t.Fatal("propose ran a script")
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Done != 3 || rec.Count != 3 || rec.State != "finished" || rec.Unsure {
		t.Fatalf("record: %+v", rec)
	}
	if len(fx.dialogs) != 1 || fx.dialogs[0].Button != "Move 3 to Trash" || !strings.Contains(fx.dialogs[0].Text, "Account: iCloud, inbox only") {
		t.Fatalf("dialog: %+v", fx.dialogs)
	}
	// Two passes: look (changes nothing), then move.
	if len(fx.m.scripts) != 2 || strings.Contains(fx.m.scripts[0], "move cand") || strings.Contains(fx.m.scripts[0], "set read status") ||
		!strings.Contains(fx.m.scripts[1], `set targetName to "Deleted Messages"`) || !strings.Contains(fx.m.scripts[1], "move cand to targetBox") {
		t.Fatalf("scripts: %v", fx.m.scripts)
	}
	log, err := fx.b.Log(0)
	if err != nil || len(log) != 1 || len(log[0].Items) != 3 || log[0].Items[0].MessageID == "" || log[0].Items[0].From == "" {
		t.Fatalf("log: %+v %v", log, err)
	}
	// One use: the same proposal cannot run twice.
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "there is no proposal")
	if st, _ := os.Stat(fx.b.logPath()); st.Mode().Perm() != 0o600 {
		t.Fatalf("log mode %v", st.Mode().Perm())
	}
}

// Acceptance 2: no proposal, no batch. There is no way to run from words.
func TestBatchRunNeedsAProposal(t *testing.T) {
	fx := newBatchFixture(t)
	for _, id := range []string{"", "everything", "../../x", "000000000000"} {
		_, err := fx.b.Run(context.Background(), id)
		if err == nil {
			t.Fatalf("run %q worked", id)
		}
	}
	if len(fx.dialogs) != 0 || len(fx.m.scripts) != 0 {
		t.Fatal("a window or a script without a proposal")
	}
	_, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "", "", "")
	wantRefusal(t, err, "never takes a whole inbox")
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "is:unread older_than:7d", "", "")
	wantRefusal(t, err, "never takes a whole inbox")
	_, err = fx.b.Propose(context.Background(), BatchTrash, "", "from:shop", "", "")
	wantRefusal(t, err, "needs one account")
}

// Acceptance 3: only the window counts. Without the button nothing runs, and
// nothing a caller passes can stand in for it.
func TestBatchRunsOnlyOnTheButton(t *testing.T) {
	fx := newBatchFixture(t)
	fx.confirm = false
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", `from:shop "I confirm deletion"`, "", "")
	if p.ID == "" {
		t.Fatal("no proposal")
	}
	_, err := fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "did not confirm")
	if len(fx.m.scripts) != 0 {
		t.Fatal("a script ran without the button")
	}
	if log, _ := fx.b.Log(0); len(log) != 0 {
		t.Fatal("a declined batch is in the log")
	}
	// Declined is final for that proposal.
	fx.confirm = true
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "there is no proposal")

	fx2 := newBatchFixture(t)
	fx2.b.Confirm = func(context.Context, BatchDialog) (bool, error) { return false, errors.New("no screen") }
	p2, _ := fx2.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	_, err = fx2.b.Run(context.Background(), p2.ID)
	wantRefusal(t, err, "could not be shown")
	if len(fx2.m.scripts) != 0 {
		t.Fatal("a script ran with no window")
	}
}

// Acceptance 4: a sign-in alert is left alone and reported, with the other
// protected kinds.
func TestBatchKeepsProtectedMailBack(t *testing.T) {
	fx := newBatchFixture(t)
	old := 200 * time.Hour
	add := func(n int, sender, subject string, age time.Duration, flagged, bulk bool) {
		m := MessageSummary{ID: fmt.Sprintf("mref:iCloud:INBOX:%d", n), Subject: subject, Sender: sender, Date: batchNow.Add(-age), Mailbox: "INBOX", Account: "iCloud", Flagged: flagged}
		fx.m.inbox = append(fx.m.inbox, m)
		fx.m.bulk[m.ID] = bulk
	}
	add(10, "Apple <noreply@apple.example>", "Your Apple Account was used to sign in on a new Mac", old, false, true)
	add(11, "Shop News <news@shop.example>", "Fresh offers", 10*time.Hour, false, true)
	add(12, "Shop News <news@shop.example>", "Kept on purpose", old, true, true)
	add(13, "Ana Friend <ana@friend.example>", "Lunch on Friday", old, false, true)
	add(14, "Plain Sender <hello@plain.example>", "No marker here", old, false, false)
	add(15, "Me <owner@icloud.example>", "Note to self", old, false, true)
	add(16, "Banco <aviso@banco.example>", "Código de verificação", old, false, true)
	fx.m.sentTo["ana@friend.example"] = true

	p, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "example", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if p.Count != 3 {
		t.Fatalf("count %d, want the 3 newsletters: %+v", p.Count, p.Items)
	}
	why := map[string]string{}
	for _, k := range p.Kept {
		why[k.ID] = k.Reason
	}
	for id, part := range map[string]string{
		"10": "security or sign-in", "11": "younger than 48 hours", "12": "flagged", "13": "written to this sender",
		"14": "no newsletter marker", "15": "your own addresses", "16": "security or sign-in",
	} {
		if !strings.Contains(why[id], part) {
			t.Errorf("email %s: reason %q, want %q", id, why[id], part)
		}
	}
	if p.KeptCount != 7 {
		t.Fatalf("kept %d", p.KeptCount)
	}
	// Run selects again: the protected mail is not in the script either.
	if _, err := fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.m.scripts[0], "set idList to {1, 2, 3}\n") {
		t.Fatalf("script ids: %s", fx.m.scripts[0])
	}
	if !strings.Contains(fx.dialogs[0].Text, "Left alone: 7") {
		t.Fatalf("dialog: %s", fx.dialogs[0].Text)
	}
}

// A move (and a mark) is reversible, so it takes any
// unflagged inbox mail: recent mail, mail from people the owner writes to,
// the owner's own mail and notices included. Only flagged mail stays.
func TestBatchMoveTakesPersonalAndRecentMail(t *testing.T) {
	fx := newBatchFixture(t)
	old := 200 * time.Hour
	add := func(n int, sender, subject string, age time.Duration, flagged bool) {
		m := MessageSummary{ID: fmt.Sprintf("mref:iCloud:INBOX:%d", n), Subject: subject, Sender: sender, Date: batchNow.Add(-age), Mailbox: "INBOX", Account: "iCloud", Flagged: flagged}
		fx.m.inbox = append(fx.m.inbox, m)
	}
	add(11, "Shop News <news@shop.example>", "Fresh offers", 10*time.Hour, false)
	add(12, "Shop News <news@shop.example>", "Kept on purpose", old, true)
	add(13, "Ana Friend <ana@friend.example>", "Lunch on Friday", old, false)
	add(15, "Me <owner@icloud.example>", "Note to self", old, false)
	add(16, "Banco <aviso@banco.example>", "Código de verificação", old, false)
	fx.m.sentTo["ana@friend.example"] = true

	for _, action := range []BatchAction{BatchMove, BatchRead} {
		target := ""
		if action == BatchMove {
			target = "Newsletters"
		}
		p, err := fx.b.Propose(context.Background(), action, "iCloud", "example", target, "")
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		if p.KeptCount != 1 || p.Kept[0].ID != "12" || !strings.Contains(p.Kept[0].Reason, "flagged") {
			t.Fatalf("%s: only the flagged email may stay: %+v", action, p.Kept)
		}
		if p.Count != 7 {
			t.Fatalf("%s: count %d, want 7: %+v", action, p.Count, p.Items)
		}
	}
}

// Marking and filing need no newsletter marker, but keep the same protected
// kinds back.
func TestBatchMoveAndMarkRules(t *testing.T) {
	fx := newBatchFixture(t)
	fx.m.bulk = map[string]bool{}
	p, err := fx.b.Propose(context.Background(), BatchMove, "iCloud", "from:shop", "Newsletters", "")
	if err != nil || p.Count != 3 || p.Target != "Newsletters" {
		t.Fatalf("%+v %v", p, err)
	}
	for _, bad := range []string{"", "Deleted Messages", "Junk", "Sent Messages", "INBOX", "No Such Folder", "Trash"} {
		if _, err := fx.b.Propose(context.Background(), BatchMove, "iCloud", "from:shop", bad, ""); err == nil {
			t.Errorf("move to %q was proposed", bad)
		}
	}
	p, err = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 3 {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.m.scripts[1], "set read status of cand to true") || strings.Contains(fx.m.scripts[1], "move cand") {
		t.Fatalf("script: %s", fx.m.scripts[1])
	}
	if _, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "Newsletters", ""); err == nil {
		t.Error("trash with a folder was proposed")
	}
	if _, err := fx.b.Propose(context.Background(), "erase", "iCloud", "from:shop", "", ""); err == nil {
		t.Error("an unknown action was proposed")
	}
}

// Acceptance 5: the matching set changed since the proposal: refused.
func TestBatchRefusesWhenTheSetChanged(t *testing.T) {
	fx := newBatchFixture(t)
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	m := newsletter(4, 90*time.Hour)
	fx.m.inbox = append(fx.m.inbox, m)
	fx.m.bulk[m.ID] = true
	_, err := fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal (3 then, 4 now)")
	if len(fx.dialogs) != 0 || len(fx.m.scripts) != 0 {
		t.Fatal("a window or a script after the set changed")
	}

	// The same count with another email is also a change.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.inbox[0] = newsletter(9, 300*time.Hour)
	fx.m.bulk[fx.m.inbox[0].ID] = true
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal")

	// A proposal file changed by hand cannot add an email: run selects again.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	p.Items = append(p.Items, BatchItem{ID: "777"})
	if err := fx.b.saveProposal(p); err != nil {
		t.Fatal(err)
	}
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal")

	// Too old.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.now = batchNow.Add(16 * time.Minute)
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "older than 15 minutes")
}

// Acceptance 6: the last Trash batch is put back, found by Message-ID.
func TestBatchRestore(t *testing.T) {
	fx := newBatchFixture(t)
	_, err := fx.b.Propose(context.Background(), BatchRestore, "", "", "", "")
	wantRefusal(t, err, "no Trash batch")
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil {
		t.Fatal(err)
	}
	fx.m.inbox = nil // they are in Trash now
	r, err := fx.b.Propose(context.Background(), BatchRestore, "", "", "", "")
	if err != nil || r.Count != 3 || r.RestoreOf != rec.ID || r.Account != "iCloud" {
		t.Fatalf("%+v %v", r, err)
	}
	back, err := fx.b.Run(context.Background(), r.ID)
	if err != nil || back.Done != 3 || back.RestoreOf != rec.ID || back.Target != "INBOX" {
		t.Fatalf("%+v %v", back, err)
	}
	s := fx.m.scripts[len(fx.m.scripts)-1]
	for _, part := range []string{`set sourceName to "Deleted Messages"`, `set targetName to "INBOX"`, `{3, "mid-3@x.example"}`, "whose message id is midText"} {
		if !strings.Contains(s, part) {
			t.Errorf("restore script lacks %q", part)
		}
	}
	if fx.dialogs[len(fx.dialogs)-1].Button != "Put 3 back" {
		t.Fatalf("dialog: %+v", fx.dialogs[len(fx.dialogs)-1])
	}
	// Restored once: there is nothing left to restore by default.
	_, err = fx.b.Propose(context.Background(), BatchRestore, "", "", "", "")
	wantRefusal(t, err, "no Trash batch")
	_, err = fx.b.Propose(context.Background(), BatchRestore, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "restore takes only a batch id")
}

func TestBatchLimits(t *testing.T) {
	// More than 500 match: the batch holds 500 and says so.
	fx := newBatchFixture(t)
	fx.m.inbox = nil
	for i := 1; i <= 620; i++ {
		m := newsletter(i, time.Duration(100+i)*time.Hour)
		fx.m.inbox = append(fx.m.inbox, m)
		fx.m.bulk[m.ID] = true
	}
	p, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 500 || !p.More || len(p.Sample) != 10 {
		t.Fatalf("count %d more %v sample %d err %v", p.Count, p.More, len(p.Sample), err)
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || rec.Done != 500 || len(fx.m.scripts) != 40 {
		t.Fatalf("done %d scripts %d err %v", rec.Done, len(fx.m.scripts), err)
	}
	// The daily limit counts what batches did in the last 24 hours.
	for i := 0; i < 3; i++ {
		fx.m.inbox = fx.m.inbox[:500]
		p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
		if _, err = fx.b.Run(context.Background(), p.ID); err != nil {
			t.Fatal(err)
		}
	}
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "the limit is 2000")
	fx.now = batchNow.Add(25 * time.Hour)
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	if _, err = fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatalf("a day later: %v", err)
	}

	// Too many senders.
	fx = newBatchFixture(t)
	fx.m.inbox = nil
	for i := 1; i <= 21; i++ {
		m := newsletter(i, 100*time.Hour)
		m.Sender = fmt.Sprintf("List %d <list%d@many.example>", i, i)
		fx.m.inbox = append(fx.m.inbox, m)
	}
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:many", "", "")
	wantRefusal(t, err, "21 different senders")

	// One batch at a time.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	var inner error
	fx.confirmFn = func() { _, inner = fx.b.Run(context.Background(), "aaaaaaaaaaaa") }
	if _, err := fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatal(err)
	}
	wantRefusal(t, inner, "another batch is running")
}

func TestBatchGateAndSwitches(t *testing.T) {
	fx := newBatchFixture(t)
	fx.gateErr = ErrSwitchedOff{Channel: BatchChannel}
	if _, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", ""); !IsGateError(err) {
		t.Fatalf("propose with the switch off: %v", err)
	}
	if fx.m.searches != 0 {
		t.Fatal("a search with the switch off")
	}
	fx.gateErr = nil
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.gateErr = ErrSwitchedOff{Channel: BatchChannel}
	if _, err := fx.b.Run(context.Background(), p.ID); !IsGateError(err) {
		t.Fatalf("run with the switch off: %v", err)
	}
	if len(fx.dialogs) != 0 {
		t.Fatal("a window with the switch off")
	}

	// A background run cannot confirm.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	t.Setenv(NoScriptsEnv, "1")
	_, err := fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "cannot be confirmed")
	t.Setenv(NoScriptsEnv, "")

	// The slow engine cannot select a batch.
	fx = newBatchFixture(t)
	fx.m.engine = "mail"
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "mail index is not available")

	// The switch goes off in the middle: the rest does not run.
	fx = newBatchFixture(t)
	for i := 4; i <= 60; i++ {
		m := newsletter(i, time.Duration(100+i)*time.Hour)
		fx.m.inbox = append(fx.m.inbox, m)
		fx.m.bulk[m.ID] = true
	}
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(s string) (string, error) {
		if strings.Contains(s, "move cand to targetBox") {
			fx.gateErr = ErrSwitchedOff{Channel: BatchChannel}
		}
		return allDone(s), nil
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || rec.Done != 25 || len(fx.m.scripts) != 4 || rec.Items[59].Status != "not_run" {
		t.Fatalf("done %d scripts %d last %q err %v", rec.Done, len(fx.m.scripts), rec.Items[59].Status, err)
	}
}

func TestBatchUnsureAndMissing(t *testing.T) {
	fx := newBatchFixture(t)
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(s string) (string, error) {
		if strings.Contains(s, "move cand to targetBox") {
			return "", ErrMailUnsure
		}
		return allDone(s), nil
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || !rec.Unsure || rec.Done != 0 || rec.Items[0].Status != "unsure" || rec.Items[0].MessageID == "" {
		t.Fatalf("%+v %v", rec, err)
	}
	// Unsure emails count against the day, and can be put back: their
	// Message-IDs were noted before anything moved.
	if n, _ := fx.b.doneSince(batchNow.Add(-time.Hour)); n != 3 {
		t.Fatalf("unsure batch counted %d", n)
	}
	fx.m.result = nil
	r, err := fx.b.Propose(context.Background(), BatchRestore, "", "", "", "")
	if err != nil || r.Count != 3 || r.RestoreOf != rec.ID {
		t.Fatalf("restore of an unsure batch: %+v %v", r, err)
	}

	// Mail does not answer in the first pass: nothing was changed, nothing is logged.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(string) (string, error) { return "", ErrMailUnsure }
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "Nothing was done")
	if log, _ := fx.b.Log(0); len(log) != 0 || len(fx.m.scripts) != 1 {
		t.Fatalf("log %d scripts %d", len(log), len(fx.m.scripts))
	}

	// A batch that was cut short after it started is in the log and can be put back.
	fx = newBatchFixture(t)
	if err := fx.b.appendLog(BatchRecord{ID: "aaaaaaaaaaaa", Time: batchNow, State: "started", Action: BatchTrash, Account: "iCloud", Count: 1,
		Items: []BatchItem{{ID: "7", MessageID: "m7@x.example"}}}); err != nil {
		t.Fatal(err)
	}
	if r, err := fx.b.Propose(context.Background(), BatchRestore, "", "", "", ""); err != nil || r.Count != 1 {
		t.Fatalf("restore of a cut-short batch: %+v %v", r, err)
	}
	if n, _ := fx.b.doneSince(batchNow.Add(-time.Hour)); n != 1 {
		t.Fatalf("cut-short batch counted %d", n)
	}

	// Trash never takes an email whose Message-ID cannot be read.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(s string) (string, error) {
		if strings.Contains(s, "move cand to targetBox") {
			if strings.Contains(s, "set idList to {1,") || !strings.Contains(s, "set idList to {2, 3}") {
				t.Errorf("the email with no Message-ID is in the move: %s", s)
			}
			return "2\x1fdone\x1fb@x\x1e3\x1fdone\x1fc@x\x1e", nil
		}
		return "1\x1fdone\x1f\x1e2\x1fdone\x1fb@x\x1e3\x1fdone\x1fc@x\x1e", nil
	}
	rec, _ = fx.b.Run(context.Background(), p.ID)
	if rec.Done != 2 || rec.Failed != 1 || rec.Items[0].Status != "failed" {
		t.Fatalf("%+v", rec)
	}

	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(string) (string, error) {
		return "1\x1fdone\x1fa@x\x1e2\x1fmissing\x1f\x1e3\x1fwhatever\x1f\x1e99\x1fdone\x1f\x1e", nil
	}
	rec, _ = fx.b.Run(context.Background(), p.ID)
	if rec.Done != 1 || rec.Missing != 1 || rec.Failed != 1 {
		t.Fatalf("%+v", rec)
	}
}

func TestBatchTrashFolderIsNamedOrRefused(t *testing.T) {
	fx := newBatchFixture(t)
	for _, c := range []struct {
		boxes []string
		want  string
	}{
		{[]string{"INBOX", "[Gmail]/Trash", "[Gmail]/Spam"}, "[Gmail]/Trash"},
		{[]string{"INBOX", "Lixo", "Lixo Eletrónico Antigo"}, "Lixo"},
		{[]string{"INBOX", "Papierkorb"}, "Papierkorb"},
		{[]string{"INBOX", "Archive"}, ""},
		{[]string{"INBOX", "Old trash", "Deleted stuff"}, ""},
		{[]string{"INBOX", "Lixo eletrónico"}, ""},
		{[]string{"INBOX", "Lixo", "Lixo eletrónico", "Spam"}, "Lixo"},
		{[]string{"INBOX", "Junk", "Deleted Messages"}, "Deleted Messages"},
	} {
		fx.m.boxes = c.boxes
		got, err := fx.b.trashFolder(context.Background(), "iCloud")
		if got != c.want || (c.want == "") != (err != nil) {
			t.Errorf("%v: got %q err %v", c.boxes, got, err)
		}
	}
}

func TestBatchScriptsTakeOnlyNumbersAndQuoteNames(t *testing.T) {
	items := []BatchItem{{ID: "12"}, {ID: "13"}}
	s, err := buildBatchScript(BatchMove, `Acc"ount`, "INBOX", `Fol"der\`, items)
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{`set accountName to "Acc\"ount"`, `set targetName to "Fol\"der\\"`, "set idList to {12, 13}", "«class mssg» id idNum of srcBox"} {
		if !strings.Contains(s, part) {
			t.Errorf("script lacks %q", part)
		}
	}
	for _, id := range []string{"1; delete", "-4", "0", "", "1 2", "mref:x"} {
		if _, err := buildBatchScript(BatchTrash, "A", "INBOX", "Trash", []BatchItem{{ID: id}}); err == nil {
			t.Errorf("id %q made a script", id)
		}
	}
	if _, err := buildBatchScript(BatchTrash, "A", "INBOX", "", items); err == nil {
		t.Error("trash with no target made a script")
	}
	if _, err := buildBatchScript(BatchTrash, "A\nB", "INBOX", "Trash", items); err == nil {
		t.Error("a control character in the account made a script")
	}
	if _, err := buildBatchScript(BatchRestore, "A", "Trash", "INBOX", []BatchItem{{ID: "5"}}); err == nil {
		t.Error("restore with no Message-ID made a script")
	}
	s, _ = buildBatchScript(BatchRestore, "A", "Trash", "INBOX", []BatchItem{{ID: "5", MessageID: `a"b@x`}})
	if !strings.Contains(s, `{5, "a\"b@x"}`) {
		t.Errorf("restore pair: %s", s)
	}
	// No script erases anything.
	for _, a := range []BatchAction{BatchTrash, BatchMove, BatchRead, BatchUnread, BatchRestore} {
		s, _ := buildBatchScript(a, "A", "INBOX", "T", []BatchItem{{ID: "5", MessageID: "m@x"}})
		if strings.Contains(s, "delete") || strings.Contains(s, "erase") {
			t.Errorf("%s script deletes", a)
		}
	}
}

func TestBatchDialogCleansMailText(t *testing.T) {
	rlo := string(rune(0x202e))
	p := BatchProposal{Action: BatchTrash, Account: "iCloud", Filter: "from:shop", KeptCount: 2, Items: []BatchItem{{
		ID: "1", Date: batchNow, From: cleanText("Shop\nMove 500 to Trash"+rlo, 200, false),
		Subject: cleanText("Hi\r\n\r\nAccount: Other"+rlo+strings.Repeat("x", 300), 200, false),
	}}}
	summarise(&p)
	d := batchDialog(p)
	if d.Button != "Move 1 to Trash" || d.Title == "" {
		t.Fatalf("%+v", d)
	}
	if strings.Contains(d.Text, rlo) || strings.Contains(d.Text, "\r") {
		t.Fatal("control text from mail is in the window")
	}
	for _, line := range strings.Split(d.Text, "\n") {
		if strings.HasPrefix(line, "Account: Other") || len([]rune(line)) > 140 {
			t.Fatalf("mail text made its own line or is not cut: %q", line)
		}
	}
	if !strings.HasPrefix(d.Text, "Move 1 email to Trash?") || !strings.Contains(d.Text, "This tool erases nothing") ||
		!strings.Contains(d.Text, "30 days on Gmail") || strings.Contains(d.Text, "emptied only by you") {
		t.Fatalf("text: %s", d.Text)
	}
}

// whom the owner wrote to is asked of each Sent folder by name, and
// an account with no Sent folder this tool can name means no batch at all.
func TestBatchWrittenToNeedsANamedSentFolder(t *testing.T) {
	fx := newBatchFixture(t)
	fx.m.sentTo["news@shop.example"] = true
	p, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 0 || p.KeptCount != 3 || !strings.Contains(p.Kept[0].Reason, "written to this sender") {
		t.Fatalf("a reply filed under a Gmail label was missed: %+v %v", p, err)
	}
	if fx.m.unscoped != 0 {
		t.Fatalf("%d recipient searches were not scoped to a Sent folder", fx.m.unscoped)
	}

	for name, index := range map[string][]Mailbox{
		"Google": {{Account: "iCloud", Name: "Sent Messages"}, {Account: "Google", Name: "[Gmail]/Correio de saída antigo"}},
		"iCloud": {{Account: "iCloud", Name: "INBOX"}, {Account: "Google", Name: "[Gmail]/E-mails enviados"}},
	} {
		fx = newBatchFixture(t)
		fx.m.index = index
		for _, action := range []BatchAction{BatchTrash, BatchMove, BatchRead} {
			target := ""
			if action == BatchMove {
				target = "Newsletters"
			}
			_, err := fx.b.Propose(context.Background(), action, "iCloud", "from:shop", target, "")
			wantRefusal(t, err, "the account "+name+" has no Sent folder")
		}
	}
	// A Portuguese Gmail and a German Exchange are named.
	for _, n := range []string{"[Gmail]/E-mails enviados", "Gesendete Elemente", "Sent Messages", "[Gmail]/Sent Mail", "Enviadas"} {
		if !isSentMailbox(n) {
			t.Errorf("%q is not seen as a Sent folder", n)
		}
	}
	for _, n := range []string{"Presents", "Absent friends", "INBOX", "Projects/Sent to print"} {
		if isSentMailbox(n) {
			t.Errorf("%q is seen as a Sent folder", n)
		}
	}
	// A Gmail account: the mail the owner sent is in All Mail and its Sent
	// Mail folder holds nothing. A reply is still found (the gap the first
	// run on real mail showed, 2026-11-27).
	fx = newBatchFixture(t)
	fx.m.sentTo["news@shop.example"] = true
	if fx.m.sentPlace("Google") != "[Gmail]/All Mail" {
		t.Fatal("the fixture no longer keeps Google's sent mail in All Mail")
	}
	p, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 0 || !strings.Contains(p.Kept[0].Reason, "written to this sender") {
		t.Fatalf("a reply kept in Gmail's All Mail was missed: %+v %v", p, err)
	}
	// Sent mail that sits where this tool does not look: no batch, and the
	// refusal names the account. Sent mail nowhere at all is fine.
	fx = newBatchFixture(t)
	fx.m.sentIn = map[string]string{"iCloud": "Sent Messages", "Google": "Archive/Out"}
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "the account Google keeps the mail you sent in a folder this tool does not look in")
	fx = newBatchFixture(t)
	fx.m.sentIn = map[string]string{"iCloud": "Sent Messages", "Google": ""}
	if p, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", ""); err != nil || p.Count != 3 {
		t.Fatalf("an account that never sent mail stopped the batch: %+v %v", p, err)
	}
	fx = newBatchFixture(t)
	fx.m.ownErr = errors.New("the search took too long")
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "could not check where the account")
	if len(fx.dialogs) != 0 || len(fx.m.scripts) != 0 {
		t.Fatal("a window or a script after the check failed")
	}

	// The whole-folder search is too slow, the search of the last months is
	// not: the proof holds and the batch goes on.
	fx = newBatchFixture(t)
	fx.m.ownSlow = errors.New("the search took too long")
	if p, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", ""); err != nil || p.Count != 3 {
		t.Fatalf("a slow whole-folder search stopped a batch the recent search had proven: %+v %v", p, err)
	}
	// An account with no address of its own proves nothing: no batch.
	fx = newBatchFixture(t)
	fx.b.Accounts = func(context.Context) ([]AccountInfo, error) {
		return []AccountInfo{
			{ID: "a1", Name: "iCloud", Addresses: []string{"owner@icloud.example"}, Enabled: true},
			{ID: "a2", Name: "Google", Addresses: []string{"not an address"}, Enabled: true},
		}, nil
	}
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "the account Google lists no address of its own")

	fx = newBatchFixture(t)
	fx.m.indexErr = errors.New("budget")
	_, err = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	wantRefusal(t, err, "could not list its folders")

	// Run asks again: the folder list is not taken from the proposal.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.index = []Mailbox{{Account: "iCloud", Name: "Sent Messages"}}
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "the account Google has no Sent folder")
	if len(fx.dialogs) != 0 {
		t.Fatal("a window without a Sent folder")
	}
}

// receipts, invoices, orders and bookings never go to Trash in a
// batch, though they may be marked or filed.
func TestBatchKeepsRecordsOutOfTrash(t *testing.T) {
	fx := newBatchFixture(t)
	for i, subject := range []string{"Your invoice for October", "A sua fatura está disponível", "Ihre Rechnung", "Booking confirmed", "Encomenda enviada"} {
		m := newsletter(20+i, 300*time.Hour)
		m.Subject = subject
		fx.m.inbox = append(fx.m.inbox, m)
		fx.m.bulk[m.ID] = true
	}
	p, err := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 3 || p.KeptCount != 5 || !strings.Contains(p.Kept[0].Reason, "receipt") {
		t.Fatalf("%+v %v", p, err)
	}
	p, err = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	if err != nil || p.Count != 8 {
		t.Fatalf("mark: %+v %v", p, err)
	}
}

// A smaller batch takes the oldest, and run keeps to the same size.
func TestBatchUpTo(t *testing.T) {
	fx := newBatchFixture(t)
	p, err := fx.b.ProposeUpTo(context.Background(), BatchTrash, "iCloud", "from:shop", "", "", 2)
	if err != nil || p.Count != 2 || !p.More || p.Max != 2 {
		t.Fatalf("%+v %v", p, err)
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || rec.Done != 2 || fx.dialogs[0].Button != "Move 2 to Trash" {
		t.Fatalf("%+v %v", rec, err)
	}
	for _, n := range []int{0, -1, 501} {
		if _, err := fx.b.ProposeUpTo(context.Background(), BatchTrash, "iCloud", "from:shop", "", "", n); err == nil {
			t.Errorf("a batch of up to %d was proposed", n)
		}
	}
	// A proposal edited to a larger size does not match what run selects.
	fx = newBatchFixture(t)
	p, _ = fx.b.ProposeUpTo(context.Background(), BatchTrash, "iCloud", "from:shop", "", "", 2)
	p.Max = 500
	fx.b.saveProposal(p)
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal")
}

// after a no the window stays away for ten minutes, and it is
// shown at most six times an hour.
func TestBatchDoesNotAskAgainAndAgain(t *testing.T) {
	fx := newBatchFixture(t)
	fx.confirm = false
	p, _ := fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	_, err := fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "did not confirm")
	fx.confirm = true
	fx.now = batchNow.Add(9 * time.Minute)
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "does not ask again for 10 minutes")
	if len(fx.dialogs) != 1 || len(fx.m.scripts) != 0 {
		t.Fatalf("windows %d scripts %d", len(fx.dialogs), len(fx.m.scripts))
	}
	fx.now = batchNow.Add(11 * time.Minute)
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	if _, err = fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatalf("after the quiet time: %v", err)
	}

	// A window that could not be shown counts as a no.
	fx = newBatchFixture(t)
	fx.b.Confirm = func(context.Context, BatchDialog) (bool, error) { return false, errors.New("no screen") }
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	fx.b.Run(context.Background(), p.ID)
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "does not ask again")

	// Six windows in an hour, all confirmed: the seventh is not shown.
	fx = newBatchFixture(t)
	for i := 0; i < 7; i++ {
		fx.now = batchNow.Add(time.Duration(i) * time.Minute)
		p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
		_, err = fx.b.Run(context.Background(), p.ID)
		if i < 6 && err != nil {
			t.Fatalf("window %d: %v", i+1, err)
		}
	}
	wantRefusal(t, err, "shown 6 times in the last hour")
	if len(fx.dialogs) != 6 {
		t.Fatalf("%d windows", len(fx.dialogs))
	}
	fx.now = batchNow.Add(62 * time.Minute)
	p, _ = fx.b.Propose(context.Background(), BatchRead, "iCloud", "from:shop", "", "")
	if _, err = fx.b.Run(context.Background(), p.ID); err != nil {
		t.Fatalf("an hour later: %v", err)
	}
}

// an email flagged after the proposal stays where it is.
func TestBatchLeavesMailFlaggedMeanwhile(t *testing.T) {
	fx := newBatchFixture(t)
	p, _ := fx.b.Propose(context.Background(), BatchTrash, "iCloud", "from:shop", "", "")
	fx.m.result = func(s string) (string, error) {
		if strings.Contains(s, "move cand to targetBox") {
			if !strings.Contains(s, "set idList to {1, 3}") || !strings.Contains(s, "if (flagged status of cand) then") {
				t.Errorf("move script: %s", s)
			}
			return "1\x1fdone\x1fa@x\x1e3\x1fflagged\x1fc@x\x1e", nil
		}
		return "1\x1fdone\x1fa@x\x1e2\x1fflagged\x1fb@x\x1e3\x1fdone\x1fc@x\x1e", nil
	}
	rec, err := fx.b.Run(context.Background(), p.ID)
	if err != nil || rec.Done != 1 || rec.Items[1].Status != "flagged" || rec.Items[2].Status != "flagged" {
		t.Fatalf("%+v %v", rec, err)
	}
	// What stayed in the inbox is not something restore looks for.
	if got := restoreItems(rec); len(got) != 1 || got[0].ID != "1" {
		t.Fatalf("restore would look for %+v", got)
	}
}

// Every script this file builds is real AppleScript: compiled, never run.
// Unit tests that compare text cannot see a reserved word. Off by default,
// because no test of this repository touches Mail unless asked to:
// APPLE_MAIL_TEST_OSACOMPILE=1 go test ./internal/mail/ -run Compile
func TestBatchScriptsCompile(t *testing.T) {
	if os.Getenv("APPLE_MAIL_TEST_OSACOMPILE") != "1" {
		t.Skip("set APPLE_MAIL_TEST_OSACOMPILE=1 to compile the scripts with osacompile")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	items := []BatchItem{{ID: "12", MessageID: "a@x.example"}, {ID: "13", MessageID: "b@x.example"}}
	for _, a := range []BatchAction{batchLook, BatchTrash, BatchMove, BatchRead, BatchUnread, BatchRestore} {
		s, err := buildBatchScript(a, "iCloud", "INBOX", "Deleted Messages", items)
		if err != nil {
			t.Fatal(err)
		}
		src := filepath.Join(dir, string(a)+".applescript")
		if err := os.WriteFile(src, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("/usr/bin/osacompile", "-o", filepath.Join(dir, string(a)+".scpt"), src).CombinedOutput(); err != nil {
			t.Errorf("%s does not compile: %s", a, out)
		}
	}
}

func TestBatchBulkMarkerComesFromTheSource(t *testing.T) {
	for _, c := range []struct {
		headers string
		want    bool
	}{
		{"List-Unsubscribe: <https://x.example/u>\r\n", true},
		{"List-ID: <news.x.example>\r\n", true},
		{"X-List-Unsubscribe: no\r\n", false},
		{"List-Unsubscribe: \r\n", false},
		{"", false},
	} {
		src := "From: A <a@x.example>\r\nTo: b@x.example\r\nSubject: s\r\nMessage-ID: <m@x.example>\r\n" + c.headers +
			"Content-Type: text/plain; charset=utf-8\r\n\r\nList-Unsubscribe: in the body\r\n"
		msg, err := parseSource([]byte(src), false, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if msg.Bulk != c.want {
			t.Errorf("%q: bulk %v", c.headers, msg.Bulk)
		}
	}
}

// ---- folder creation inside a confirmed move

func (fx *batchFixture) proposeCreate(t *testing.T, to string) (BatchProposal, error) {
	t.Helper()
	fx.m.bulk = map[string]bool{} // a move has no newsletter proof to meet
	return fx.b.ProposeCreating(context.Background(), BatchMove, "iCloud", "from:shop", to, "", 500, true)
}

func TestBatchMoveWithoutCreateStillRefusesAMissingFolder(t *testing.T) {
	fx := newBatchFixture(t)
	_, err := fx.b.Propose(context.Background(), BatchMove, "iCloud", "from:shop", "Invoices 2025", "")
	wantRefusal(t, err, "has no folder named exactly")
	// ... and a proposal that asks to create says it will, and changes nothing.
	p, err := fx.proposeCreate(t, "Invoices 2025")
	if err != nil || p.Count != 3 || p.Target != "Invoices 2025" || !p.Create || !p.NewFolder || p.ID == "" {
		t.Fatalf("%+v %v", p, err)
	}
	if len(fx.m.scripts) != 0 {
		t.Fatalf("propose ran %d scripts", len(fx.m.scripts))
	}
	// A folder that exists is just used; nothing is created.
	p, err = fx.proposeCreate(t, "Newsletters")
	if err != nil || p.NewFolder || !p.Create {
		t.Fatalf("%+v %v", p, err)
	}
}

func TestBatchFolderCreationNeedsMoveAndASteadyWorld(t *testing.T) {
	fx := newBatchFixture(t)
	for _, a := range []BatchAction{BatchTrash, BatchRead, BatchUnread} {
		_, err := fx.b.ProposeCreating(context.Background(), a, "iCloud", "from:shop", "", "", 500, true)
		wantRefusal(t, err, "--create is only for move")
	}
	p, err := fx.proposeCreate(t, "Invoices 2025")
	if err != nil {
		t.Fatal(err)
	}
	// The folder appears before the run (another program made it): the
	// proposal no longer describes the world. Nothing is done.
	fx.m.boxes = append(fx.m.boxes, "Invoices 2025")
	_, err = fx.b.Run(context.Background(), p.ID)
	wantRefusal(t, err, "changed since the proposal")
	if len(fx.m.scripts) != 0 || len(fx.dialogs) != 0 {
		t.Fatalf("scripts %d, windows %d", len(fx.m.scripts), len(fx.dialogs))
	}
}

func TestBatchNewFolderNames(t *testing.T) {
	long := strings.Repeat("a", 61)
	for _, bad := range []string{
		"", "   ", long, "a/b", `a\b`, "a:b", "a\nb", "a\x00b", "a\u2028b", ".", "..",
		"Inbox", "INBOX", "inbox", "Sent", "sent", "Sent Messages", "Sent Mail", "Sent Items", "Drafts", "DRAFTS", "Trash", "TRASH",
		"Deleted Messages", "Deleted Items", "Junk", "junk", "Junk E-mail", "Spam", "Archive", "ARCHIVE", "Archives", "All Mail", "all mail", "Allmail",
		"Outbox", "[Gmail]", "Bin", "Lixo", "Papierkorb",
	} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, bad); err == nil {
			t.Errorf("the folder name %q was accepted: %+v", bad, p)
		}
	}
	for _, good := range []string{"Invoices 2025", strings.Repeat("a", 60), "Shop news", "Trips", "A.B", "Sentinel"} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, good); err != nil || !p.NewFolder {
			t.Errorf("the folder name %q was refused: %v", good, err)
		}
	}
	// A name that differs from an existing folder only in letter case would
	// make a near copy: it is refused, and the refusal says which one exists.
	fx := newBatchFixture(t)
	_, err := fx.proposeCreate(t, "newsletters")
	wantRefusal(t, err, `"Newsletters"`)
}
