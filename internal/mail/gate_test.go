package mail

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeXcom makes a stand-in xcom in a temp folder that runs body, plus a
// stand-in system folder. Owners cannot be root in a test, so the gate's
// owner check is off; the mode and link checks stay on.
func fakeXcom(t *testing.T, body string) *XcomGate {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	sys := filepath.Join(dir, "etc-xcom")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sys, 0o755); err != nil {
		t.Fatal(err)
	}
	x := filepath.Join(bin, "xcom")
	if err := os.WriteFile(x, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &XcomGate{Channel: BrokerChannelCLI, Binary: x, System: sys, Timeout: time.Second}
}

func TestXcomGateReadsTheExitCode(t *testing.T) {
	ctx := context.Background()
	if err := fakeXcom(t, `[ "$1 $2" = "check mail.apple-cli" ] || exit 9; exit 0`).Check(ctx); err != nil {
		t.Fatalf("exit 0: %v", err)
	}
	var off ErrSwitchedOff
	if err := fakeXcom(t, "exit 3").Check(ctx); !errors.As(err, &off) || off.Channel != BrokerChannelCLI {
		t.Fatalf("exit 3: %v", err)
	}
	for code, want := range map[string]string{"1": "exit 1", "4": "not from this host", "5": "not for this agent", "7": "unknown channel", "9": "exit 9"} {
		var ref ErrGateRefused
		if err := fakeXcom(t, "exit "+code).Check(ctx); !errors.As(err, &ref) || ref.Reason != want {
			t.Fatalf("exit %s: %v", code, err)
		}
	}
}

func TestXcomGateRunsWithNothingFromThisProcess(t *testing.T) {
	out := filepath.Join(t.TempDir(), "env")
	g := fakeXcom(t, `{ /usr/bin/env; echo "PWD=$(/bin/pwd)"; } > "`+out+`"; exit 0`)
	t.Setenv("HOME", "/Users/someone")
	t.Setenv("XCOM_STATE", "/tmp/fake-state.json")
	t.Setenv("PATH", t.TempDir()+":"+os.Getenv("PATH"))
	if err := g.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	for _, bad := range []string{"HOME=", "XCOM_", "PATH=/"} {
		if strings.Contains(got, bad) {
			t.Fatalf("xcom saw %q from this process:\n%s", bad, got)
		}
	}
	if !strings.Contains(got, "PWD=/\n") {
		t.Fatalf("xcom did not run in /:\n%s", got)
	}
}

func TestXcomGateRefusesWhatItCannotTrust(t *testing.T) {
	ctx := context.Background()
	var ref ErrGateRefused
	g := fakeXcom(t, "exit 0")
	os.Chmod(g.Binary, 0o775)
	if err := g.Check(ctx); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "can be changed by others") {
		t.Fatalf("group-writable xcom: %v", err)
	}
	g = fakeXcom(t, "exit 0")
	os.Chmod(filepath.Dir(g.Binary), 0o777)
	if err := g.Check(ctx); !errors.As(err, &ref) {
		t.Fatalf("writable bin folder: %v", err)
	}
	g = fakeXcom(t, "exit 0")
	link := filepath.Join(filepath.Dir(g.Binary), "xcom-link")
	os.Symlink(g.Binary, link)
	g.Binary = link
	if err := g.Check(ctx); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "is a link") {
		t.Fatalf("linked xcom: %v", err)
	}
	g = fakeXcom(t, "exit 0")
	os.Remove(g.System)
	if err := g.Check(ctx); !errors.As(err, &ref) {
		t.Fatalf("no system folder: %v", err)
	}
	g = fakeXcom(t, "exit 0")
	g.checkOwner = true // the temp files are not root's
	if err := g.Check(ctx); !errors.As(err, &ref) || !strings.Contains(ref.Reason, "not owned by root") {
		t.Fatalf("owner check: %v", err)
	}
	g = fakeXcom(t, "exec /bin/sleep 5")
	g.Timeout = 200 * time.Millisecond
	start := time.Now()
	err := g.Check(ctx)
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "no answer within") || time.Since(start) > 3*time.Second {
		t.Fatalf("slow xcom: %v after %s", err, time.Since(start))
	}
	if isTimeoutErr(err) {
		t.Fatal("a gate refusal must never look like a busy Mail")
	}
}

type countRunner struct{ n atomic.Int32 }

func (r *countRunner) Run(context.Context, string) (string, error) {
	r.n.Add(1)
	return "", nil
}

type stubGate struct{ err error }

func (g stubGate) Check(context.Context) error { return g.err }

func TestGatedRunnerRunsNothingWithoutAYes(t *testing.T) {
	inner := &countRunner{}
	for _, err := range []error{ErrSwitchedOff{Channel: "c"}, ErrGateRefused{Channel: "c", Reason: "r"}} {
		g := &GatedRunner{Inner: inner, Gate: stubGate{err}}
		if _, got := g.Run(context.Background(), "tell application \"Mail\" to quit"); !IsGateError(got) {
			t.Fatalf("got %v", got)
		}
	}
	if inner.n.Load() != 0 {
		t.Fatalf("%d scripts ran", inner.n.Load())
	}
	g := &GatedRunner{Inner: inner, Gate: stubGate{nil}}
	if _, err := g.Run(context.Background(), "x"); err != nil || inner.n.Load() != 1 {
		t.Fatalf("a yes did not run the script: %v", err)
	}
	// A switch that is off is never mistaken for a busy Mail that is waited on.
	c := NewClient(&GatedRunner{Inner: inner, Gate: stubGate{ErrSwitchedOff{Channel: "c"}}}, nil)
	c.waitBudget = time.Minute
	start := time.Now()
	if _, err := c.ListAccounts(context.Background()); !IsGateError(err) || time.Since(start) > time.Second {
		t.Fatalf("list accounts: %v after %s", err, time.Since(start))
	}
}

// Only a path that certainly does not exist means "not enforced". A path
// that cannot be looked at (a sandbox, a folder without search permission)
// counts as enforced (G-1, G-9).
func TestXcomEnforcedFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if xcomEnforcedAt(filepath.Join(dir, "nothing-here")) {
		t.Fatal("a missing path counted as enforced")
	}
	if !xcomEnforcedAt(dir) {
		t.Fatal("an existing folder did not count as enforced")
	}
	locked := filepath.Join(dir, "locked")
	if err := os.MkdirAll(filepath.Join(locked, "xcom"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.Chmod(locked, 0)
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if _, err := os.Lstat(filepath.Join(locked, "xcom")); err == nil || errors.Is(err, fs.ErrNotExist) {
		t.Skipf("cannot make an unreadable path here: %v", err)
	}
	if !xcomEnforcedAt(filepath.Join(locked, "xcom")) {
		t.Fatal("a path that cannot be looked at counted as not enforced")
	}
}

type switchGate struct {
	off   atomic.Bool
	asked atomic.Int32
}

func (g *switchGate) Check(context.Context) error {
	g.asked.Add(1)
	if g.off.Load() {
		return ErrSwitchedOff{Channel: "mail.apple-mcp"}
	}
	return nil
}

// The kept text of the last attachment is served only after the gate says
// yes again, and a no empties it (G-2).
func TestKeptAttachmentTextAsksTheGate(t *testing.T) {
	inner := &countRunner{}
	gate := &switchGate{}
	c := NewClient(&GatedRunner{Inner: inner, Gate: gate}, nil)
	c.waitBudget = 0
	text := AttachmentText{Text: strings.Repeat("x", 30000), TotalChars: 30000, Name: "a.pdf"}
	c.attCache.put("mref:Work:INBOX:5", 1, text)

	got, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:5", 1, 0)
	if err != nil || got.NextStart == 0 || gate.asked.Load() != 1 {
		t.Fatalf("switch on: %v, next %d, gate asked %d", err, got.NextStart, gate.asked.Load())
	}
	gate.off.Store(true)
	if _, err := c.ReadAttachment(context.Background(), "mref:Work:INBOX:5", 1, got.NextStart); !IsGateError(err) {
		t.Fatalf("switch off, next window: %v", err)
	}
	if _, err := c.AttachmentFullText(context.Background(), "mref:Work:INBOX:5", 1); !IsGateError(err) {
		t.Fatalf("switch off, whole text: %v", err)
	}
	if _, ok := c.attCache.get("mref:Work:INBOX:5", 1); ok {
		t.Fatal("the kept text survived a no from the gate")
	}
	if inner.n.Load() != 0 {
		t.Fatalf("%d scripts ran", inner.n.Load())
	}
}

// A kept account list is handed out only after the gate says yes, and a
// refusal never falls back to the old list (G-5).
func TestKeptAccountListAsksTheGate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounts.json")
	os.WriteFile(path, []byte(`{"fetched":"`+time.Now().UTC().Format(time.RFC3339)+`","accounts":[{"id":"A","name":"Work","addresses":["me@x.example"],"enabled":true}]}`), 0o644)
	gate := &switchGate{}
	fetched := 0
	cache := NewAccountCache(path, func(context.Context) ([]AccountInfo, error) {
		fetched++
		return nil, ErrSwitchedOff{Channel: "mail.apple-cli"}
	})
	cache.UseGate(gate.Check)
	if got, err := cache.List(context.Background()); err != nil || len(got) != 1 {
		t.Fatalf("switch on: %v %v", got, err)
	}
	gate.off.Store(true)
	for _, call := range []func(context.Context) ([]AccountInfo, error){cache.List, cache.Refresh} {
		if got, err := call(context.Background()); !IsGateError(err) || got != nil {
			t.Fatalf("switch off: %v %v", got, err)
		}
	}
	if _, err := cache.IDs(context.Background()); !IsGateError(err) {
		t.Fatalf("ids: %v", err)
	}
	// Without a gate on the cache, a gate refusal from Mail still does not
	// hand out the old list.
	plain := NewAccountCache(path, func(context.Context) ([]AccountInfo, error) {
		return nil, ErrSwitchedOff{Channel: "mail.apple-cli"}
	})
	plain.maxAge = 0
	if got, err := plain.List(context.Background()); !IsGateError(err) || got != nil {
		t.Fatalf("stale list after a refusal: %v %v", got, err)
	}
}

// On a busy Mac `xcom check` itself takes seconds (2.08 s on 2026-11-27, 4.55
// to 4.84 s at load 315 on 2026-11-29), so the gate of a real run waits 8 s,
// and still says no when xcom does not answer.
func realGate(t *testing.T, body string) *XcomGate {
	t.Helper()
	g := fakeXcom(t, body)
	d := NewXcomGate(BrokerChannelCLI) // the timeout and the rest of a real gate
	g.Timeout = d.Timeout
	return g
}

func TestXcomGateAllowsAnAnswerAtSevenSeconds(t *testing.T) {
	start := time.Now()
	if err := realGate(t, "/bin/sleep 7; exit 0").Check(context.Background()); err != nil {
		t.Fatalf("a xcom that answers after 7 s was refused: %v", err)
	}
	if took := time.Since(start); took < 6500*time.Millisecond {
		t.Fatalf("answered after %s: the test did not wait", took)
	}
}

func TestXcomGateRefusesWhenNoAnswerComesByNineSeconds(t *testing.T) {
	var ref ErrGateRefused
	start := time.Now()
	// It would say yes at 9 s. The gate has said no by then.
	err := realGate(t, "exec /bin/sleep 9").Check(context.Background())
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "no answer within 8s") {
		t.Fatalf("a xcom that answers only after 9 s: %v", err)
	}
	if took := time.Since(start); took < 7500*time.Millisecond || took > 9*time.Second {
		t.Fatalf("gave up after %s", took)
	}
	if isTimeoutErr(err) {
		t.Fatal("a gate refusal must never look like a busy Mail")
	}
}

// The exit codes keep their meaning with the longer wait.
func TestXcomGateExitCodesKeepTheirMeaningAtTheRealWait(t *testing.T) {
	ctx := context.Background()
	if err := realGate(t, "exit 0").Check(ctx); err != nil {
		t.Fatalf("exit 0: %v", err)
	}
	var off ErrSwitchedOff
	if err := realGate(t, "exit 3").Check(ctx); !errors.As(err, &off) {
		t.Fatalf("exit 3: %v", err)
	}
	for code, want := range map[string]string{"4": "not from this host", "5": "not for this agent", "7": "unknown channel", "1": "exit 1", "9": "exit 9"} {
		var ref ErrGateRefused
		if err := realGate(t, "exit "+code).Check(ctx); !errors.As(err, &ref) || ref.Reason != want {
			t.Fatalf("exit %s: %v", code, err)
		}
	}
}

// The one constant: the real gate and the zero-value fallback both use it, and
// nothing a caller or the environment holds can change it.
func TestXcomGateWaitIsOneConstant(t *testing.T) {
	t.Setenv("APPLE_MAIL_GATE_WAIT", "1ms")
	t.Setenv("APPLE_MAIL_XCOM_TIMEOUT", "1ms")
	if GateWait != 8*time.Second || NewXcomGate("c").Timeout != GateWait {
		t.Fatalf("GateWait %s, real gate %s", GateWait, NewXcomGate("c").Timeout)
	}
	// A gate with no timeout set falls back to the same constant.
	g := fakeXcom(t, "/bin/sleep 9; exit 0")
	g.Timeout = 0
	start := time.Now()
	err := g.Check(context.Background())
	var ref ErrGateRefused
	if !errors.As(err, &ref) || !strings.Contains(ref.Reason, "no answer within 8s") || time.Since(start) > 9*time.Second {
		t.Fatalf("zero timeout: %v after %s", err, time.Since(start))
	}
}
