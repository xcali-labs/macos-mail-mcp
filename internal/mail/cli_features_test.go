package mail

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// buildFullIndex makes a synthetic Envelope Index with the tables the CLI
// filters use. All content is invented.
func buildFullIndex(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "Envelope Index")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	base := int64(1793000000)
	stmts := []string{
		`CREATE TABLE subjects (ROWID INTEGER PRIMARY KEY, subject TEXT)`,
		`CREATE TABLE addresses (ROWID INTEGER PRIMARY KEY, address TEXT, comment TEXT)`,
		`CREATE TABLE mailboxes (ROWID INTEGER PRIMARY KEY, url TEXT)`,
		`CREATE TABLE summaries (ROWID INTEGER PRIMARY KEY, summary TEXT)`,
		`CREATE TABLE attachments (ROWID INTEGER PRIMARY KEY, message INTEGER, attachment_id TEXT, name TEXT)`,
		`CREATE TABLE recipients (ROWID INTEGER PRIMARY KEY, message INTEGER, address INTEGER, type INTEGER, position INTEGER)`,
		`CREATE TABLE messages (ROWID INTEGER PRIMARY KEY, subject INTEGER, sender INTEGER, mailbox INTEGER, date_received INTEGER, read INTEGER, deleted INTEGER, global_message_id INTEGER, flagged INTEGER, conversation_id INTEGER, summary INTEGER)`,
		`INSERT INTO subjects VALUES (1,'Tax documents'),(2,'Lunch'),(3,'Faktúra 7'),(4,'Re: Tax documents')`,
		`INSERT INTO addresses VALUES (1,'alice@work.example','Alice Novák'),(2,'me@home.example','Me'),(3,'bob@work.example','Bob'),(4,'carol@work.example','Carol')`,
		`INSERT INTO mailboxes VALUES (1,'imap://ACC-1/INBOX'),(2,'imap://ACC-1/Sent%20Messages'),(3,'imap://ACC-1/Archive'),(4,'imap://ACC-1/INBOX/Receipts'),(5,'imap://ACC-2/INBOX'),(6,'imap://ACC-1/Trash')`,
		`INSERT INTO summaries VALUES (1,'Attached both documents for the tax office'),(2,'See you at noon')`,
		`INSERT INTO attachments VALUES (1,10,'2','Form21-RFI.pdf'),(2,10,'3','certificate.pdf'),(3,13,'2','faktura.pdf')`,
		`INSERT INTO recipients VALUES (1,10,2,0,0),(2,10,3,1,0),(3,11,1,0,0),(4,12,2,0,0)`,
		fmt.Sprintf(`INSERT INTO messages VALUES
			(10,1,1,1,%d,0,0,110,1,500,1),
			(11,4,2,2,%d,1,0,111,0,500,NULL),
			(12,2,3,5,%d,1,0,112,0,501,2),
			(13,3,4,4,%d,0,0,113,0,502,NULL),
			(14,2,3,6,%d,1,0,114,0,504,NULL),
			(15,1,1,3,%d,1,0,115,0,503,NULL)`, base, base+100, base-1000, base-2000, base-3000, base-4000),
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return path
}

func twoAccounts(context.Context) (map[string]string, error) {
	return map[string]string{"ACC-1": "Work", "ACC-2": "Home"}, nil
}

func ids(res SearchResult) string {
	var out []string
	for _, m := range res.Messages {
		out = append(out, numericPart(m.ID))
	}
	return strings.Join(out, ",")
}

func TestIndexFiltersForTheCLI(t *testing.T) {
	e := NewIndexEngine(buildFullIndex(t), twoAccounts)
	ctx := context.Background()
	cases := []struct {
		name string
		q    SearchQuery
		want string
	}{
		{"everything, newest first, no trash", SearchQuery{}, "11,10,12,13,15"},
		{"has:attachment", SearchQuery{HasAttachment: true}, "10,13"},
		{"filename", SearchQuery{Filename: "form21"}, "10"},
		{"filename ignores accents", SearchQuery{Filename: "FAKTURA"}, "13"},
		{"to: any recipient type", SearchQuery{To: "bob"}, "10"},
		{"to: by name", SearchQuery{To: "alice novak"}, "11"},
		{"cc: only cc", SearchQuery{Cc: "bob"}, "10"},
		{"cc: not a to", SearchQuery{Cc: "alice"}, ""},
		{"is:flagged", SearchQuery{FlaggedOnly: true}, "10"},
		{"is:read", SearchQuery{ReadOnly: true}, "11,12,15"},
		{"is:unread", SearchQuery{UnreadOnly: true}, "10,13"},
		{"word in subject or preview", SearchQuery{Words: []string{"documents"}}, "11,10,15"},
		{"word only in preview", SearchQuery{Words: []string{"noon"}}, "12"},
		{"word in sender name, accents folded", SearchQuery{Words: []string{"novak"}}, "10,15"},
		{"two words both needed", SearchQuery{Words: []string{"tax", "office"}}, "10"},
		{"oldest first", SearchQuery{Ascending: true}, "15,13,12,10,11"},
		{"folder contains INBOX", SearchQuery{Mailbox: "INBOX"}, "10,12,13"},
		{"folder exactly INBOX", SearchQuery{Mailbox: "INBOX", MailboxExact: true}, "10,12"},
		{"exact by path", SearchQuery{Mailbox: "inbox/receipts", MailboxExact: true}, "13"},
		{"account and folder", SearchQuery{Account: "home", Mailbox: "INBOX", MailboxExact: true}, "12"},
		{"trash when named", SearchQuery{Mailbox: "Trash", MailboxExact: true}, "14"},
	}
	for _, c := range cases {
		res, err := e.Search(ctx, c.q)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := ids(res); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestIndexRowsCarryFlags(t *testing.T) {
	e := NewIndexEngine(buildFullIndex(t), twoAccounts)
	res, err := e.Search(context.Background(), SearchQuery{Words: []string{"office"}, Filename: "form"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Messages) != 1 || !res.Messages[0].Flagged || !res.Messages[0].HasAttachment || res.Messages[0].Read {
		t.Fatalf("flags not carried: %+v", res.Messages)
	}
}

func TestIndexPaging(t *testing.T) {
	e := NewIndexEngine(buildFullIndex(t), twoAccounts)
	ctx := context.Background()
	for _, c := range []struct {
		offset int
		want   string
		more   bool
	}{{0, "11,10", true}, {2, "12,13", true}, {4, "15", false}, {6, "", false}} {
		res, err := e.Search(ctx, SearchQuery{Limit: 2, Offset: c.offset})
		if err != nil {
			t.Fatal(err)
		}
		if ids(res) != c.want || res.More != c.more {
			t.Errorf("offset %d: got %q more=%v, want %q more=%v", c.offset, ids(res), res.More, c.want, c.more)
		}
	}
}

func TestIndexThreadAndRef(t *testing.T) {
	e := NewIndexEngine(buildFullIndex(t), twoAccounts)
	ctx := context.Background()
	res, err := e.Thread(ctx, "10")
	if err != nil {
		t.Fatal(err)
	}
	if ids(res) != "10,11" {
		t.Fatalf("thread = %q, want 10,11 (inbox and sent, oldest first)", ids(res))
	}
	ref, err := e.Ref(ctx, "13")
	if err != nil {
		t.Fatal(err)
	}
	if ref != encodeMessageRef("Work", "Receipts", "13") {
		t.Fatalf("ref = %q", ref)
	}
	if _, err := e.Ref(ctx, "999"); err == nil {
		t.Fatal("expected an error for an unknown id")
	}
	old := NewIndexEngine(buildIndex(t, false), testAccounts)
	if _, err := old.Thread(ctx, "1"); !errors.Is(err, ErrNoThreads) {
		t.Fatalf("got %v, want ErrNoThreads on an index without conversations", err)
	}
}

func TestIndexFeatures(t *testing.T) {
	f, err := NewIndexEngine(buildFullIndex(t), twoAccounts).Features(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !f.Flagged || !f.Threads || !f.Previews || !f.Attachments || !f.Recipients || f.Messages != 6 || f.RecipientTypes[0] != 3 || f.RecipientTypes[1] != 1 {
		t.Fatalf("features = %+v", f)
	}
	f, err = NewIndexEngine(buildIndex(t, false), testAccounts).Features(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if f.Flagged || f.Threads || f.Attachments || f.Recipients {
		t.Fatalf("old layout reported features it lacks: %+v", f)
	}
}

func TestMissingIndexFeatureIsRefusedNotIgnored(t *testing.T) {
	e := NewIndexEngine(buildIndex(t, false), testAccounts)
	for _, q := range []SearchQuery{{HasAttachment: true}, {To: "x"}, {FlaggedOnly: true}} {
		_, err := e.Search(context.Background(), q)
		if !errors.Is(err, ErrBadSearch) {
			t.Fatalf("%+v: got %v, want a refusal", q, err)
		}
	}
}

func TestNewAccountTriggersOneRefresh(t *testing.T) {
	refreshes := 0
	e := NewIndexEngine(buildFullIndex(t), func(context.Context) (map[string]string, error) {
		return map[string]string{"ACC-1": "Work"}, nil // cached list predates ACC-2
	})
	e.UseAccountRefresh(func(context.Context) (map[string]string, error) {
		refreshes++
		return map[string]string{"ACC-1": "Work", "ACC-2": "Home"}, nil
	})
	res, err := e.Search(context.Background(), SearchQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if ids(res) != "11,10,12,13,15" || refreshes != 1 {
		t.Fatalf("got %q after %d refreshes", ids(res), refreshes)
	}
}

func TestSlowEngineRefusesWhatItCannotDo(t *testing.T) {
	scripts := 0
	c := newTestClient(func(context.Context, string) (string, error) { scripts++; return "", nil })
	for _, q := range []SearchQuery{{HasAttachment: true}, {Words: []string{"x"}}, {Offset: 50}, {To: "a"}, {ReadOnly: true}} {
		if _, err := c.SearchMessages(context.Background(), q); !errors.Is(err, ErrNeedsIndex) {
			t.Fatalf("%+v: got %v, want ErrNeedsIndex", q, err)
		}
	}
	if scripts != 0 {
		t.Fatalf("Mail was asked %d times for searches it cannot answer", scripts)
	}
}

func TestParseFilter(t *testing.T) {
	now := time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
	var q SearchQuery
	err := ParseFilter(`from:alice to:bob@work.example cc:carol subject:"tax documents" filename:pdf has:attachment is:unread is:flagged newer_than:7d before:2026/11/01 lunch "exact phrase" 10:30`, &q, now)
	if err != nil {
		t.Fatal(err)
	}
	if q.SenderContains != "alice" || q.To != "bob@work.example" || q.Cc != "carol" || q.SubjectContains != "tax documents" ||
		q.Filename != "pdf" || !q.HasAttachment || !q.UnreadOnly || !q.FlaggedOnly {
		t.Fatalf("parsed: %+v", q)
	}
	if q.DateFrom == nil || !q.DateFrom.Equal(now.AddDate(0, 0, -7)) {
		t.Fatalf("newer_than: %v", q.DateFrom)
	}
	if q.DateTo == nil || q.DateTo.Format("2006-01-02 15:04:05") != "2026-10-31 23:59:59" {
		t.Fatalf("before: %v", q.DateTo)
	}
	sort.Strings(q.Words)
	if strings.Join(q.Words, "|") != "10:30|exact phrase|lunch" {
		t.Fatalf("words: %q", q.Words)
	}
	var a SearchQuery
	if err := ParseFilter("after:2026-01-02 older_than:1y is:starred is:read", &a, now); err != nil {
		t.Fatal(err)
	}
	if a.DateFrom.Format("2006-01-02") != "2026-01-02" || a.DateTo.Year() != 2025 || !a.FlaggedOnly || !a.ReadOnly {
		t.Fatalf("parsed: %+v", a)
	}
	for _, bad := range []string{"category:news", "has:document", "is:pinned", "before:yesterday", "newer_than:7x", `subject:"open`, "from:", "is:read is:unread"} {
		var q SearchQuery
		if err := ParseFilter(bad, &q, now); !errors.Is(err, ErrBadFilter) {
			t.Errorf("%q: got %v, want ErrBadFilter", bad, err)
		}
	}
}

func TestAccountCache(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cache", "accounts.json")
	fetches := 0
	fail := false
	fetch := func(context.Context) ([]AccountInfo, error) {
		fetches++
		if fail {
			return nil, errors.New("Mail not answering")
		}
		return []AccountInfo{{ID: "ACC-1", Name: "Work", Addresses: []string{"me@work.example"}, Enabled: true}}, nil
	}
	clock := time.Date(2026, 11, 9, 9, 0, 0, 0, time.UTC)
	a := NewAccountCache(path, fetch)
	a.now = func() time.Time { return clock }
	ctx := context.Background()

	if m, err := a.IDs(ctx); err != nil || m["ACC-1"] != "Work" || fetches != 1 {
		t.Fatalf("first: %v %v %d", m, err, fetches)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("cache file: %v %v", info, err)
	}
	// A new process reads the file instead of asking Mail.
	b := NewAccountCache(path, fetch)
	b.now = a.now
	if _, err := b.List(ctx); err != nil || fetches != 1 {
		t.Fatalf("second process asked Mail: %d", fetches)
	}
	// A refresh right away is held back; ten minutes later it asks Mail.
	if _, err := b.Refresh(ctx); err != nil || fetches != 1 {
		t.Fatalf("refresh not rate limited: %d", fetches)
	}
	clock = clock.Add(11 * time.Minute)
	if _, err := b.Refresh(ctx); err != nil || fetches != 2 {
		t.Fatalf("refresh did not ask Mail: %d", fetches)
	}
	// Stale and Mail failing: the old list still serves.
	clock = clock.Add(7 * time.Hour)
	fail = true
	if list, err := b.List(ctx); err != nil || len(list) != 1 {
		t.Fatalf("stale list not used: %v %v", list, err)
	}
}

func TestResolveScope(t *testing.T) {
	accounts := []AccountInfo{{Name: "Work", Addresses: []string{"me@work.example"}}, {Name: "Kūla", Addresses: []string{"me@kula.example"}}}
	for _, c := range []struct{ in, account, mailbox string }{
		{"", "", ""},
		{"work", "Work", ""},
		{"me@kula.example", "Kūla", ""},
		{"kula", "Kūla", ""},
		{"Work:Archive", "Work", "Archive"},
		{"me@work.example:INBOX/Receipts", "Work", "INBOX/Receipts"},
		{"INBOX", "", "INBOX"},
		{"local", LocalAccount, ""},
		{"local:Old letters", LocalAccount, "Old letters"},
		{"Nobody:Archive", "", "Nobody:Archive"},
	} {
		a, m := ResolveScope(c.in, accounts)
		if a != c.account || m != c.mailbox {
			t.Errorf("%q: got %q %q, want %q %q", c.in, a, m, c.account, c.mailbox)
		}
	}
}

func TestAccountDetailsParse(t *testing.T) {
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		return strings.Join([]string{
			strings.Join([]string{"ACC-1", "Work", "me@work.example" + ListSep + "alias@work.example", "true"}, FieldSep),
			strings.Join([]string{"ACC-2", "Old", "", "false"}, FieldSep),
			"broken",
		}, RecordSep), nil
	})
	got, err := c.AccountDetails(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Name != "Work" || len(got[0].Addresses) != 2 || !got[0].Enabled || got[1].Enabled || got[1].Addresses != nil {
		t.Fatalf("got %+v", got)
	}
}

func TestMessageLink(t *testing.T) {
	for in, want := range map[string]string{
		"<CAF+abc=1@mail.example.com>": "message://%3CCAF+abc=1@mail.example.com%3E",
		"a b%c@x":                      "message://%3Ca%20b%25c@x%3E",
		"":                             "",
	} {
		if got := MessageLink(in); got != want {
			t.Errorf("MessageLink(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGetMessageUncutKeepsTheWholeBody(t *testing.T) {
	long := strings.Repeat("x", maxBodyRunes+500)
	c := newTestClient(func(ctx context.Context, s string) (string, error) {
		return strings.Join([]string{"7", "S", "F", "", "", "", long, "INBOX", "true", "false", "", "<id@x>"}, FieldSep), nil
	})
	full, err := c.GetMessageUncut(context.Background(), "7", true)
	if err != nil || len(full.Body) != len(long) || full.BodyCut || full.MessageIDHeader != "id@x" {
		t.Fatalf("uncut: len %d cut %v id %q err %v", len(full.Body), full.BodyCut, full.MessageIDHeader, err)
	}
	cut, _ := c.GetMessage(context.Background(), "7", true)
	if !cut.BodyCut {
		t.Fatal("GetMessage must still cut for chat hosts")
	}
}
