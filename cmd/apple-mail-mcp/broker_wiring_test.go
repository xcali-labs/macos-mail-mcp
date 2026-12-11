package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// A fake broker that answers every request with an empty mailbox list and
// counts the connections.
func fakeBrokerSocket(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "xbw")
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
				buf := make([]byte, 4096)
				c.Read(buf)
				c.Write([]byte(`{"ok":true,"result":{"mailboxes":[],"more":false,"features":{"flagged":true,"conversations":true,"summaries":true,"attachments":true,"recipients":true,"recipient_types":true}}}` + "\n"))
			}()
		}
	}()
	return path, &n
}

// noMailRunner stands in for AppleScript: it counts the scripts it is given
// and runs none, so this test never talks to the real Mail.
type noMailRunner struct{ calls atomic.Int32 }

func (r *noMailRunner) Run(context.Context, string) (string, error) {
	r.calls.Add(1)
	return "", errors.New("no Mail in tests")
}

// The broker is asked on auto, and skipped when the engine is named.
func TestBrokerIsAskedOnAutoAndSkippedWhenTheEngineIsNamed(t *testing.T) {
	t.Setenv(mail.NoScriptsEnv, "") // the test drives a fake Mail; the switch would refuse it
	sock, conns := fakeBrokerSocket(t)
	old := brokerSocket
	brokerSocket = func() (string, error) { return sock, nil }
	defer func() { brokerSocket = old }()
	runner := &noMailRunner{}
	oldRunner := newScriptRunner
	newScriptRunner = func() mail.ScriptRunner { return runner }
	defer func() { newScriptRunner = oldRunner }()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("APPLE_MAIL_MCP_INDEX", filepath.Join(t.TempDir(), "no-such-index"))
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	for _, tc := range []struct {
		engine string
		asked  bool
	}{{"auto", true}, {"index", false}, {"mail", false}} {
		before := conns.Load()
		st, err := newSetup(logger, tc.engine, mail.BrokerChannelCLI)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		st.client.SearchMessages(ctx, mail.SearchQuery{SubjectContains: "lunch"})
		cancel()
		if got := conns.Load() > before; got != tc.asked {
			t.Fatalf("engine %q: broker asked = %v, want %v", tc.engine, got, tc.asked)
		}
	}
	// The mail engine went to the stand-in, which proves no real script ran.
	if runner.calls.Load() == 0 {
		t.Fatal("the mail engine never reached the stand-in runner")
	}
}
