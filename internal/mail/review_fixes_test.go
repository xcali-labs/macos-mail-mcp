package mail

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// Fixes after the independent review of 0.12.0 (2026-11-29). Every name,
// address and subject here is made up.

// F1: one call never makes more than 60 searches, however little mail there is.
func TestCountSendersNeverMakesMoreThanSixtySearches(t *testing.T) {
	if sendersMaxSearches != 60 {
		t.Fatalf("the cap is %d", sendersMaxSearches)
	}
	// Sparse mail with no text filter: the walk by month costs two searches a
	// month however little there is. One mail every 20 days for five years.
	var rows []MessageSummary
	for i := 0; i < 90; i++ {
		rows = append(rows, mkRow(i+1, "Google", "bob@example.test", sendersNow.Add(-time.Duration(i)*20*24*time.Hour), i%2 == 0))
	}
	f := &sendersBroker{rows: rows}
	r, err := CountSenders(context.Background(), f, SearchQuery{Account: "Google"}, 2500, sendersNow)
	if err != nil {
		t.Fatal(err)
	}
	if f.searches > 60 || r.Searches > 60 {
		t.Fatalf("%d searches (report says %d)", f.searches, r.Searches)
	}
	if !r.Partial || r.Reached.IsZero() || !strings.Contains(r.Reason, "60 searches") || r.Rows == 0 || r.Rows >= 90 {
		t.Fatalf("partial=%v reached=%v rows=%d reason=%q", r.Partial, r.Reached, r.Rows, r.Reason)
	}
	if r.Reached.After(sendersNow) || r.Reached.Before(sendersNow.Add(-31*30*24*time.Hour)) {
		t.Fatalf("reached %v", r.Reached)
	}
	// A text filter on a lot of mail: 5000 rows would be 100 searches.
	f = &sendersBroker{rows: manyRows(4000, sendersNow)}
	r, err = CountSenders(context.Background(), f, SearchQuery{Account: "Google", Words: []string{"subject"}}, 5000, sendersNow)
	if err != nil || f.searches > 60 || !r.Partial || !strings.Contains(r.Reason, "60 searches") {
		t.Fatalf("searches %d partial=%v reason=%q err=%v", f.searches, r.Partial, r.Reason, err)
	}
}

// F3: is:read and is:unread are honoured, with a text filter and without.
func TestCountSendersHonoursReadAndUnread(t *testing.T) {
	var rows []MessageSummary
	for i := 0; i < 100; i++ {
		rows = append(rows, mkRow(i+1, "Google", []string{"a@example.test", "b@example.test"}[i%2], sendersNow.Add(-time.Duration(i)*time.Hour), i%2 == 0))
	}
	// read is every even i: sender a is all read, sender b all unread.
	after := sendersNow.Add(-200 * time.Hour)
	for name, q := range map[string]SearchQuery{
		"text filter, unread": {Account: "Google", Words: []string{"subject"}, UnreadOnly: true},
		"no text, unread":     {Account: "Google", UnreadOnly: true, DateFrom: &after},
	} {
		f := &sendersBroker{rows: rows}
		r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
		if err != nil || r.Rows != 50 || senderMap(r)["b@example.test"] != 50 || len(senderMap(r)) != 1 {
			t.Errorf("%s: rows=%d err=%v %v", name, r.Rows, err, senderMap(r))
		}
		for _, a := range f.asked {
			if a.ReadOnly || !a.UnreadOnly {
				t.Errorf("%s: a search with the wrong flags: %+v", name, a)
			}
		}
	}
	for name, q := range map[string]SearchQuery{
		"text filter, read": {Account: "Google", Words: []string{"subject"}, ReadOnly: true},
		"no text, read":     {Account: "Google", ReadOnly: true, DateFrom: &after},
	} {
		f := &sendersBroker{rows: rows}
		r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
		if err != nil || r.Rows != 50 || senderMap(r)["a@example.test"] != 50 || len(senderMap(r)) != 1 {
			t.Errorf("%s: rows=%d err=%v %v", name, r.Rows, err, senderMap(r))
		}
		for _, a := range f.asked {
			if !a.ReadOnly || a.UnreadOnly {
				t.Errorf("%s: a search with the wrong flags: %+v", name, a)
			}
		}
	}
	// Without a flag the month walk still asks for both, and counts all.
	f := &sendersBroker{rows: rows}
	r, _ := CountSenders(context.Background(), f, SearchQuery{Account: "Google", DateFrom: &after}, 5000, sendersNow)
	if r.Rows != 100 {
		t.Fatalf("both flags: %d rows", r.Rows)
	}
	// Both at once matches nothing: that is said, not counted as an answer.
	_, err := CountSenders(context.Background(), &sendersBroker{rows: rows}, SearchQuery{Account: "Google", Words: []string{"subject"}, ReadOnly: true, UnreadOnly: true}, 5000, sendersNow)
	if err == nil || !strings.Contains(err.Error(), "is:read and is:unread") {
		t.Fatalf("both flags: %v", err)
	}
}

// F4: only a spent budget and a broker that is not available end a walk as a
// partial answer. A refusal with no code ("internal") is an error again.
func TestCountSendersOnlyBudgetAndUnavailableArePartial(t *testing.T) {
	q := SearchQuery{Account: "Google", Words: []string{"subject"}}
	for code, partial := range map[string]bool{"budget": true, "unavailable": true, "internal": false, "off": false, "no_access": false, "bad_request": false, "not_enforced": false} {
		f := &sendersBroker{rows: manyRows(2300, sendersNow), failAt: 4, err: ErrBrokerRefused{Code: code, Message: "x"}}
		r, err := CountSenders(context.Background(), f, q, 5000, sendersNow)
		if partial && (err != nil || !r.Partial) {
			t.Errorf("%s: err=%v partial=%v", code, err, r.Partial)
		}
		if !partial && !errors.As(err, new(ErrBrokerRefused)) {
			t.Errorf("%s: the refusal must stand: %v", code, err)
		}
	}
}

// F2: the name in the window is the name that is made. Nothing invisible, no
// combining mark, no look-alike mix of scripts, no double space.
func TestBatchNewFolderNameShownIsNameMade(t *testing.T) {
	for _, bad := range []string{
		"Sent\u00a0Mail", "All\u00a0Mail", "INBOX\u200b", "In\u200bbox", "Archive\u200b", "Drafts\u2060", "Sent\ufeff", "\u202exobnI",
		"A\u200db", "A\u3000B", "A\u2003B", "A\u0085B", "Cafe\u0301", "x\u0308", "Sent  Mail", "a   b",
		"\u0410rchive", "\u0399nbox", "In\u0431ox", "Trips \u03a3", // a Cyrillic or Greek letter inside Latin text
	} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, bad); err == nil {
			t.Errorf("the folder name %q was accepted: %+v", bad, p)
		}
	}
	// A name with an accent, brackets or a single space is fine.
	for _, good := range []string{"Invoices 2025", "Caf\u00e9 2025", "\u00dcn\u00efcode", "Travel (2025)", "a b c"} {
		fx := newBatchFixture(t)
		p, err := fx.proposeCreate(t, good)
		if err != nil || !p.NewFolder || p.Target != good {
			t.Errorf("the folder name %q was refused: %v", good, err)
		}
		if cleanText(good, newFolderMaxRunes+1, false) != good {
			t.Errorf("the window would show %q as something else", good)
		}
	}
}

// F5: the special folders of other languages, and Apple Mail's own.
func TestBatchNewFolderRefusesMoreSpecialNames(t *testing.T) {
	for _, bad := range []string{
		"Posteingang", "posteingang", "Caixa de entrada", "CAIXA DE ENTRADA", "Arquivo", "arquivo", "Archiv", "ARCHIV",
		"Recovered Messages", "recovered messages", "Gmail", "GMAIL",
	} {
		fx := newBatchFixture(t)
		if p, err := fx.proposeCreate(t, bad); err == nil {
			t.Errorf("the folder name %q was accepted: %+v", bad, p)
		}
	}
	for _, good := range []string{"Gmail receipts", "Arquivo 2025", "Archiv Alt"} {
		fx := newBatchFixture(t)
		if _, err := fx.proposeCreate(t, good); err != nil {
			t.Errorf("the folder name %q was refused: %v", good, err)
		}
	}
}
