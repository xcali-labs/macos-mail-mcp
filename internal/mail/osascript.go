package mail

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	defaultTimeout = 90 * time.Second
	timeoutEnvVar  = "APPLE_MAIL_MCP_TIMEOUT"
)

type ExecError struct {
	ExitCode int
	Stderr   string
	Script   string
}

func (e *ExecError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("osascript failed (exit=%d): %s", e.ExitCode, e.Stderr)
}

type ScriptRunner interface {
	Run(ctx context.Context, script string) (string, error)
}

// NoScriptsEnv, set, makes a run that never drives the Mail app. It is for
// background jobs: nothing there can answer a permission question, and macOS
// asks one the first time a program scripts Mail. Search, thread and read then
// go through XCOM Broker alone; what needs Mail fails with ErrNoScripts. Any
// value that is not empty after trimming and is not 0 switches scripts off:
// 1, true, yes and " 1" alike.
const NoScriptsEnv = "APPLE_MAIL_NO_SCRIPTS"

// NoScriptsOn says whether APPLE_MAIL_NO_SCRIPTS switches scripts off.
func NoScriptsOn() bool { return noScriptsValue(os.Getenv(NoScriptsEnv)) }

func noScriptsValue(v string) bool {
	v = strings.TrimSpace(v)
	return v != "" && v != "0"
}

// ErrNoScripts is what such a run gets in place of a script's answer.
var ErrNoScripts = errors.New("this needs the Mail app, and this run may not drive it (APPLE_MAIL_NO_SCRIPTS is set)")

// NoScriptRunner refuses every script.
type NoScriptRunner struct{}

func (NoScriptRunner) Run(context.Context, string) (string, error) { return "", ErrNoScripts }

type OsaScriptRunner struct {
	timeout time.Duration
}

func NewOsaScriptRunnerFromEnv() *OsaScriptRunner {
	return &OsaScriptRunner{timeout: parseTimeout()}
}

func parseTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(timeoutEnvVar))
	if raw == "" {
		return defaultTimeout
	}
	if d, err := time.ParseDuration(raw); err == nil && d > 0 {
		return d
	}
	if seconds, err := strconv.Atoi(raw); err == nil && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return defaultTimeout
}

// timeoutFor is the limit for one script: the runner's own, or more when the
// script waits for Mail to save a draft with files and asks for more time (see
// withMinScriptTimeout). A longer limit the user set stays.
func (r *OsaScriptRunner) timeoutFor(ctx context.Context) time.Duration {
	timeout := defaultTimeout
	if r != nil && r.timeout > 0 {
		timeout = r.timeout
	}
	if min := minScriptTimeout(ctx); min > timeout {
		timeout = min
	}
	return timeout
}

func (r *OsaScriptRunner) Run(ctx context.Context, script string) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := r.timeoutFor(ctx)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, "/usr/bin/osascript", "-e", script)
	output, err := cmd.Output()
	if err == nil {
		return strings.TrimSpace(string(output)), nil
	}
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return "", fmt.Errorf("osascript timeout after %s", timeout)
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		execErr := &ExecError{
			ExitCode: exitCode(exitErr),
			Stderr:   strings.TrimSpace(string(exitErr.Stderr)),
			Script:   script,
		}
		if execErr.Stderr == "" {
			execErr.Stderr = err.Error()
		}
		return "", execErr
	}
	return "", fmt.Errorf("run osascript: %w", err)
}

func exitCode(err *exec.ExitError) int {
	if err == nil {
		return 1
	}
	if status, ok := err.Sys().(syscall.WaitStatus); ok {
		return status.ExitStatus()
	}
	return 1
}
