package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// countingScripts stands in for AppleScript and counts every script.
type countingScripts struct{ n atomic.Int32 }

func (r *countingScripts) Run(context.Context, string) (string, error) {
	r.n.Add(1)
	return "", nil
}

type offGate struct {
	channel string
	asked   *atomic.Int32
}

func (g offGate) Check(context.Context) error {
	g.asked.Add(1)
	return mail.ErrSwitchedOff{Channel: g.channel}
}

// offBroker answers every request with the refusal `off`.
func offBroker(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "xgp")
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(dir, 0o700)
	t.Cleanup(func() { os.RemoveAll(dir) })
	path := filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	var n atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n.Add(1)
			go func() {
				defer c.Close()
				buf := make([]byte, 65536)
				c.Read(buf)
				c.Write([]byte(`{"ok":false,"code":"off","message":"mail.apple-cli is off"}` + "\n"))
			}()
		}
	}()
	return path, &n
}

// enforcedSetup is a real setup on a Mac where XCOM enforces the switches and
// the switch is off: a stand-in gate says off, a stand-in broker says off,
// and a stand-in runner counts every script that would reach Mail.
func enforcedSetup(t *testing.T, channel string) (*setup, *countingScripts, *atomic.Int32) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	// An index file the tool could open directly if it tried.
	idx := filepath.Join(home, "Envelope Index")
	os.WriteFile(idx, []byte("not used"), 0o644)
	t.Setenv("APPLE_MAIL_MCP_INDEX", idx)
	allow := filepath.Join(home, "Library", "Application Support", "apple-mail-mcp")
	os.MkdirAll(allow, 0o755)
	os.WriteFile(filepath.Join(allow, "allowed-recipients.txt"), []byte("friend@x.example\n"), 0o644)
	// A fresh account list on disk, which must not be handed out (G-5).
	caches := filepath.Join(home, "Library", "Caches", "apple-mail-mcp")
	os.MkdirAll(caches, 0o755)
	os.WriteFile(filepath.Join(caches, "accounts.json"), []byte(`{"fetched":"`+time.Now().UTC().Format(time.RFC3339)+`","accounts":[{"id":"A","name":"Work","addresses":["me@x.example"],"enabled":true}]}`), 0o644)

	sock, _ := offBroker(t)
	scripts := &countingScripts{}
	var asked atomic.Int32
	oldSock, oldRunner, oldEnf, oldGate := brokerSocket, newScriptRunner, xcomEnforced, newGate
	brokerSocket = func() (string, error) { return sock, nil }
	newScriptRunner = func() mail.ScriptRunner { return scripts }
	xcomEnforced = func() bool { return true }
	newGate = func(ch string) gateChecker { return offGate{channel: ch, asked: &asked} }
	t.Cleanup(func() { brokerSocket, newScriptRunner, xcomEnforced, newGate = oldSock, oldRunner, oldEnf, oldGate })

	st, err := newSetup(slog.New(slog.NewTextHandler(io.Discard, nil)), "auto", channel)
	if err != nil {
		t.Fatal(err)
	}
	return st, scripts, &asked
}

func refusedForOff(err error, out string) bool {
	s := out
	if err != nil {
		s += err.Error()
	}
	return strings.Contains(s, "switched_off:") || strings.Contains(s, "XCOM Broker refused (off)")
}

// Every way in that went around the switch in 0.8.1 (Security re-verdict,
// 2026-11-15) now stops with the switch off, and no script reaches Mail.
func TestOffSwitchStopsEveryWayIn(t *testing.T) {
	st, scripts, asked := enforcedSetup(t, mail.BrokerChannelCLI)
	if st.index != nil {
		t.Fatal("the index was opened directly on an enforced Mac")
	}

	// The command line.
	for _, args := range [][]string{
		{"accounts"},
		{"emails"},
		{"emails", "Kula:INBOX", "--filter", "is:unread"},
		{"search", "--filter", "newer_than:7d"},
		{"search", "a"},
		{"search", "invoice"},
		{"search", "invoice", "--page", "12"},
		{"search", "one two three four five six seven eight nine"},
		{"read", "mref:Work:INBOX:5"},
		{"read", "5"},
		{"thread", "5"},
		{"attachment", "mref:Work:INBOX:5"},
		{"attachment", "mref:Work:INBOX:5", "1", "--text"},
		{"attachment", "mref:Work:INBOX:5", "1", "--save"},
		{"senders", "--in", "Work", "--filter", "from:alice"},
		{"senders", "--in", "Work"},
		{"unread"},
		{"unread", "Work"},
		{"folders"},
		{"folders", "Work"},
		{"move", "mref:Work:INBOX:5", "Archive"},
		{"draft", "--to", "friend@x.example", "--subject", "Hi", "--body", "Hello"},
		{"draft", "--reply-to", "mref:Work:INBOX:5", "--body", "Hello"},
	} {
		var out, errOut bytes.Buffer
		c := newCLIFor(st, "apple-mail", &out, &errOut, strings.NewReader(""), false)
		code := c.run(context.Background(), args)
		text := out.String() + errOut.String()
		// A 1-letter text or a page past row 500 is refused before
		// anything is asked, because only the index could answer it.
		early := strings.Contains(text, "needs_index:") && (args[1] == "a" || len(args) > 2 && args[2] == "--page")
		if code == 0 || !(refusedForOff(nil, text) || early) {
			t.Errorf("%v: exit %d, not refused for off:\n%s%s", args, code, out.String(), errOut.String())
		}
	}

	// The MCP tools call the same client.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cl := st.client
	_, err := cl.SearchMessages(ctx, mail.SearchQuery{})
	check := func(what string, err error) {
		t.Helper()
		if !refusedForOff(err, "") {
			t.Errorf("%s: %v", what, err)
		}
	}
	check("search_messages {}", err)
	_, err = cl.SearchMessages(ctx, mail.SearchQuery{UnreadOnly: true})
	check("search_messages unread_only", err)
	_, err = cl.SearchMessages(ctx, mail.SearchQuery{SubjectContains: "a"})
	check("search_messages 1 letter", err)
	_, err = cl.GetMessage(ctx, "mref:Work:INBOX:5", true)
	check("get_message", err)
	_, err = cl.ReadAttachment(ctx, "mref:Work:INBOX:5", 1, 0)
	check("read_attachment", err)
	_, err = cl.GetUnreadCount(ctx, "")
	check("get_unread_count", err)
	_, err = cl.ListMailboxes(ctx, "Work")
	check("list_mailboxes", err)
	_, err = cl.ListAccounts(ctx)
	check("list_accounts", err)
	_, err = cl.CreateDraft(ctx, mail.ComposeInput{To: []string{"friend@x.example"}, Subject: "Hi", Body: "Hello"})
	check("create_draft", err)
	_, err = cl.ReplyDraft(ctx, mail.ReplyInput{MessageID: "mref:Work:INBOX:5", Body: "Hello"})
	check("reply_draft", err)
	check("move_message", cl.MoveMessage(ctx, "mref:Work:INBOX:5", "Archive"))
	_, err = cl.SaveAttachmentTo(ctx, "mref:Work:INBOX:5", 1, st.save.Default)
	check("save_attachment", err)

	if n := scripts.n.Load(); n != 0 {
		t.Fatalf("%d scripts reached Mail with the switch off", n)
	}
	if asked.Load() == 0 {
		t.Fatal("the gate was never asked")
	}
}

// The MCP server's channel is gated the same way.
func TestOffSwitchStopsTheMCPChannel(t *testing.T) {
	st, scripts, _ := enforcedSetup(t, mail.BrokerChannelMCP)
	_, err := st.client.SearchMessages(context.Background(), mail.SearchQuery{})
	if !strings.Contains(err.Error(), "switched_off: "+mail.BrokerChannelMCP) || scripts.n.Load() != 0 {
		t.Fatalf("%v, %d scripts", err, scripts.n.Load())
	}
}

// A named engine would skip the broker: refused on an enforced Mac.
func TestEnforcedMacAllowsOnlyTheAutoEngine(t *testing.T) {
	enforcedSetup(t, mail.BrokerChannelCLI) // sets the stand-ins
	for _, engine := range []string{"index", "mail", "bogus"} {
		if _, err := newSetup(slog.New(slog.NewTextHandler(io.Discard, nil)), engine, mail.BrokerChannelCLI); err == nil || !strings.Contains(err.Error(), "not allowed on this Mac") {
			t.Fatalf("--search-engine %s: %v", engine, err)
		}
	}
}

// The doctor asks the gate before it touches Mail, and says what it found.
func TestDoctorAsksTheGateFirst(t *testing.T) {
	st, scripts, asked := enforcedSetup(t, mail.BrokerChannelCLI)
	r := runDoctor(context.Background(), st.home, st.cachePath, st.save, st.channel)
	if !strings.HasPrefix(r.XcomSwitch, "switched_off: mail.apple-cli") || r.Automation != "not checked: the XCOM switch did not allow it" {
		t.Fatalf("doctor: switch %q, automation %q", r.XcomSwitch, r.Automation)
	}
	if r.Index == "readable" || r.IndexPath != "" {
		t.Fatalf("the doctor read the index directly: %q %q", r.Index, r.IndexPath)
	}
	if asked.Load() == 0 || scripts.n.Load() != 0 {
		t.Fatalf("gate asked %d, scripts %d", asked.Load(), scripts.n.Load())
	}
}

// The hidden check commands read the index directly: refused on an enforced
// Mac (E-9).
func TestHiddenChecksAreRefusedOnAnEnforcedMac(t *testing.T) {
	enforcedSetup(t, mail.BrokerChannelCLI)
	if err := runIndexCheck([]string{"--deep"}); err != errNotWhileEnforced {
		t.Fatalf("index-check: %v", err)
	}
	if err := runAttachmentCheck(); err != errNotWhileEnforced {
		t.Fatalf("attachment-check: %v", err)
	}
}

// A background job sets APPLE_MAIL_NO_SCRIPTS: the setup then never hands a
// script to the runner that drives Mail, whether XCOM enforces the switches
// or not. The gate is still asked first where it is enforced. Since 0.10.0
// any value that is not empty after trimming and is not 0 counts:
// 1, true, yes and " 1" alike.
func TestNoScriptsRunNeverDrivesMail(t *testing.T) {
	for _, value := range []string{"1", "true", "yes", " 1", "on"} {
		for _, enforced := range []bool{false, true} {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv(mail.NoScriptsEnv, value)
			scripts := &countingScripts{}
			var asked atomic.Int32
			oldSock, oldRunner, oldEnf, oldGate := brokerSocket, newScriptRunner, xcomEnforced, newGate
			brokerSocket = func() (string, error) { return filepath.Join(home, "no.sock"), nil }
			newScriptRunner = func() mail.ScriptRunner { return scripts }
			xcomEnforced = func() bool { return enforced }
			newGate = func(ch string) gateChecker { return onGate{asked: &asked} }
			st, err := newSetup(slog.New(slog.NewTextHandler(io.Discard, nil)), "auto", mail.BrokerChannelCLI)
			brokerSocket, newScriptRunner, xcomEnforced, newGate = oldSock, oldRunner, oldEnf, oldGate
			if err != nil {
				t.Fatal(err)
			}
			_, err = st.client.GetMessageUncutViaMail(context.Background(), "mref:Work:INBOX:7", true)
			if !errors.Is(err, mail.ErrNoScripts) || scripts.n.Load() != 0 {
				t.Fatalf("value %q, enforced=%v: %v, %d scripts reached Mail", value, enforced, err, scripts.n.Load())
			}
			if enforced && asked.Load() == 0 {
				t.Fatal("the gate was not asked")
			}
		}
	}
	// An empty value and 0 leave the tool as it was.
	for _, value := range []string{"", "0", "  0  ", "  "} {
		t.Setenv(mail.NoScriptsEnv, value)
		home := t.TempDir()
		t.Setenv("HOME", home)
		scripts := &countingScripts{}
		oldSock, oldRunner, oldEnf := brokerSocket, newScriptRunner, xcomEnforced
		brokerSocket = func() (string, error) { return filepath.Join(home, "no.sock"), nil }
		newScriptRunner = func() mail.ScriptRunner { return scripts }
		xcomEnforced = func() bool { return false }
		st, err := newSetup(slog.New(slog.NewTextHandler(io.Discard, nil)), "mail", mail.BrokerChannelCLI)
		brokerSocket, newScriptRunner, xcomEnforced = oldSock, oldRunner, oldEnf
		if err != nil {
			t.Fatal(err)
		}
		st.client.GetMessageUncutViaMail(context.Background(), "mref:Work:INBOX:7", true)
		if scripts.n.Load() == 0 {
			t.Fatalf("value %q: the runner was replaced without the switch", value)
		}
	}
}

// The three commands that used to skip the runner honour the setting too: the
// doctor does not probe Mail, and index-check --deep and attachment-check
// refuse before anything is scripted.
func TestNoScriptsReachesTheDirectPaths(t *testing.T) {
	for _, value := range []string{"1", "true", "yes", " 1"} {
		t.Setenv(mail.NoScriptsEnv, value)
		if err := runDeepCheck(context.Background(), "/nowhere/Envelope Index"); !errors.Is(err, mail.ErrNoScripts) {
			t.Errorf("%q: index-check --deep: %v", value, err)
		}
		if err := runAttachmentCheck(); !errors.Is(err, mail.ErrNoScripts) {
			t.Errorf("%q: attachment-check: %v", value, err)
		}
		home := t.TempDir()
		r := runDoctor(context.Background(), home, filepath.Join(home, "accounts.json"), saveFolders(home), mail.BrokerChannelCLI)
		if !strings.Contains(r.Automation, "may not drive Mail") {
			t.Errorf("%q: doctor automation: %q", value, r.Automation)
		}
	}
}

type onGate struct{ asked *atomic.Int32 }

func (g onGate) Check(context.Context) error {
	g.asked.Add(1)
	return nil
}
