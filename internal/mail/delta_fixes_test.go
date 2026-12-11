package mail

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// Fixes after the delta review of the Gmail label path (2026-11-29, D1 to D7).
// Every name, address and subject here is made up.

// D1: the guard is asserted line by line, not by a piece of its text, so a
// guard that always says yes (`... or true`) is caught.
func TestBatchGuardLinesAreExact(t *testing.T) {
	items := []BatchItem{{ID: "101"}, {ID: "102"}}
	const guarded = "\t\tif ((id of cand) is idNum) and (idNum is in inboxIds) then\n"
	const plain = "\t\tif (id of cand) is idNum then\n"
	for _, c := range []struct {
		action BatchAction
		target string
	}{{batchLook, ""}, {BatchTrash, "Trash"}, {BatchMove, "Shop"}, {BatchRead, ""}, {BatchUnread, ""}} {
		s, err := buildBatchScriptFor(c.action, "Google", "INBOX", c.target, scriptOpts{inboxGuard: true}, items)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Count(s, guarded) != 1 || strings.Contains(s, plain) || strings.Contains(s, " or ") {
			t.Errorf("%s: the guarded line is not exactly there once:\n%s", c.action, s)
		}
		if !strings.Contains(s, "\tset inboxIds to id of every message of srcBox\n") {
			t.Errorf("%s: the listing line is not exact", c.action)
		}
		p, _ := buildBatchScript(c.action, "Google", "INBOX", c.target, items)
		if strings.Count(p, plain) != 1 {
			t.Errorf("%s: the inbox path line changed", c.action)
		}
	}
	rs, err := buildBatchScriptFor(BatchRestore, "Google", "Trash", "INBOX", scriptOpts{inboxGuard: true}, []BatchItem{{ID: "7", MessageID: "m@x.example"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{
		"\tset trashIds to id of every message of srcBox\n",
		"\t\t\tif ((message id of c1 as text) is midText) and (idNum is in trashIds) then set cand to c1\n",
		"\t\t\t\tif (count of hits) > 0 then\n\t\t\t\t\tif (id of (item 1 of hits)) is in trashIds then set cand to item 1 of hits\n\t\t\t\tend if\n",
	} {
		if strings.Count(rs, line) != 1 {
			t.Errorf("the restore guard line is not exactly there once: %q\n%s", line, rs)
		}
	}
	if strings.Contains(rs, " or true") || strings.Contains(rs, "is midText then set cand to c1\n") {
		t.Errorf("restore has a guard that can be skipped:\n%s", rs)
	}
}

// D2: on the label path archived mail has its own line in the window; "Left
// alone" holds only emails that were in the inbox.
func TestBatchWindowSeparatesArchivedMailOnTheLabelPath(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	// 101 to 103 are in the inbox; 104 to 106 are archived.
	p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Count != 3 {
		t.Fatalf("%+v %v", p, err)
	}
	if p.ArchivedCount != 3 || p.KeptCount != 0 || len(p.Kept) != 0 {
		t.Fatalf("archived %d, kept %d (%d shown): the counts are not honest", p.ArchivedCount, p.KeptCount, len(p.Kept))
	}
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil || rec.Done != 3 || rec.ArchivedCount != 3 {
		t.Fatalf("%+v %v", rec, err)
	}
	text := fx.dialogs[0].Text
	if !strings.Contains(text, "3 archived emails match too. They are not in the inbox and are not touched.") {
		t.Errorf("no archived line:\n%s", text)
	}
	if strings.Contains(text, "Left alone") {
		t.Errorf("archived mail is counted as left alone:\n%s", text)
	}
	// An inbox email that is held back still counts as left alone, apart from the archived ones.
	fx = newGmailFixture(t)
	fx.m.gmail[0].Flagged = true // 101 is flagged and in the inbox
	p, _ = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if p.KeptCount != 1 || p.ArchivedCount != 3 || p.Count != 2 {
		t.Fatalf("kept %d archived %d count %d", p.KeptCount, p.ArchivedCount, p.Count)
	}
	fx.b.Run(ctx, p.ID)
	text = fx.dialogs[0].Text
	if !strings.Contains(text, "Left alone: 1 (") || !strings.Contains(text, "3 archived emails match too") {
		t.Errorf("window:\n%s", text)
	}
	// No archived mail: no line.
	fx = newGmailFixture(t)
	fx.m.googleInbox = []int{101, 102, 103, 104, 105, 106}
	p, _ = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	fx.b.Run(ctx, p.ID)
	if p.ArchivedCount != 0 || strings.Contains(fx.dialogs[0].Text, "archived") {
		t.Errorf("a line for no archived mail:\n%s", fx.dialogs[0].Text)
	}
	// One archived email reads right.
	fx = newGmailFixture(t)
	fx.m.googleInbox = []int{101, 102, 103, 104, 105}
	p, _ = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	fx.b.Run(ctx, p.ID)
	if !strings.Contains(fx.dialogs[0].Text, "1 archived email matches too. It is not in the inbox and is not touched.") {
		t.Errorf("window:\n%s", fx.dialogs[0].Text)
	}
}

func TestBatchWindowOfTheInboxPathIsUnchanged(t *testing.T) {
	ctx := context.Background()
	fx := newBatchFixture(t)
	fx.m.inbox[0].Flagged = true
	p, _ := fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	if p.ArchivedCount != 0 || p.KeptCount != 1 {
		t.Fatalf("archived %d kept %d", p.ArchivedCount, p.KeptCount)
	}
	fx.b.Run(ctx, p.ID)
	text := fx.dialogs[0].Text
	if !strings.Contains(text, "\nLeft alone: 1 (recent, personal, flagged, security notices or not newsletters).\n") || strings.Contains(text, "archived") {
		t.Errorf("window:\n%s", text)
	}
	// A row of another account or folder on the inbox path is still left alone, as before.
	fx = newBatchFixture(t)
	fx.m.inbox = append(fx.m.inbox, MessageSummary{ID: "mref:iCloud:Projects:9", Subject: "Offers 9", Sender: "Shop News <news@shop.example>", Date: batchNow.Add(-900 * time.Hour), Mailbox: "Projects", Account: "iCloud"})
	fx.m.bulk["mref:iCloud:Projects:9"] = true
	p, _ = fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	if p.KeptCount != 1 || p.Kept[0].Reason != "not in this account's inbox" || p.ArchivedCount != 0 {
		t.Fatalf("%+v", p)
	}
}

// D3: the gate is asked before the inbox listing, and before the folder script.
func TestBatchGateSaysNoBeforeTheInboxListing(t *testing.T) {
	ctx := context.Background()
	// Propose: the 1st question is the proposal's own, the 2nd is the listing's.
	fx := newGmailFixture(t)
	fx.gateFailAt = 2
	_, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if !IsGateError(err) {
		t.Fatalf("propose: %v", err)
	}
	if fx.listings() != 0 || len(fx.m.scripts) != 0 {
		t.Fatalf("the inbox was listed with the gate saying no (%d listings, %d scripts)", fx.listings(), len(fx.m.scripts))
	}
	// Run: the 1st question is the run's own, the 2nd the listing at run.
	fx = newGmailFixture(t)
	p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil {
		t.Fatal(err)
	}
	fx.gateCalls, fx.gateFailAt = 0, 2
	before := fx.listings()
	_, err = fx.b.Run(ctx, p.ID)
	if !IsGateError(err) || fx.listings() != before || len(fx.dialogs) != 0 {
		t.Fatalf("run: %v, listings %d (was %d), windows %d", err, fx.listings(), before, len(fx.dialogs))
	}
}

func TestBatchGateSaysNoBeforeTheFolderScript(t *testing.T) {
	ctx := context.Background()
	fx := newBatchFixture(t)
	p, err := fx.proposeCreate(t, "Invoices 2025")
	if err != nil {
		t.Fatal(err)
	}
	// Run asks: 1 the run, 2 the look pass (one chunk), 3 the folder script, 4 the move chunk.
	fx.gateCalls, fx.gateFailAt = 0, 3
	rec, err := fx.b.Run(ctx, p.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range fx.m.scripts {
		if strings.Contains(s, createFolderMarker) || strings.Contains(s, "move cand") {
			t.Fatalf("a script that changes mail ran with the gate saying no:\n%s", s)
		}
	}
	if rec.Done != 0 || rec.FolderResult != "failed" || !rec.NewFolder {
		t.Fatalf("the record does not say the folder was not made: %+v", rec)
	}
	for _, it := range rec.Items {
		if it.Status != "not_run" {
			t.Errorf("email %s is %q", it.ID, it.Status)
		}
	}
}

// O1: an account matches by its whole name, without regard to case, never by a prefix.
func TestBatchAccountMatchIsWholeNameWithoutCase(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	fx.m.index = append(usualIndex(),
		Mailbox{Account: "Google Work", Name: "[Gmail]/All Mail"}, Mailbox{Account: "GoogleX", Name: "[Google Mail]/All Mail"})
	p, err := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Path != batchPathLabel || p.Count != 3 {
		t.Fatalf("another account's All Mail folders changed this one: path %q count %d err %v", p.Path, p.Count, err)
	}
	// The same account spelled in another case still matches.
	fx = newGmailFixture(t)
	fx.m.index = []Mailbox{
		{Account: "iCloud", Name: "INBOX"}, {Account: "iCloud", Name: "Sent Messages"},
		{Account: "GOOGLE", Name: "INBOX"}, {Account: "GOOGLE", Name: "[Gmail]/Sent Mail"}, {Account: "GOOGLE", Name: "[Gmail]/All Mail"},
	}
	p, err = fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if err != nil || p.Path != batchPathLabel {
		t.Fatalf("a case difference in the account name: path %q err %v", p.Path, err)
	}
}

// D5: restore takes the Trash check when the log or the account's shape says label.
func TestBatchRestoreGuardsWhenEitherTheLogOrTheShapeSaysLabel(t *testing.T) {
	ctx := context.Background()
	fx := newGmailFixture(t)
	p, _ := fx.b.Propose(ctx, BatchTrash, "Google", "from:shop", "", "")
	if _, err := fx.b.Run(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	// The log says "inbox" (a record from before the label path existed), the account is a Gmail one.
	raw, err := os.ReadFile(fx.b.logPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fx.b.logPath(), []byte(strings.ReplaceAll(string(raw), `"path":"label"`, `"path":"inbox"`)), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := fx.b.Propose(ctx, BatchRestore, "", "", "", "")
	if err != nil || r.Path != batchPathInbox {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := fx.b.Run(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	s := fx.m.scripts[len(fx.m.scripts)-1]
	if !strings.Contains(s, "set trashIds to id of every message of srcBox") || strings.Count(s, "is in trashIds") < 2 {
		t.Fatalf("a restore on a Gmail account without the Trash check:\n%s", s)
	}
	// And the other way: the log says label, the account is not a Gmail one.
	fx = newBatchFixture(t)
	p, _ = fx.b.Propose(ctx, BatchTrash, "iCloud", "from:shop", "", "")
	fx.b.Run(ctx, p.ID)
	raw, _ = os.ReadFile(fx.b.logPath())
	os.WriteFile(fx.b.logPath(), []byte(strings.ReplaceAll(string(raw), `"path":"inbox"`, `"path":"label"`)), 0o600)
	fx.m.inbox = nil
	r, err = fx.b.Propose(ctx, BatchRestore, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.b.Run(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fx.m.scripts[len(fx.m.scripts)-1], "trashIds") {
		t.Fatal("a log that says label did not get the Trash check")
	}
}

// D6: a new folder name has only letters below U+0250, ASCII digits, a single
// space and - _ . , & ( ) ' + , and at least one letter or digit.
func TestBatchNewFolderNameAllowList(t *testing.T) {
	for _, bad := range []string{
		"Sent\u3164Mail", "INBOX\u3164", "Inbox\u115f", "\u2800", // fillers and a Braille blank
		"\uff29\uff4e\uff42\uff4f\uff58", "\U0001d408\U0001d427\U0001d41b\U0001d428\U0001d431", // full-width and mathematical bold
		"\u0405\u0420\u0410\u041c", "\u13aarchive", // all Cyrillic look-alike of SPAM, Cherokee A with Latin
		"\u0421\u0447\u0435\u0442\u0430", "\u0395\u03bb\u03bb\u03ac\u03b4\u03b1", "\u00dcn\u00efcode \u2713", "Travel [2025]", "Notes #1", "a=b", "a@b", "a;b", "a*b", "a|b", "a<b", "a\"b", "a`b",
		"...", "---", "()", "&", "' '", "\u2603", "\u00ad", // no letter or digit; a symbol; a soft hyphen
		"\u0250a", "a\u0251", // just past U+024F
	} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, bad); err == nil {
			t.Errorf("the folder name %q was accepted: %+v", bad, p)
		}
	}
	for _, good := range []string{
		"Arquivo Morto", "Ablage 2025", "Faturas & Recibos", "Re\u00e7us", "Caf\u00e9", "Stra\u00dfe", "Espa\u00f1ol", "\u0141\u00f3d\u017a", "Sm\u00f8rrebr\u00f8d",
		"O'Brien", "Q1-2025", "a_b", "A.B", "x, y", "A+B", "(2025) Tax", "\u00dcn\u00ef", "2025", "\u01c5",
	} {
		fx := newBatchFixture(t)
		p, err := fx.proposeCreate(t, good)
		if err != nil || !p.NewFolder || p.Target != good {
			t.Errorf("the folder name %q was refused: %v", good, err)
		}
	}
	fx := newBatchFixture(t)
	_, err := fx.proposeCreate(t, "Sent\u3164Mail")
	wantRefusal(t, err, "letters")
}
