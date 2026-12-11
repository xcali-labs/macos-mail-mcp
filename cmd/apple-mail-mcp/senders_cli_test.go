package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// Every address and name here is made up.

// pagedMail answers searches like the broker: newest first, at most 50 rows.
type pagedMail struct {
	*fakeMail
	rows    []mail.MessageSummary
	queries []mail.SearchQuery
}

func (p *pagedMail) SearchMessages(ctx context.Context, q mail.SearchQuery) (mail.SearchResult, error) {
	p.queries = append(p.queries, q)
	res := mail.SearchResult{Engine: "index"}
	if q.Offset < len(p.rows) {
		end := min(q.Offset+q.Limit, len(p.rows))
		res.Messages = p.rows[q.Offset:end]
		res.More = end < len(p.rows)
	}
	return res, nil
}

func sendersRows(n int) []mail.MessageSummary {
	var rows []mail.MessageSummary
	for i := 0; i < n; i++ {
		who := []string{"Shop <news@shop.example>", "Bob <bob@example.test>"}[i%2]
		rows = append(rows, mail.MessageSummary{
			ID: fmt.Sprintf("mref:Work:INBOX:%d", i+1), Sender: who, Account: "Work", Mailbox: "INBOX",
			Date: time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC).Add(-time.Duration(i) * time.Hour),
		})
	}
	return rows
}

func runSenders(t *testing.T, p *pagedMail, args ...string) (int, string, string) {
	t.Helper()
	c, out, errOut := newTestCLI(p.fakeMail)
	c.mail = p
	code := c.run(context.Background(), args)
	return code, out.String(), errOut.String()
}

func TestSendersNeedsOneAccount(t *testing.T) {
	for _, args := range [][]string{
		{"senders"},
		{"senders", "--filter", "from:shop"},
		{"senders", "--in", "Archive", "--filter", "from:shop"}, // a folder name, no account
		{"senders", "--in", "", "--filter", "from:shop"},
	} {
		p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(3)}
		code, _, errOut := runSenders(t, p, args...)
		if code != 2 || !strings.Contains(errOut, "account") {
			t.Errorf("%v: exit %d, %q", args, code, errOut)
		}
		if len(p.queries) != 0 {
			t.Errorf("%v: %d searches ran", args, len(p.queries))
		}
	}
}

func TestSendersJSON(t *testing.T) {
	p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(7)}
	code, out, errOut := runSenders(t, p, "--json", "senders", "--in", "Work:INBOX", "--filter", "newer_than:30d from:e")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	var v struct {
		Account  string `json:"account"`
		Folder   string `json:"folder"`
		Complete bool   `json:"complete"`
		Counted  int    `json:"emails_counted"`
		Searches int    `json:"searches"`
		Total    int    `json:"senders_total"`
		Senders  []struct {
			Address string `json:"address"`
			Name    string `json:"name"`
			Count   int    `json:"count"`
			Oldest  string `json:"oldest"`
			Newest  string `json:"newest"`
		} `json:"senders"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if v.Account != "Work" || v.Folder != "INBOX" || !v.Complete || v.Counted != 7 || v.Total != 2 || len(v.Senders) != 2 {
		t.Fatalf("%+v", v)
	}
	if s := v.Senders[0]; s.Address != "news@shop.example" || s.Name != "Shop" || s.Count != 4 || s.Oldest == "" || s.Newest == "" {
		t.Fatalf("%+v", s)
	}
	q := p.queries[0]
	if q.Account != "Work" || q.Mailbox != "INBOX" || !q.MailboxExact || q.SenderContains != "e" || q.DateFrom == nil {
		t.Fatalf("query %+v", q)
	}
}

func TestSendersSaysPlainlyWhenPartial(t *testing.T) {
	p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(120)}
	code, out, _ := runSenders(t, p, "senders", "--in", "Work", "--filter", "from:e", "--max-rows", "50")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out, "PARTIAL") || !strings.Contains(out, "2026-11-04") || !strings.Contains(out, "row budget") {
		t.Fatalf("no plain partial note:\n%s", out)
	}
	code, out, _ = runSenders(t, p, "--json", "senders", "--in", "Work", "--filter", "from:e", "--max-rows", "50")
	var v struct {
		Complete bool   `json:"complete"`
		Reached  string `json:"reached"`
		Note     string `json:"note"`
	}
	if err := json.Unmarshal([]byte(out), &v); err != nil || v.Complete || v.Reached != "2026-11-04" || !strings.Contains(v.Note, "partial") {
		t.Fatalf("%v %+v", err, v)
	}
}

func TestSendersFlagsAndTop(t *testing.T) {
	p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(7)}
	for _, args := range [][]string{
		{"senders", "--in", "Work", "--filter", "from:e", "--max-rows", "0"},
		{"senders", "--in", "Work", "--filter", "from:e", "--max-rows", "20001"},
		{"senders", "--in", "Work", "--filter", "from:e", "--top", "0"},
		{"senders", "--in", "Work", "--filter", "from:e", "extra"},
		{"senders", "--in", "Work", "--filter", "bogus:"},
	} {
		if code, _, _ := runSenders(t, p, args...); code != 2 {
			t.Errorf("%v: exit %d", args, code)
		}
	}
	code, out, _ := runSenders(t, p, "--json", "senders", "--in", "Work", "--filter", "from:e", "--top", "1")
	var v struct {
		Total   int   `json:"senders_total"`
		Senders []any `json:"senders"`
	}
	if err := json.Unmarshal([]byte(out), &v); code != 0 || err != nil || v.Total != 2 || len(v.Senders) != 1 {
		t.Fatalf("%d %v %+v", code, err, v)
	}
}

func TestSendersSaysPlainlyWhenItCountsAllMail(t *testing.T) {
	rows := sendersRows(6)
	for i := range rows {
		rows[i].Mailbox = "[Gmail]/All Mail"
		rows[i].Account = "Work"
	}
	p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: rows}
	code, out, _ := runSenders(t, p, "senders", "--in", "Work", "--filter", "from:e")
	if code != 0 || !strings.Contains(out, "ALL mail of this Gmail account") || !strings.Contains(out, "not only the inbox") || !strings.Contains(out, "Trash") {
		t.Fatalf("text:\n%s", out)
	}
	code, out, _ = runSenders(t, p, "--json", "senders", "--in", "Work", "--filter", "from:e")
	var v struct {
		AllMail bool   `json:"counts_all_mail"`
		Note    string `json:"scope_note"`
	}
	if err := json.Unmarshal([]byte(out), &v); code != 0 || err != nil || !v.AllMail || !strings.Contains(v.Note, "not only the inbox") {
		t.Fatalf("%d %v %+v", code, err, v)
	}
	// An inbox account does not say it.
	p = &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(6)}
	_, out, _ = runSenders(t, p, "senders", "--in", "Work", "--filter", "from:e")
	if strings.Contains(out, "ALL mail") {
		t.Fatalf("an inbox count says it counts all mail:\n%s", out)
	}
	// A folder with no rows may be a Gmail label: the answer says so.
	p = &pagedMail{fakeMail: &fakeMail{index: true}}
	_, out, _ = runSenders(t, p, "senders", "--in", "Work:INBOX", "--filter", "from:e")
	if !strings.Contains(out, "label") || !strings.Contains(out, "Gmail") {
		t.Fatalf("no hint for an empty folder:\n%s", out)
	}
	_, out, _ = runSenders(t, p, "senders", "--in", "Work", "--filter", "from:e")
	if strings.Contains(out, "label") {
		t.Fatalf("an empty account gives the label hint:\n%s", out)
	}
}

// F3: is:unread and is:read in the filter reach the search.
func TestSendersPassesReadAndUnreadOn(t *testing.T) {
	p := &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(3)}
	if code, _, _ := runSenders(t, p, "senders", "--in", "Work", "--filter", "from:e is:unread"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	for _, q := range p.queries {
		if !q.UnreadOnly || q.ReadOnly {
			t.Fatalf("a search without the unread flag: %+v", q)
		}
	}
	p = &pagedMail{fakeMail: &fakeMail{index: true}, rows: sendersRows(3)}
	runSenders(t, p, "senders", "--in", "Work", "--filter", "is:read after:2026/11/01")
	if len(p.queries) == 0 {
		t.Fatal("no search")
	}
	for _, q := range p.queries {
		if !q.ReadOnly || q.UnreadOnly {
			t.Fatalf("a search without the read flag: %+v", q)
		}
	}
}
