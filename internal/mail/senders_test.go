package mail

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode"
)

// Every address, name and subject in this file is made up.

var sendersNow = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

// sendersBroker answers searches the way the XCOM Broker does: it refuses what
// brokerCannotSearch refuses (the real rule), keeps the date window inclusive
// to the second, sorts newest first and gives at most 50 rows a call.
type sendersBroker struct {
	rows     []MessageSummary
	searches int
	max      map[string]int // most rows seen in one search
	failAt   int            // the search number that fails (0 = never)
	err      error
	engine   string
	asked    []SearchQuery
}

func (f *sendersBroker) SearchMessages(ctx context.Context, q SearchQuery) (SearchResult, error) {
	f.searches++
	f.asked = append(f.asked, q)
	if f.failAt != 0 && f.searches == f.failAt {
		return SearchResult{}, f.err
	}
	limit, offset := pageOf(q)
	if err := brokerCannotSearch(q, limit, offset); err != nil {
		return SearchResult{}, err
	}
	var hits []MessageSummary
	for _, m := range f.rows {
		if q.Account != "" && m.Account != q.Account {
			continue
		}
		if q.Mailbox != "" && m.Mailbox != q.Mailbox {
			continue
		}
		if q.SenderContains != "" && !strings.Contains(strings.ToLower(m.Sender), strings.ToLower(q.SenderContains)) {
			continue
		}
		if q.UnreadOnly && m.Read || q.ReadOnly && !m.Read {
			continue
		}
		if q.DateFrom != nil && m.Date.Unix() < q.DateFrom.Unix() {
			continue
		}
		if q.DateTo != nil && m.Date.Unix() > q.DateTo.Unix() {
			continue
		}
		hits = append(hits, m)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].Date.After(hits[j].Date) })
	res := SearchResult{Engine: "index"}
	if f.engine != "" {
		res.Engine = f.engine
	}
	if offset < len(hits) {
		end := min(offset+limit, len(hits))
		res.Messages = hits[offset:end]
		res.More = end < len(hits)
	}
	return res, nil
}

func mkRow(n int, account, from string, at time.Time, read bool) MessageSummary {
	return MessageSummary{
		ID: fmt.Sprintf("mref:%s:INBOX:%d", account, n), Account: account, Mailbox: "INBOX",
		Sender: from, Date: at, Read: read, Subject: fmt.Sprintf("Subject %d", n),
	}
}

// manyRows makes n rows an hour apart, newest first at `from`, alternating
// between three senders and between read and unread.
func manyRows(n int, from time.Time) []MessageSummary {
	var out []MessageSummary
	for i := 0; i < n; i++ {
		who := []string{"Shop News <news@shop.example>", "bob@example.test", "\"Ann A\" <Ann@Example.test>"}[i%3]
		out = append(out, mkRow(i+1, "Google", who, from.Add(-time.Duration(i)*time.Hour), i%2 == 0))
	}
	return out
}

func senderMap(r SenderReport) map[string]int {
	m := map[string]int{}
	for _, s := range r.Senders {
		m[s.Address] = s.Count
	}
	return m
}

func TestCountSendersRefusesWithoutAnAccount(t *testing.T) {
	f := &sendersBroker{rows: manyRows(5, sendersNow)}
	_, err := CountSenders(context.Background(), f, SearchQuery{SenderContains: "shop"}, 5000, sendersNow)
	if err == nil || !strings.Contains(err.Error(), "one account") {
		t.Fatalf("got %v", err)
	}
	if f.searches != 0 {
		t.Fatalf("%d searches ran", f.searches)
	}
}

func TestCountSendersCountsPerAddressSortedByCount(t *testing.T) {
	f := &sendersBroker{rows: manyRows(30, sendersNow.Add(-time.Hour))}
	// A fourth sender with 2 mails, and a mail of another account.
	f.rows = append(f.rows, mkRow(100, "Google", "Zed <zed@example.test>", sendersNow.Add(-5*time.Hour), true))
	f.rows = append(f.rows, mkRow(101, "Google", "zed@example.test", sendersNow.Add(-6*time.Hour), true))
	f.rows = append(f.rows, mkRow(102, "iCloud", "bob@example.test", sendersNow.Add(-6*time.Hour), true))
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if r.Partial || r.Rows != 32 {
		t.Fatalf("partial=%v rows=%d", r.Partial, r.Rows)
	}
	got := senderMap(r)
	if got["news@shop.example"] != 10 || got["bob@example.test"] != 10 || got["ann@example.test"] != 10 || got["zed@example.test"] != 2 || len(got) != 4 {
		t.Fatalf("counts %v", got)
	}
	for i := 1; i < len(r.Senders); i++ {
		if r.Senders[i-1].Count < r.Senders[i].Count {
			t.Fatalf("not sorted by count: %+v", r.Senders)
		}
	}
	for _, s := range r.Senders {
		switch s.Address {
		case "ann@example.test":
			if s.Name != "Ann A" {
				t.Errorf("display name %q", s.Name)
			}
		case "zed@example.test":
			if s.Name != "Zed" || !s.Newest.Equal(sendersNow.Add(-5*time.Hour)) || !s.Oldest.Equal(sendersNow.Add(-6*time.Hour)) {
				t.Errorf("zed: %+v", s)
			}
		}
	}
}

// 2300 rows with a text filter need five windows of at most 500 rows: the
// walk moves the end date, never the offset past 450, and counts every mail.
func TestCountSendersWalksPastFiveHundredRows(t *testing.T) {
	f := &sendersBroker{rows: manyRows(2300, sendersNow)}
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if r.Partial || r.Rows != 2300 {
		t.Fatalf("partial=%v rows=%d (%s)", r.Partial, r.Rows, r.Reason)
	}
	total := 0
	for _, s := range r.Senders {
		total += s.Count
	}
	if total != 2300 {
		t.Fatalf("counted %d of 2300", total)
	}
	for _, a := range f.asked {
		if a.Offset > brokerMaxOffset || a.Limit > brokerMaxLimit {
			t.Fatalf("a search asked offset %d limit %d", a.Offset, a.Limit)
		}
	}
	if r.Searches != f.searches || r.Searches < 46 {
		t.Fatalf("searches %d vs %d", r.Searches, f.searches)
	}
}

func TestCountSendersStopsAtTheRowBudgetAndSaysUpToWhen(t *testing.T) {
	f := &sendersBroker{rows: manyRows(2300, sendersNow)}
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	r, err := CountSenders(context.Background(), f, q, 1000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Partial || r.Rows < 1000 || r.Rows > 1050 {
		t.Fatalf("partial=%v rows=%d", r.Partial, r.Rows)
	}
	if r.Reached.IsZero() || r.Reached.After(sendersNow) || r.Reached.Before(sendersNow.Add(-1100*time.Hour)) {
		t.Fatalf("reached %v", r.Reached)
	}
	if !strings.Contains(r.Reason, "row budget") {
		t.Fatalf("reason %q", r.Reason)
	}
	total := 0
	for _, s := range r.Senders {
		total += s.Count
		if s.Oldest.Before(r.Reached) {
			t.Fatalf("a row older than the date reached: %+v", s)
		}
	}
	if total != r.Rows {
		t.Fatalf("counted %d of %d", total, r.Rows)
	}
}

// With no text filter the broker takes only a flag and a window of 31 days:
// the walk asks month by month, read and unread apart, and still sees all.
func TestCountSendersWithoutATextFilterWalksMonthsWithFlags(t *testing.T) {
	var rows []MessageSummary
	for i := 0; i < 400; i++ { // one every 6 hours, about 100 days
		rows = append(rows, mkRow(i+1, "Google", []string{"a@example.test", "b@example.test"}[i%2],
			sendersNow.Add(-time.Duration(i)*6*time.Hour), i%3 == 0))
	}
	f := &sendersBroker{rows: rows}
	q := SearchQuery{Account: "Google", Mailbox: "INBOX", MailboxExact: true}
	after := sendersNow.Add(-400 * 6 * time.Hour)
	q.DateFrom = &after
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if r.Partial || r.Rows != 400 {
		t.Fatalf("partial=%v rows=%d reason=%q", r.Partial, r.Rows, r.Reason)
	}
	for _, a := range f.asked {
		if !(a.ReadOnly || a.UnreadOnly) || a.DateFrom == nil || a.DateTo == nil {
			t.Fatalf("a search without a flag or a window: %+v", a)
		}
		if a.DateTo.Sub(*a.DateFrom) > 31*24*time.Hour {
			t.Fatalf("window of %s", a.DateTo.Sub(*a.DateFrom))
		}
	}
	got := senderMap(r)
	if got["a@example.test"] != 200 || got["b@example.test"] != 200 {
		t.Fatalf("%v", got)
	}
}

func TestCountSendersWithoutAnyFilterStopsAfterEmptyMonths(t *testing.T) {
	f := &sendersBroker{rows: manyRows(10, sendersNow)}
	q := SearchQuery{Account: "Google"}
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if r.Rows != 10 || !r.Partial || r.Reached.IsZero() || !strings.Contains(r.Reason, "empty") {
		t.Fatalf("rows=%d partial=%v reached=%v reason=%q", r.Rows, r.Partial, r.Reached, r.Reason)
	}
	if r.Searches > 60 {
		t.Fatalf("%d searches for 10 mails", r.Searches)
	}
}

// More than 500 mails in the same second cannot be walked by date: the walk
// must stop and say so, not loop.
func TestCountSendersStopsWhenADateWindowCannotMove(t *testing.T) {
	var rows []MessageSummary
	for i := 0; i < 600; i++ {
		rows = append(rows, mkRow(i+1, "Google", "bulk@example.test", sendersNow.Add(-time.Hour), true))
	}
	f := &sendersBroker{rows: rows}
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Partial || r.Rows != 500 || f.searches > 25 {
		t.Fatalf("partial=%v rows=%d searches=%d", r.Partial, r.Rows, f.searches)
	}
}

func TestCountSendersErrorsAndTheSlowEngineAreNotCounts(t *testing.T) {
	boom := errors.New("broker refused (off)")
	f := &sendersBroker{rows: manyRows(200, sendersNow), failAt: 2, err: boom}
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	if _, err := CountSenders(context.Background(), f, q, 5000, sendersNow); !errors.Is(err, boom) {
		t.Fatalf("got %v", err)
	}
	f = &sendersBroker{rows: manyRows(5, sendersNow), engine: "mail"}
	if _, err := CountSenders(context.Background(), f, q, 5000, sendersNow); err == nil || !strings.Contains(err.Error(), "index") {
		t.Fatalf("slow engine: %v", err)
	}
}

func TestCountSendersAddressParsing(t *testing.T) {
	cases := map[string][2]string{
		"Shop <NEWS@Shop.Example>":    {"news@shop.example", "Shop"},
		"\"Last, First\" <a@x.test>":  {"a@x.test", "Last, First"},
		"plain@x.test":                {"plain@x.test", ""},
		"<only@x.test>":               {"only@x.test", ""},
		"no address at all":           {"", ""},
		"Evil\x1b[31m <e@x.test>":     {"e@x.test", "Evil [31m"},
		"Name <a@x.test>, <b@x.test>": {"", ""},
	}
	for in, want := range cases {
		addr, name := senderParts(in)
		if addr != want[0] || name != want[1] {
			t.Errorf("%q: got %q %q, want %q %q", in, addr, name, want[0], want[1])
		}
	}
}

// The broker allows 240 searches an hour. A walk that runs into that has
// counted something real: it says partial, and up to which date, and does not
// throw the counts away. With nothing counted yet the refusal itself stands.
func TestCountSendersKeepsWhatItCountedWhenTheSearchBudgetRunsOut(t *testing.T) {
	budget := ErrBrokerRefused{Code: "budget", Message: "the budget for this verb is used up", RetryAfter: 11 * time.Second}
	f := &sendersBroker{rows: manyRows(2300, sendersNow), failAt: 5, err: budget}
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Partial || r.Rows != 200 || r.Reached.IsZero() || !strings.Contains(r.Reason, "search budget") || !strings.Contains(r.Reason, "11 s") {
		t.Fatalf("partial=%v rows=%d reached=%v reason=%q", r.Partial, r.Rows, r.Reached, r.Reason)
	}
	f = &sendersBroker{rows: manyRows(10, sendersNow), failAt: 1, err: budget}
	if _, err := CountSenders(context.Background(), f, q, 5000, sendersNow); !errors.As(err, new(ErrBrokerRefused)) {
		t.Fatalf("nothing counted, the refusal must stand: %v", err)
	}
	// A broker too busy to answer ends the walk the same way.
	busy := ErrBrokerRefused{Code: "unavailable", Message: "the broker is busy"}
	f = &sendersBroker{rows: manyRows(2300, sendersNow), failAt: 4, err: busy}
	r, err = CountSenders(context.Background(), f, q, 5000, sendersNow)
	if err != nil || !r.Partial || r.Rows != 150 || !strings.Contains(r.Reason, "could not answer") {
		t.Fatalf("busy broker: %v partial=%v rows=%d reason=%q", err, r.Partial, r.Rows, r.Reason)
	}
	// Any other refusal is not turned into a count.
	off := ErrBrokerRefused{Code: "off", Message: "mail.apple-cli is off"}
	f = &sendersBroker{rows: manyRows(300, sendersNow), failAt: 3, err: off}
	if _, err := CountSenders(context.Background(), f, q, 5000, sendersNow); !errors.As(err, new(ErrBrokerRefused)) {
		t.Fatalf("an off switch must stand: %v", err)
	}
}

// Mail text is untrusted: names and addresses come out clean and short.
func TestCountSendersCleansAndCapsWhatMailSays(t *testing.T) {
	long := strings.Repeat("a", 300) + "@x.test"
	rows := []MessageSummary{
		mkRow(1, "Google", "Evil\x1b[31m\u202e\x07 Name <e@x.test>", sendersNow, true),
		mkRow(2, "Google", strings.Repeat("N", 400)+" <n@x.test>", sendersNow.Add(-time.Hour), true),
		mkRow(3, "Google", "Long <"+long+">", sendersNow.Add(-2*time.Hour), true),
		mkRow(4, "Google", "Ctl <a\x00b@x.test>", sendersNow.Add(-3*time.Hour), true),
	}
	f := &sendersBroker{rows: rows}
	r, err := CountSenders(context.Background(), f, SearchQuery{Account: "Google", Words: []string{"subject"}}, 5000, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Senders {
		if len([]rune(s.Name)) > 80 || len(s.Address) > 254 {
			t.Errorf("not capped: name %d runes, address %d bytes", len([]rune(s.Name)), len(s.Address))
		}
		for _, str := range []string{s.Name, s.Address} {
			for _, c := range str {
				if !unicode.IsPrint(c) {
					t.Errorf("a character that does not print: %U in %q", c, str)
				}
			}
		}
	}
	if senderMap(r)["e@x.test"] != 1 || senderMap(r)["n@x.test"] != 1 {
		t.Fatalf("%v", senderMap(r))
	}
	if senderMap(r)[""] != 2 {
		t.Fatalf("an address that is too long or has a control character counts as no address: %v", senderMap(r))
	}
}

// A Gmail account keeps all its mail in All Mail, and the inbox is a label with
// no rows of its own in the index: the count says plainly that it is of All Mail.
func TestCountSendersSaysWhenItCountsAllMailOfAGmailAccount(t *testing.T) {
	var rows []MessageSummary
	for i := 0; i < 5; i++ {
		m := mkRow(i+1, "Google", "bob@example.test", sendersNow.Add(-time.Duration(i)*time.Hour), true)
		m.Mailbox = "[Gmail]/All Mail"
		rows = append(rows, m)
	}
	f := &sendersBroker{rows: rows}
	r, err := CountSenders(context.Background(), f, SearchQuery{Account: "Google", Words: []string{"subject"}}, 5000, sendersNow)
	if err != nil || !r.AllMail {
		t.Fatalf("allmail=%v err=%v", r.AllMail, err)
	}
	f = &sendersBroker{rows: manyRows(5, sendersNow)} // rows in INBOX
	r, _ = CountSenders(context.Background(), f, SearchQuery{Account: "Google", Words: []string{"subject"}}, 5000, sendersNow)
	if r.AllMail {
		t.Fatal("an inbox count claims to be All Mail")
	}
	for _, p := range []string{"[Google Mail]/All Mail", "[gmail]/all mail"} {
		m := mkRow(1, "Google", "bob@example.test", sendersNow, true)
		m.Mailbox = p
		r, _ = CountSenders(context.Background(), &sendersBroker{rows: []MessageSummary{m}}, SearchQuery{Account: "Google", Words: []string{"subject"}}, 5000, sendersNow)
		if !r.AllMail {
			t.Errorf("%q not taken for All Mail", p)
		}
	}
}
