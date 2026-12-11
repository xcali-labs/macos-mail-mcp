package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"github.com/maximbilan/apple-mail-mcp-go/internal/health"
)

// cmdHealth checks the assistant's model connection.
//
//	health             check once and say what is wrong (changes nothing)
//	health --fix       the same, and restart the local proxy if that fixes it
//	health --auto      the background run: reacts to failed chats, probes on a
//	                   schedule, and notifies the user only when it matters
//	health --install   install the background run (LaunchAgent)
//	health --uninstall remove it
func (c *cli) cmdHealth(ctx context.Context, args []string) error {
	mode := ""
	for _, a := range args {
		switch a {
		case "--fix", "--auto", "--install", "--uninstall":
			if mode != "" {
				return usageError{"health takes one of --fix, --auto, --install, --uninstall"}
			}
			mode = a
		default:
			return usageError{fmt.Sprintf("health: unknown option %q", a)}
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	paths := health.DefaultPaths(home)
	cfg, err := health.LoadConfig(home, paths.Config)
	if err != nil {
		return err
	}
	switch mode {
	case "--install":
		return c.installHealthAgent(ctx, home, cfg)
	case "--uninstall":
		return c.uninstallHealthAgent(ctx, home)
	}

	// One run at a time: the background job and a manual run must never
	// restart the proxy or send an event twice.
	unlock, err := health.Lock(paths.State)
	if errors.Is(err, health.ErrBusy) && mode == "--auto" {
		return nil // the run already going does the work
	}
	if err != nil {
		return err
	}
	defer unlock()

	k := health.NewChecker(cfg, health.RealMac{})
	st := health.LoadState(paths.State)
	var r health.Result
	switch mode {
	case "--auto":
		r = k.Heal(ctx, &st, health.Options{Notify: true})
	case "--fix":
		r = k.Heal(ctx, &st, health.Options{Force: true})
	default:
		r = k.Check(ctx)
		st.Last = r
	}
	if err := health.SaveState(paths.State, st); err != nil {
		return err
	}
	if mode == "--auto" {
		return nil // the background run speaks through notifications only
	}
	if err := c.emit(map[string]any{"health": r, "config": map[string]string{"base_url": cfg.BaseURL, "model": cfg.Model, "proxy_app": cfg.ProxyApp}}, func(w io.Writer) {
		fmt.Fprintf(w, "Assistant: %s\n", r.Message)
		fmt.Fprintf(w, "Cause: %s\n", r.Cause)
		if r.Restarted {
			fmt.Fprintf(w, "Restarted: %s (fixed: %v)\n", cfg.ProxyApp, r.Fixed)
		}
		if r.Detail != "" {
			fmt.Fprintf(w, "Detail: %s\n", r.Detail)
		}
		fmt.Fprintf(w, "Checked: %s with model %s\n", cfg.BaseURL, cfg.Model)
	}); err != nil {
		return err
	}
	if !r.OK {
		return silentFail{}
	}
	return nil
}

// silentFail exits 1 without a second error line: the result already said why.
type silentFail struct{}

func (silentFail) Error() string { return "" }

func agentPlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", health.AgentLabel+".plist")
}

func (c *cli) installHealthAgent(ctx context.Context, home string, cfg health.Config) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if err := os.MkdirAll(filepath.Join(home, "Library", "Logs", "apple-mail-mcp"), 0o700); err != nil {
		return err
	}
	path := agentPlistPath(home)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(health.AgentPlist(exe, cfg, home)), 0o644); err != nil {
		return err
	}
	domain := "gui/" + strconv.Itoa(os.Getuid())
	_ = exec.CommandContext(ctx, "/bin/launchctl", "bootout", domain+"/"+health.AgentLabel).Run()
	if out, err := exec.CommandContext(ctx, "/bin/launchctl", "bootstrap", domain, path).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	return c.emit(map[string]string{"installed": path, "binary": exe}, func(w io.Writer) {
		fmt.Fprintf(w, "Installed %s\nIt checks at login, every 25 minutes (every 5 while the AI service is down) and right after a failed chat.\n", path)
	})
}

func (c *cli) uninstallHealthAgent(ctx context.Context, home string) error {
	domain := "gui/" + strconv.Itoa(os.Getuid())
	_ = exec.CommandContext(ctx, "/bin/launchctl", "bootout", domain+"/"+health.AgentLabel).Run()
	path := agentPlistPath(home)
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return c.emit(map[string]string{"removed": path}, func(w io.Writer) { fmt.Fprintf(w, "Removed %s\n", path) })
}
