package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/maximbilan/apple-mail-mcp-go/internal/mail"
)

// doctorReport says what works on this Mac and how to fix what does not.
// It holds counts and settings only, never mail.
type doctorReport struct {
	Version         string           `json:"version"`
	Binary          string           `json:"binary"`
	HostApp         string           `json:"host_app"`
	MailRunning     bool             `json:"mail_running"`
	Automation      string           `json:"automation"`
	Index           string           `json:"index"`
	IndexPath       string           `json:"index_path,omitempty"`
	Messages        int64            `json:"messages,omitempty"`
	Filters         map[string]bool  `json:"filters,omitempty"`
	RecipientTypes  map[string]int64 `json:"recipient_types,omitempty"`
	SearchEngine    string           `json:"search_engine"`
	XcomBroker      string           `json:"xcom_broker"`
	XcomBrokerState string           `json:"xcom_broker_state"`
	XcomSwitch      string           `json:"xcom_switch"`
	AccountCache    string           `json:"account_cache"`
	Converters      map[string]bool  `json:"converters"`
	Downloads       string           `json:"downloads"`
	SaveFolders     []string         `json:"save_folders"`
	Fixes           []string         `json:"fixes"`
}

// brokerHealth is how the doctor asks the XCOM Broker. A test replaces it.
var brokerHealth = mail.BrokerHealth

// brokerLine says in plain words how the XCOM Broker is. Booleans only: no
// path and no mail data.
func brokerLine(s mail.BrokerStatus) string {
	switch s.State {
	case mail.BrokerWorking:
		return "working. Search asks it first."
	case mail.BrokerRefuses:
		switch {
		case !s.Enforced:
			return "answers, but refuses to serve search because its switches are not enforced. Search works as before."
		default:
			return "answers, but it cannot read the mail index. Search works as before."
		}
	case mail.BrokerNoAnswer:
		return "does not answer. Search works as before."
	default:
		return "not installed. Search works as before."
	}
}

// slowSearchFix says why search is slow and where to look. Fast search comes
// through XCOM Broker, never through Full Disk Access for the app that runs
// this tool, so nothing here may suggest that grant.
func slowSearchFix(s mail.BrokerStatus, app string) string {
	why := "is not installed"
	switch {
	case s.State == mail.BrokerNoAnswer:
		why = "does not answer"
	case s.State == mail.BrokerRefuses && !s.Enforced:
		why = "refuses to serve search until its switches are protected"
	case s.State == mail.BrokerRefuses:
		why = "cannot read the mail index"
	}
	return fmt.Sprintf("Search is slow and sees inboxes only. Fast search comes through XCOM Broker, which %s; the XCOM menu shows what to do. Full Disk Access for %s is not needed and is not the fix.", why, app)
}

func runDoctor(ctx context.Context, home, cachePath string, save mail.SaveFolders, channel string) doctorReport {
	r := doctorReport{Version: version, Converters: map[string]bool{}, SaveFolders: []string{}, Fixes: []string{}}
	if exe, err := os.Executable(); err == nil {
		r.Binary = exe
	}
	r.HostApp = hostApp()
	app := r.HostApp
	if app == "" {
		app = "the app you run this from (Terminal, cmux, Jan)"
	}

	// Where XCOM enforces the switches, the doctor asks the gate before it
	// touches Mail, like every other script.
	enforced := xcomEnforced()
	var gateErr error
	if enforced {
		gateErr = newGate(channel).Check(ctx)
		if gateErr == nil {
			r.XcomSwitch = channel + " is on"
		} else {
			r.XcomSwitch = gateErr.Error()
		}
	} else {
		r.XcomSwitch = "not enforced on this Mac"
	}

	r.MailRunning = exec.CommandContext(ctx, "/usr/bin/pgrep", "-xq", "Mail").Run() == nil
	if gateErr != nil {
		r.Automation = "not checked: the XCOM switch did not allow it"
	} else if mail.NoScriptsOn() {
		r.Automation = "not checked: this run may not drive Mail (" + mail.NoScriptsEnv + " is set)"
	} else if r.MailRunning {
		probe, cancel := context.WithTimeout(ctx, 20*time.Second)
		out, err := exec.CommandContext(probe, "/usr/bin/osascript", "-e", `tell application "Mail" to count of every account`).CombinedOutput()
		cancel()
		switch {
		case err == nil:
			r.Automation = "allowed"
		case strings.Contains(string(out), "-1743"):
			r.Automation = "denied"
			r.Fixes = append(r.Fixes, fmt.Sprintf("Allow %s to control Mail: System Settings > Privacy & Security > Automation > %s > Mail.", app, app))
		case strings.Contains(string(out), "-1712") || probe.Err() != nil:
			r.Automation = "not checked: Mail is busy, try again in a minute"
		default:
			r.Automation = "not checked: " + strings.TrimSpace(lastLine(string(out)))
		}
	} else {
		r.Automation = "not checked: Mail is not running (reading an email opens it, and macOS asks once)"
	}

	// Where XCOM enforces the switches only the broker reads the index, and
	// the doctor does not even look in ~/Library/Mail for it (G-11).
	var path string
	err := errNotWhileEnforced
	if !enforced {
		path, err = mail.FindIndexPath(home)
	}
	if err == nil {
		r.IndexPath = path
		f, ferr := mail.NewIndexEngine(path, func(context.Context) (map[string]string, error) { return map[string]string{}, nil }).Features(ctx)
		if ferr == nil {
			r.Index = "readable"
			r.Messages = f.Messages
			r.Filters = map[string]bool{
				"from/subject/dates/is:unread": true,
				"to:":                          f.Recipients,
				"cc:":                          f.Recipients && f.RecipientTypes != nil,
				"has:attachment/filename:":     f.Attachments,
				"is:flagged":                   f.Flagged,
				"words in previews":            f.Previews,
				"thread":                       f.Threads,
			}
			if f.RecipientTypes != nil {
				r.RecipientTypes = map[string]int64{}
				for t, n := range f.RecipientTypes {
					r.RecipientTypes[strconv.Itoa(t)] = n
				}
			}
		} else {
			err = ferr
		}
	}
	bs := brokerHealth(ctx)
	r.XcomBrokerState = string(bs.State)
	r.XcomBroker = brokerLine(bs)

	switch {
	case r.Index == "readable":
		r.SearchEngine = "index: every folder of every account, milliseconds"
	case bs.State == mail.BrokerWorking:
		r.Index = "not readable"
		r.SearchEngine = "XCOM Broker: every folder of every account, milliseconds. A search it does not serve (no text to look for, results past row 500) uses Mail scripting: inboxes only, seconds per search"
	default:
		r.Index = "not readable"
		r.SearchEngine = "mail scripting: inboxes only, seconds per search; most filters and thread unavailable"
		r.Fixes = append(r.Fixes, slowSearchFix(bs, app))
	}

	if info, err := os.Stat(cachePath); err == nil {
		var f struct {
			Fetched  time.Time         `json:"fetched"`
			Accounts []json.RawMessage `json:"accounts"`
		}
		if data, err := os.ReadFile(cachePath); err == nil && json.Unmarshal(data, &f) == nil {
			r.AccountCache = fmt.Sprintf("%d accounts, updated %s ago", len(f.Accounts), time.Since(f.Fetched).Round(time.Minute))
		} else {
			r.AccountCache = fmt.Sprintf("unreadable (%d bytes)", info.Size())
		}
	} else {
		r.AccountCache = "none yet (made on the first search)"
	}

	for _, tool := range []string{"/usr/bin/osascript", "/usr/bin/textutil", "/usr/bin/xattr"} {
		_, err := os.Stat(tool)
		r.Converters[filepath.Base(tool)] = err == nil
		if err != nil {
			r.Fixes = append(r.Fixes, tool+" is missing: attachments cannot be read or saved safely.")
		}
	}
	folders := save.Report()
	r.Downloads = "missing"
	for _, f := range folders.Folders {
		switch {
		case f.Usable && f.Default:
			r.Downloads = f.Path
			r.SaveFolders = append(r.SaveFolders, f.Path)
		case f.Usable:
			r.SaveFolders = append(r.SaveFolders, f.Path)
		case f.Default:
			r.Fixes = append(r.Fixes, fmt.Sprintf("%s cannot be used (%s): attachment --save needs it.", f.Path, f.Problem))
		default:
			r.Fixes = append(r.Fixes, fmt.Sprintf("Save folder %s is not used: %s.", f.Path, f.Problem))
		}
	}
	if len(folders.Folders) == 0 {
		r.Fixes = append(r.Fixes, "The home folder of this Mac's user could not be found: attachments cannot be saved.")
	}
	if folders.ProtectedProblem != "" {
		r.Fixes = append(r.Fixes, fmt.Sprintf("Nothing is saved or attached: %s. Only root can fix it.", folders.ProtectedProblem))
	}
	if folders.ListProblem != "" {
		r.Fixes = append(r.Fixes, fmt.Sprintf("Attachments are saved in Downloads only: %s (%s).", folders.ListProblem, folders.ListFile))
	}
	return r
}

func printDoctor(w io.Writer, r doctorReport) {
	fmt.Fprintf(w, "Version: %s\nBinary: %s\n", r.Version, r.Binary)
	host := r.HostApp
	if host == "" {
		host = "unknown"
	}
	fmt.Fprintf(w, "Permissions belong to: %s\n", host)
	if r.XcomSwitch != "" {
		fmt.Fprintf(w, "XCOM switch: %s\n", r.XcomSwitch)
	}
	fmt.Fprintf(w, "Mail running: %v\nAutomation of Mail: %s\n", r.MailRunning, r.Automation)
	index := r.Index
	if index == "not readable" {
		index = "not readable by this app"
		if r.XcomBrokerState == string(mail.BrokerWorking) {
			index += " (XCOM Broker reads it instead)"
		}
	}
	fmt.Fprintf(w, "Mail index: %s", index)
	if r.Messages > 0 {
		fmt.Fprintf(w, " (%d messages)", r.Messages)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "Search: %s\n", r.SearchEngine)
	if r.XcomBroker != "" {
		fmt.Fprintf(w, "XCOM Broker: %s\n", r.XcomBroker)
	}
	if len(r.Filters) > 0 {
		var names []string
		for k := range r.Filters {
			names = append(names, k)
		}
		sort.Strings(names)
		fmt.Fprintln(w, "Filters:")
		for _, k := range names {
			mark := "yes"
			if !r.Filters[k] {
				mark = "no (not in this Mac's index)"
			}
			fmt.Fprintf(w, "  %s: %s\n", k, mark)
		}
	}
	if len(r.RecipientTypes) > 0 {
		var parts []string
		for _, k := range []string{"0", "1", "2"} {
			if n, ok := r.RecipientTypes[k]; ok {
				parts = append(parts, fmt.Sprintf("type %s: %d", k, n))
			}
		}
		fmt.Fprintf(w, "Recipients by type (0 to, 1 cc, 2 bcc): %s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintf(w, "Account list cache: %s\n", r.AccountCache)
	var conv []string
	for _, k := range []string{"osascript", "textutil", "xattr"} {
		conv = append(conv, fmt.Sprintf("%s %v", k, r.Converters[k]))
	}
	folders := "none"
	if len(r.SaveFolders) > 0 {
		folders = strings.Join(r.SaveFolders, ", ")
	}
	fmt.Fprintf(w, "Converters: %s\nSave folders: %s\n", strings.Join(conv, ", "), folders)
	if len(r.Fixes) == 0 {
		fmt.Fprintln(w, "\nAll good.")
		return
	}
	fmt.Fprintln(w, "\nTo fix:")
	for i, f := range r.Fixes {
		fmt.Fprintf(w, "  %d. %s\n", i+1, f)
	}
}

// hostApp names the nearest app above this process: the one macOS checks
// Full Disk Access and Automation for.
func hostApp() string {
	out, err := exec.Command("/bin/ps", "-axo", "pid=,ppid=,comm=").Output()
	if err != nil {
		return ""
	}
	parent := map[int]int{}
	comm := map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		parent[pid] = ppid
		comm[pid] = strings.Join(f[2:], " ")
	}
	pid := os.Getpid()
	for i := 0; i < 64 && pid > 1; i++ {
		if c := comm[pid]; strings.Contains(c, ".app/") {
			name := c[:strings.Index(c, ".app/")]
			return filepath.Base(name)
		}
		pid = parent[pid]
	}
	return ""
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return lines[len(lines)-1]
}
