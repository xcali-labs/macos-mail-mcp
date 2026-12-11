package health

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// RealMac drives the Mac with the system's own tools.
type RealMac struct{}

// appDirs are the only places an app is looked for (tests replace them).
var appDirs = func() []string {
	return []string{"/Applications", filepath.Join(os.Getenv("HOME"), "Applications")}
}

// procOps is how health sees and drives processes (tests replace it).
type procOps interface {
	list() string                        // `ps -axo pid=,comm=`
	exePath(pid int) string              // the file the process really runs
	startedAt(pid int) (time.Time, bool) // when the process started
	term(pid int) error                  // SIGTERM
	openBundle(ctx context.Context, id string) error
}

var procs procOps = systemProcs{}

type systemProcs struct{}

func (systemProcs) list() string {
	out, _ := exec.Command("/bin/ps", "-axo", "pid=,comm=").Output()
	return string(out)
}

// exePath asks lsof for the process's text file, which is the executable the
// kernel loaded, whatever the process calls itself in argv[0].
func (systemProcs) exePath(pid int) string {
	out, err := exec.Command("/usr/sbin/lsof", "-a", "-p", strconv.Itoa(pid), "-d", "txt", "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			return line[1:] // the first text file is the executable
		}
	}
	return ""
}

func (systemProcs) startedAt(pid int) (time.Time, bool) {
	cmd := exec.Command("/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = []string{"LC_ALL=C", "TZ=" + os.Getenv("TZ")}
	out, err := cmd.Output()
	if err != nil {
		return time.Time{}, false
	}
	t, err := time.ParseInLocation("Mon Jan _2 15:04:05 2006", strings.Join(strings.Fields(string(out)), " "), time.Local)
	return t, err == nil
}

func (systemProcs) term(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

func (systemProcs) openBundle(ctx context.Context, id string) error {
	if out, err := exec.CommandContext(ctx, "/usr/bin/open", "-g", "-b", id).CombinedOutput(); err != nil {
		return fmt.Errorf("open %s: %v: %s", id, err, strings.TrimSpace(string(out)))
	}
	return nil
}

// appBundle is an installed app: where it is, its bundle id and the exact
// path of its main executable.
type appBundle struct {
	Path, ID, Exe string
}

// findApp looks for a validated app name in appDirs only, and reads its
// identity from its Info.plist. A copy run from Downloads or a translocated
// path is never found: the proxy must be installed in Applications.
func findApp(app string) (appBundle, error) {
	if !validAppName(app) {
		return appBundle{}, fmt.Errorf("%q is not a plain app name", app)
	}
	for _, dir := range appDirs() {
		path := filepath.Join(dir, app+".app")
		plist := filepath.Join(path, "Contents", "Info.plist")
		if _, err := os.Stat(plist); err != nil {
			continue
		}
		id := plistValue(plist, "CFBundleIdentifier")
		exe := plistValue(plist, "CFBundleExecutable")
		if id == "" || exe == "" || strings.ContainsAny(exe, "/") {
			return appBundle{}, fmt.Errorf("%s: no bundle id or executable", path)
		}
		return appBundle{Path: path, ID: id, Exe: filepath.Join(path, "Contents", "MacOS", exe)}, nil
	}
	return appBundle{}, fmt.Errorf("%s is not installed in Applications", app)
}

func plistValue(plist, key string) string {
	out, err := exec.Command("/usr/bin/plutil", "-extract", key, "raw", plist).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// pidsOf returns the processes whose name in `ps -axo pid=,comm=` is exactly
// exe. No pattern matching: a helper inside the bundle, or any other app,
// never matches. The name is argv[0], so running() confirms each candidate.
func pidsOf(psOut, exe string) []int {
	var pids []int
	for _, line := range strings.Split(psOut, "\n") {
		line = strings.TrimSpace(line)
		i := strings.IndexByte(line, ' ')
		if i <= 0 {
			continue
		}
		pid, err := strconv.Atoi(line[:i])
		if err != nil || pid <= 1 {
			continue
		}
		if strings.TrimSpace(line[i+1:]) == exe {
			pids = append(pids, pid)
		}
	}
	return pids
}

// running returns the processes that really run exe: named exe, and with
// exe as the file the kernel loaded.
func running(exe string) []int {
	var out []int
	for _, pid := range pidsOf(procs.list(), exe) {
		if procs.exePath(pid) == exe {
			out = append(out, pid)
		}
	}
	return out
}

// RestartApp asks the app to quit with SIGTERM (the same as a normal quit for
// it, and unlike an AppleScript quit it needs no Automation permission),
// waits for it to go, and opens it again by bundle id in the background, so
// it never takes focus. A fresh start makes the proxy verify the service anew.
func (RealMac) RestartApp(ctx context.Context, app string) error {
	b, err := findApp(app)
	if err != nil {
		return err
	}
	for _, pid := range running(b.Exe) { // not running is fine
		_ = procs.term(pid)
	}
	for i := 0; i < 20 && len(running(b.Exe)) > 0; i++ {
		time.Sleep(time.Second)
	}
	if len(running(b.Exe)) > 0 {
		return fmt.Errorf("%s did not quit", app)
	}
	return procs.openBundle(ctx, b.ID)
}

// AppStartedAt is when the app's running process started, if it runs.
func (RealMac) AppStartedAt(app string) (time.Time, bool) {
	b, err := findApp(app)
	if err != nil {
		return time.Time{}, false
	}
	pids := running(b.Exe)
	if len(pids) != 1 {
		return time.Time{}, false
	}
	return procs.startedAt(pids[0])
}

// Notify shows a macOS notification. The text goes in as arguments, never
// into the script, so no message can change what runs.
func (RealMac) Notify(title, message string) error {
	return exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "display notification (item 2 of argv) with title (item 1 of argv) sound name \"Glass\"",
		"-e", "end run", title, message).Run()
}

// AppVersion reads an installed app's version, or "" when it is not there.
func (RealMac) AppVersion(app string) string {
	b, err := findApp(app)
	if err != nil {
		return ""
	}
	return cleanVersion(plistValue(filepath.Join(b.Path, "Contents", "Info.plist"), "CFBundleShortVersionString"))
}

// AgentLabel names the background job that runs the check.
const AgentLabel = "ai.xcali.mail-assistant-health"

// AgentPlist is the LaunchAgent: at login, every 5 minutes (and once after
// waking), and seconds after the proxy logs a request, so a failed chat is
// handled while the user is still looking at it. Most wakes only read the
// state file and the log tail: the real probe runs every ProbeEvery, or every
// OutageProbeEvery while the service is down.
func AgentPlist(binary string, cfg Config, home string) string {
	logDir := filepath.Join(home, "Library", "Logs", "apple-mail-mcp")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array>
		<string>%s</string>
		<string>health</string>
		<string>--auto</string>
	</array>
	<key>RunAtLoad</key><true/>
	<key>StartInterval</key><integer>300</integer>
	<key>WatchPaths</key>
	<array><string>%s</string></array>
	<key>ThrottleInterval</key><integer>10</integer>
	<key>ProcessType</key><string>Background</string>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, AgentLabel, xmlEscape(binary), xmlEscape(cfg.ProxyLog),
		xmlEscape(filepath.Join(logDir, "health.log")), xmlEscape(filepath.Join(logDir, "health.log")))
}

func xmlEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")
	return r.Replace(s)
}
