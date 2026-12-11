package mail

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// The XCOM gate (0.8.3). On a Mac where XCOM enforces the switches
// (/private/etc/xcom exists, made by root), every Mail script this tool runs
// first asks `xcom check <channel>`. A switch that is off stops everything:
// searches, reads, unread counts, folder lists, drafts and moves ("off stops
// everything"). On a Mac without that folder nothing
// changes.

// XcomSystemDir is the folder whose presence means XCOM enforces the switches.
const XcomSystemDir = "/private/etc/xcom"

// XcomBinary is the root-installed xcom the gate runs. It is never looked up
// on PATH.
const XcomBinary = "/usr/local/bin/xcom"

// ErrSwitchedOff is the gate saying the channel is switched off in XCOM.
type ErrSwitchedOff struct{ Channel string }

func (e ErrSwitchedOff) Error() string {
	return fmt.Sprintf("switched_off: %s is switched off in XCOM. Nothing was done; tell the user and do not look for another way.", e.Channel)
}

// ErrGateRefused is the gate saying no for any other reason, or failing to
// answer. It always refuses: a gate that cannot be asked is a no.
type ErrGateRefused struct {
	Channel string
	Reason  string
}

func (e ErrGateRefused) Error() string {
	return fmt.Sprintf("xcom_refused: the XCOM check for %s did not allow this (%s). Nothing was done.", e.Channel, e.Reason)
}

// IsGateError says whether err came from the gate.
func IsGateError(err error) bool {
	var off ErrSwitchedOff
	var ref ErrGateRefused
	return errors.As(err, &off) || errors.As(err, &ref)
}

// XcomEnforced says whether XCOM enforces the switches on this Mac. Only a
// path that certainly does not exist counts as not enforced: anything there,
// and any other error (a sandbox that denies looking at it, EPERM or EACCES),
// counts as enforced, so detection fails closed (G-1). The gate
// then checks the folder and the binary before every script. It is decided
// once per process.
func XcomEnforced() bool { return xcomEnforcedAt(XcomSystemDir) }

func xcomEnforcedAt(path string) bool {
	_, err := os.Lstat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// GateWait is how long the gate waits for `xcom check`. On a busy Mac the
// check itself took 2.08 s (measured 2026-11-27) and 4.55 to 4.84 s at load 315
// (2026-11-29), so 2 s refused every call and 6 s was too close. No answer
// within it still means no, and the refusal names the real number.
const GateWait = 8 * time.Second

// XcomGate runs `xcom check` for one channel.
type XcomGate struct {
	Channel string
	Binary  string        // XcomBinary unless a test sets it
	System  string        // XcomSystemDir unless a test sets it
	Timeout time.Duration // GateWait unless a test sets it
	// checkOwner is false only in tests, whose files cannot be owned by root.
	checkOwner bool
}

// NewXcomGate is the gate for channel with the real paths.
func NewXcomGate(channel string) *XcomGate {
	return &XcomGate{Channel: channel, Binary: XcomBinary, System: XcomSystemDir, Timeout: GateWait, checkOwner: true}
}

// rootOnly checks that path is not a link, is owned by root (when the gate
// checks owners) and cannot be written by group or others.
func (g *XcomGate) rootOnly(path string, wantDir bool) error {
	info, err := os.Lstat(path)
	if err != nil {
		return fmt.Errorf("%s is missing", path)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s is a link", path)
	}
	if wantDir != info.IsDir() || (!wantDir && !info.Mode().IsRegular()) {
		return fmt.Errorf("%s is not the expected kind of file", path)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s can be changed by others", path)
	}
	if g.checkOwner {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || st.Uid != 0 {
			return fmt.Errorf("%s is not owned by root", path)
		}
	}
	return nil
}

// Check asks xcom whether the channel may be used now. nil means yes.
func (g *XcomGate) Check(ctx context.Context) error {
	for _, c := range []struct {
		path string
		dir  bool
	}{{g.System, true}, {filepath.Dir(g.Binary), true}, {g.Binary, false}} {
		if err := g.rootOnly(c.path, c.dir); err != nil {
			return ErrGateRefused{Channel: g.Channel, Reason: err.Error()}
		}
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = GateWait
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, g.Binary, "check", g.Channel)
	cmd.Env = []string{} // empty, never this process's environment
	cmd.Dir = "/"
	// xcom's words are not read: only its exit code counts. No pipes, so a
	// child it leaves behind cannot hold the call open (G-8).
	cmd.Stdout, cmd.Stderr = nil, nil
	cmd.WaitDelay = 200 * time.Millisecond
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if cctx.Err() != nil && ctx.Err() == nil {
		return ErrGateRefused{Channel: g.Channel, Reason: fmt.Sprintf("no answer within %s", timeout)}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		switch exit.ExitCode() {
		case 3:
			return ErrSwitchedOff{Channel: g.Channel}
		case 4:
			return ErrGateRefused{Channel: g.Channel, Reason: "not from this host"}
		case 5:
			return ErrGateRefused{Channel: g.Channel, Reason: "not for this agent"}
		case 7:
			return ErrGateRefused{Channel: g.Channel, Reason: "unknown channel"}
		default:
			return ErrGateRefused{Channel: g.Channel, Reason: fmt.Sprintf("exit %d", exit.ExitCode())}
		}
	}
	return ErrGateRefused{Channel: g.Channel, Reason: "xcom could not be run"}
}

// GatedRunner asks the gate before every script. No script runs without a
// yes from the gate.
type GatedRunner struct {
	Inner ScriptRunner
	Gate  interface{ Check(context.Context) error }
}

// Allowed asks the gate without running a script, for what the client keeps
// from Mail.
func (g *GatedRunner) Allowed(ctx context.Context) error { return g.Gate.Check(ctx) }

func (g *GatedRunner) Run(ctx context.Context, script string) (string, error) {
	if err := g.Gate.Check(ctx); err != nil {
		return "", err
	}
	return g.Inner.Run(ctx, script)
}

// Allowed says whether the client may hand out what it kept from Mail: the
// XCOM gate's answer when the runner is gated, otherwise yes.
func (c *Client) Allowed(ctx context.Context) error { return c.allowed(ctx) }

func (c *Client) allowed(ctx context.Context) error {
	if g, ok := c.runner.(interface{ Allowed(context.Context) error }); ok {
		return g.Allowed(ctx)
	}
	return nil
}
