package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// Every address and subject here is made up.

type cliBatchMail struct {
	scripts int
}

func (m *cliBatchMail) SearchMessages(ctx context.Context, q mail.SearchQuery) (mail.SearchResult, error) {
	res := mail.SearchResult{Engine: "index"}
	if q.To != "" || q.Offset > 0 {
		return res, nil
	}
	for i := 1; i <= 2; i++ {
		res.Messages = append(res.Messages, mail.MessageSummary{
			ID: fmt.Sprintf("mref:Work:INBOX:%d", i), Subject: "Weekly \x1b]52;c;evil\x07 offers", Sender: "Shop <news@shop.example>",
			Date: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), Mailbox: "INBOX", Account: "Work",
		})
	}
	return res, nil
}

func (m *cliBatchMail) GetMessageUncut(ctx context.Context, id string, body bool) (mail.Message, error) {
	return mail.Message{ID: id, FromBroker: true, Bulk: true}, nil
}

func (m *cliBatchMail) ListMailboxes(ctx context.Context, account string) ([]mail.Mailbox, error) {
	return []mail.Mailbox{{Account: account, Name: "INBOX"}, {Account: account, Name: "Trash"}}, nil
}

func (m *cliBatchMail) IndexMailboxes(ctx context.Context) ([]mail.Mailbox, error) {
	var out []mail.Mailbox
	for _, a := range testAccounts {
		out = append(out, mail.Mailbox{Account: a.Name, Name: "INBOX"}, mail.Mailbox{Account: a.Name, Name: "Sent"})
	}
	return out, nil
}

func (m *cliBatchMail) RunBatchScript(ctx context.Context, script string) (string, error) {
	m.scripts++
	if strings.Contains(script, "make new mailbox") {
		return "created\n", nil
	}
	return "1\x1fdone\x1fm1@x.example\x1e2\x1fdone\x1fm2@x.example\x1e", nil
}

func (m *cliBatchMail) NoteBatch(string, map[string]any) {}

func batchCLI(t *testing.T, confirm bool) (func(args ...string) (int, string, string), *cliBatchMail) {
	t.Helper()
	t.Setenv(mail.NoScriptsEnv, "") // a run of the tests with it set must not change what they prove
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &cliBatchMail{}
	b := &mail.Batcher{
		Mail:     m,
		Accounts: func(context.Context) ([]mail.AccountInfo, error) { return testAccounts, nil },
		Gate:     func(context.Context) error { return nil },
		Confirm:  func(context.Context, mail.BatchDialog) (bool, error) { return confirm, nil },
		Dir:      dir,
		Now:      func() time.Time { return time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC) },
	}
	return func(args ...string) (int, string, string) {
		c, out, errOut := newTestCLI(&fakeMail{index: true})
		c.batch = b
		code := c.run(context.Background(), args)
		return code, out.String(), errOut.String()
	}, m
}

func TestBatchCommandProposeRunLogRestore(t *testing.T) {
	account := testAccounts[0].Name
	run, m := batchCLI(t, true)
	code, out, errOut := run("batch", "propose", "trash", "shop", "--account", account, "--max", "100", "--json")
	if code != 0 {
		t.Fatalf("propose: %d %s %s", code, out, errOut)
	}
	var got struct {
		Proposal batchProposalView `json:"proposal"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	p := got.Proposal
	if p.Count != 2 || len(p.ID) != 12 || p.To != "Trash" || len(p.Sample) != 2 || !strings.Contains(p.Next, "batch run "+p.ID) {
		t.Fatalf("proposal: %+v", p)
	}
	if strings.Contains(out, "\x1b") || strings.Contains(out, "\"items\"") {
		t.Fatalf("raw control text or the whole list in the output: %q", out)
	}
	if m.scripts != 0 {
		t.Fatal("propose ran a script")
	}
	code, out, _ = run("batch", "run", p.ID)
	if code != 0 || !strings.Contains(out, "trash 2 of 2") || !strings.Contains(out, "batch propose restore --batch "+p.ID) {
		t.Fatalf("run: %d %s", code, out)
	}
	code, out, _ = run("batch", "log", "--full", p.ID, "--json")
	if code != 0 || !strings.Contains(out, `"status": "done"`) || !strings.Contains(out, "news@shop.example") {
		t.Fatalf("log: %d %s", code, out)
	}
	code, out, _ = run("batch", "propose", "restore", "--json")
	if code != 0 || !strings.Contains(out, `"restore_of": "`+p.ID+`"`) {
		t.Fatalf("restore: %d %s", code, out)
	}
}

func TestBatchCommandRefusals(t *testing.T) {
	account := testAccounts[0].Name
	run, m := batchCLI(t, false)
	_, out, _ := run("batch", "propose", "trash", "shop", "--account", account, "--json")
	var got struct {
		Proposal batchProposalView `json:"proposal"`
	}
	json.Unmarshal([]byte(out), &got)
	code, out, _ := run("batch", "run", got.Proposal.ID, "--json")
	if code != 1 || !strings.Contains(out, "did not confirm") || m.scripts != 0 {
		t.Fatalf("declined run: %d %s scripts %d", code, out, m.scripts)
	}
	for _, args := range [][]string{
		{"batch"}, {"batch", "run"}, {"batch", "run", "a", "b"}, {"batch", "run", "abc", "--account", account},
		{"batch", "run", "--yes"}, {"batch", "run", got.Proposal.ID, "--force"}, {"batch", "propose"},
		{"batch", "delete", "everything"}, {"batch", "log", "0"}, {"batch", "propose", "trash", "x", "--account", account, "--max", "501"},
		{"batch", "propose", "restore", "--max", "5"}, {"batch", "log", "--max", "5"},
	} {
		if code, _, _ := run(args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	if code, _, errOut := run("batch", "run", "everything"); code != 1 || !strings.Contains(errOut, "only from a proposal") {
		t.Errorf("run with words: %d %s", code, errOut)
	}
	if code, _, errOut := run("batch", "propose", "trash", "--account", account); code != 1 || !strings.Contains(errOut, "never takes a whole inbox") {
		t.Errorf("propose with no filter: %d %s", code, errOut)
	}
	// Where there is no batch engine the command says so.
	c, _, _ := newTestCLI(&fakeMail{})
	if code := c.run(context.Background(), []string{"batch", "log"}); code != 2 {
		t.Errorf("no engine: exit %d", code)
	}
	if m.scripts != 0 {
		t.Fatal("a script ran in a refusal")
	}
}

func TestBatchCommandCreatesAFolderInAConfirmedMove(t *testing.T) {
	account := testAccounts[0].Name
	run, m := batchCLI(t, true)
	// Without --create a missing folder refuses, as before.
	code, _, errOut := run("batch", "propose", "move", "shop", "--account", account, "--to", "Invoices")
	if code != 1 || !strings.Contains(errOut, "no folder named exactly") || !strings.Contains(errOut, "--create") {
		t.Fatalf("no --create: %d %s", code, errOut)
	}
	// --create is for move only.
	for _, a := range []string{"trash", "read", "unread", "restore"} {
		if code, _, _ := run("batch", "propose", a, "shop", "--account", account, "--create"); code != 2 {
			t.Errorf("%s --create: exit %d, want 2", a, code)
		}
	}
	if code, _, _ := run("batch", "run", "abcdefabcdef", "--create"); code != 2 {
		t.Errorf("run --create: exit %d", code)
	}
	// Text: it says the folder does not exist and will be created.
	code, out, errOut := run("batch", "propose", "move", "shop", "--account", account, "--to", "Invoices", "--create")
	if code != 0 || !strings.Contains(out, "does not exist") || !strings.Contains(out, "will be created") || !strings.Contains(out, "Invoices") {
		t.Fatalf("propose --create: %d %s %s", code, out, errOut)
	}
	code, out, _ = run("batch", "propose", "move", "shop", "--account", account, "--to", "Invoices", "--create", "--json")
	var got struct {
		Proposal batchProposalView `json:"proposal"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || code != 0 {
		t.Fatalf("%v %d %s", err, code, out)
	}
	p := got.Proposal
	if !p.NewFolder || p.To != "Invoices" || !strings.Contains(p.Next, "will be created") || m.scripts != 0 {
		t.Fatalf("proposal %+v scripts %d", p, m.scripts)
	}
	code, out, _ = run("batch", "run", p.ID, "--json")
	if code != 0 || !strings.Contains(out, `"new_folder": true`) || m.scripts != 3 { // the look pass, the new folder, the move
		t.Fatalf("run: %d %s scripts %d", code, out, m.scripts)
	}
	// A bad name is refused by the binary, whatever the caller sent.
	for _, bad := range []string{"a/b", "Inbox", "x\ny"} {
		if code, _, _ := run("batch", "propose", "move", "shop", "--account", account, "--to", bad, "--create"); code != 1 {
			t.Errorf("--to %q --create: exit %d, want 1", bad, code)
		}
	}
}
