package mail

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Files on a draft (0.10.0). A person can have a file attached to a draft,
// from the folders they chose for saving attachments. An email with a planted
// instruction must not be able to attach a private file, so the rules here are
// the feature: the same folder list as saving, the file looked at without being
// read, and an answer that says exactly what Mail holds.

const (
	maxDraftFiles      = 10
	maxDraftTotalBytes = 25 << 20 // 26,214,400
	maxDraftNameBytes  = 255
	// draftPerSaveWait is how long the script looks for the saved draft after
	// one save, in seconds. It saves at most draftMaxSaves times.
	draftPerSaveWait = 8
	draftMaxSaves    = 3
	// draftScriptTimeout is the least time one draft script with files gets
	// (the runner's own limit is longer when the user set it longer). A full
	// run is about 40 s: up to 12 s before the first save, then up to three
	// saves with up to 8 s of looking after each.
	draftScriptTimeout = 150 * time.Second
)

var (
	errFileIsLink     = errors.New("is a link, and files are not attached through links")
	errFileMissing    = errors.New("does not exist")
	errFileUnreadable = errors.New("cannot be opened")
	errFileIsFolder   = errors.New("is a folder, not a file")
	errFileNotRegular = errors.New("is not a plain file")
	errFileEmpty      = errors.New("is empty")
)

// DraftFile is one file on a draft: its name and its size in bytes.
type DraftFile struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

// DraftResult says what was saved. Attached is what Mail reports on the saved
// draft; it is empty when no file was asked for.
type DraftResult struct {
	ID       string
	Attached []DraftFile
	Warning  string
}

// DraftFilesError is the answer when the draft was saved but Mail does not
// hold every file asked for. The draft exists. Held is what Mail shows on it.
type DraftFilesError struct {
	Held    []DraftFile
	Message string
}

func (e *DraftFilesError) Error() string { return e.Message }

// plannedFile is a file that passed every check, as it will be handed to Mail.
type plannedFile struct {
	DraftFile
	Folder string // the folder's real path
	Path   string // Folder + "/" + Name: what Mail is given, never the path as typed
	Quoted string // Path quoted for AppleScript by quoteASPath: the only form that reaches a script
}

type attachPlan struct {
	files []plannedFile
	total int64
}

// delaySeconds is how long the script waits before the first save, so Mail
// has time to load the files: 2 s and 1 s more for each 5 MiB, at most 12.
func (p *attachPlan) delaySeconds() int {
	n := 2 + int(p.total/(5<<20))
	if n > 12 {
		n = 12
	}
	return n
}

// withMinScriptTimeout asks the script runner for at least d for the scripts
// run under ctx. A runner with a longer limit of its own keeps it.
func withMinScriptTimeout(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, minTimeoutKey{}, d)
}

type minTimeoutKey struct{}

func minScriptTimeout(ctx context.Context) time.Duration {
	d, _ := ctx.Value(minTimeoutKey{}).(time.Duration)
	return d
}

// runnerIsNoScript says whether scripts are switched off (APPLE_MAIL_NO_SCRIPTS),
// behind the gate or not.
func runnerIsNoScript(r ScriptRunner) bool {
	for {
		switch v := r.(type) {
		case NoScriptRunner, *NoScriptRunner:
			return true
		case *GatedRunner:
			r = v.Inner
		default:
			return false
		}
	}
}

// prepareAttachments checks every file before any script runs. With no file
// it does nothing and costs nothing. The order is fixed: scripts off, then the
// XCOM gate (a switch that is off stops everything before any file is opened,
// U5), then the files. It returns the plan, or nil for no files.
func (c *Client) prepareAttachments(ctx context.Context, paths []string) (*attachPlan, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	if len(paths) > maxDraftFiles {
		return nil, fmt.Errorf("nothing was saved: a draft can have at most %d files, and %d were given", maxDraftFiles, len(paths))
	}
	if runnerIsNoScript(c.runner) {
		return nil, ErrNoScripts
	}
	if err := c.allowed(ctx); err != nil {
		return nil, err
	}
	home := c.save.Home
	if home == "" {
		home = RealHome()
	}
	plan := &attachPlan{}
	seen := map[string]string{}
	for _, given := range paths {
		f, err := c.checkOneFile(given, home)
		if err != nil {
			return nil, err
		}
		key := strings.ToLower(f.Name)
		if other, ok := seen[key]; ok {
			return nil, fmt.Errorf("nothing was saved: two files have the same name, %q (%s and %s). Attach files with different names", f.Name, other, f.Folder)
		}
		seen[key] = f.Folder
		plan.files = append(plan.files, f)
		plan.total += f.Size
	}
	if plan.total > maxDraftTotalBytes {
		return nil, fmt.Errorf("nothing was saved: the files together are %s, and a draft can carry at most 25 MB", HumanSize(plan.total))
	}
	return plan, nil
}

func (c *Client) checkOneFile(given, home string) (plannedFile, error) {
	shown := strconv.Quote(given)
	// First of all, before anything is opened: a control character anywhere in
	// the path as given. The check comes before "does not exist" on purpose.
	if err := pathCharProblem(given); err != nil {
		return plannedFile{}, fmt.Errorf("nothing was saved: the path %s %v. Files are never attached from such a folder", shown, err)
	}
	path := given
	if strings.HasPrefix(path, "~/") && home != "" {
		path = strings.TrimRight(home, "/") + "/" + path[2:]
	}
	if !filepath.IsAbs(path) {
		return plannedFile{}, fmt.Errorf("nothing was saved: %s is not a full path. Give the whole path, starting with / or ~/", shown)
	}
	for _, part := range strings.Split(path, "/") {
		if part == ".." || part == "." {
			return plannedFile{}, fmt.Errorf("nothing was saved: %s has a . or .. part. Give the plain full path", shown)
		}
	}
	i := strings.LastIndex(path, "/")
	dir, name := path[:i], path[i+1:]
	if dir == "" {
		dir = "/"
	}
	if err := checkDraftFileName(name); err != nil {
		return plannedFile{}, fmt.Errorf("nothing was saved: the file %s %v", shown, err)
	}
	folder, err := c.openAttachFolder(dir)
	if err != nil {
		return plannedFile{}, err
	}
	defer folder.Close()
	// What Mail is given is the folder's real path, and a clean link can point
	// into a folder whose name holds a control character.
	if err := pathCharProblem(folder.real); err != nil {
		return plannedFile{}, fmt.Errorf("nothing was saved: the folder of the file %s is really %s, which %v. Files are never attached from such a folder", shown, strconv.Quote(folder.real), err)
	}
	size, err := folder.statRegularFile(name)
	if err != nil {
		return plannedFile{}, fmt.Errorf("nothing was saved: the file %s %v", shown, err)
	}
	final := strings.TrimRight(folder.real, "/") + "/" + name
	quoted, err := quoteASPath(final)
	if err != nil {
		return plannedFile{}, fmt.Errorf("nothing was saved: the path %s could not be handed to Mail unchanged (%v)", shown, err)
	}
	return plannedFile{
		DraftFile: DraftFile{Name: name, Size: size},
		Folder:    folder.real,
		Path:      final,
		Quoted:    quoted,
	}, nil
}

// pathCharProblem says what is wrong with a path that holds a control
// character, a line or paragraph separator, or a byte that is not text.
func pathCharProblem(p string) error {
	if !utf8.ValidString(p) {
		return errors.New("holds a byte that is not valid text")
	}
	for _, r := range p {
		if pathRuneRefused(r) {
			return errors.New("has a control character in it")
		}
	}
	return nil
}

func checkDraftFileName(name string) error {
	switch {
	case name == "":
		return errors.New("has no file name")
	case name == "." || name == "..":
		return errors.New("is not a file")
	case strings.HasPrefix(name, "."):
		return errors.New("is a hidden file, and hidden files are never attached")
	case len(name) > maxDraftNameBytes:
		return errors.New("has a name longer than 255 bytes")
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return errors.New("has a control character in its name")
		}
		if unicode.Is(unicode.Cf, r) {
			return errors.New("has an invisible formatting character in its name (it would show as another name in Mail)")
		}
	}
	return nil
}

// cleanMailName cleans a file name or type that Mail reported: one line, no
// control, format or separator characters (SEC: a name can be hostile).
func cleanMailName(s string) string {
	return displayName(cleanText(s, maxHeaderRunes, false))
}

// parseDraftRows reads the rows the draft script gives: name, size, one per
// attachment. A size Mail did not give is -1.
func parseDraftRows(raw string) []DraftFile {
	var out []DraftFile
	for _, row := range strings.Split(raw, ListSep) {
		if row == "" {
			continue
		}
		f := strings.Split(row, SubSep)
		if len(f) != 2 {
			continue
		}
		size := int64(-1)
		if v, err := strconv.ParseFloat(strings.TrimSpace(f[1]), 64); err == nil && v >= 0 {
			size = int64(v)
		}
		out = append(out, DraftFile{Name: cleanMailName(f[0]), Size: size})
	}
	return out
}

// draftConfirmed says whether the files Mail holds are the files asked for:
// as many, with the same sizes. Names are not compared: macOS and Mail can
// spell one name with different Unicode forms.
func draftConfirmed(plan *attachPlan, held []DraftFile) bool {
	if len(held) != len(plan.files) {
		return false
	}
	want := make([]int64, 0, len(plan.files))
	got := make([]int64, 0, len(held))
	for _, f := range plan.files {
		want = append(want, f.Size)
	}
	for _, f := range held {
		got = append(got, f.Size)
	}
	sort.Slice(want, func(i, j int) bool { return want[i] < want[j] })
	sort.Slice(got, func(i, j int) bool { return got[i] < got[j] })
	for i := range want {
		if want[i] != got[i] {
			return false
		}
	}
	return true
}

// CleanDraftFiles gives the files with every name made one clean line. A name
// comes from Mail, so it is never trusted, whatever path it took.
func CleanDraftFiles(files []DraftFile) []DraftFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]DraftFile, len(files))
	for i, f := range files {
		out[i] = DraftFile{Name: cleanMailName(f.Name), Size: f.Size}
	}
	return out
}

// DescribeFiles is "a.pdf (120 KB), b.png (3 KB)".
func DescribeFiles(files []DraftFile) string {
	parts := make([]string, 0, len(files))
	for _, f := range files {
		parts = append(parts, cleanMailName(f.Name)+" ("+HumanSize(f.Size)+")")
	}
	return strings.Join(parts, ", ")
}

// HumanSize writes a size for a person: bytes, KB (rounded up) or MB.
func HumanSize(n int64) string {
	switch {
	case n < 0:
		return "unknown size"
	case n == 0:
		return "0 bytes"
	case n < 1024:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", (n+1023)/1024)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// draftOutcome turns the script's three fields (status, draft id, rows) into
// what the caller is told. A nil error means Mail holds exactly the files
// asked for.
func draftOutcome(plan *attachPlan, status, id, rows string) (DraftResult, error) {
	held := parseDraftRows(rows)
	res := DraftResult{ID: strings.TrimSpace(id), Attached: held}
	if status != "none" && draftConfirmed(plan, held) {
		return res, nil
	}
	var msg string
	switch {
	case status == "none":
		msg = "The draft was saved, but Mail did not show it in Drafts, so its files could not be checked. Open the draft in Mail, look for the files and add any that are missing by hand, or delete the draft."
	case len(held) == len(plan.files):
		msg = fmt.Sprintf("The draft was saved, but its files are not the files that were given (a size is different). It holds: %s. Open the draft in Mail and check each file, or delete the draft.", DescribeFiles(held))
	case len(held) == 0:
		msg = "The draft was saved, but Mail did not keep any file. It holds: no files. Open the draft in Mail and add the files by hand, or delete the draft."
	default:
		msg = fmt.Sprintf("The draft was saved, but Mail did not keep every file. It holds: %s. Open the draft in Mail and add the missing file by hand, or delete the draft.", DescribeFiles(held))
	}
	return res, &DraftFilesError{Held: held, Message: msg}
}

// auditFiles is what the audit line says about files: names, sizes and real
// folders, never content.
func auditFiles(plan *attachPlan) []map[string]any {
	out := make([]map[string]any, 0, len(plan.files))
	for _, f := range plan.files {
		out = append(out, map[string]any{"name": f.Name, "size": f.Size, "folder": f.Folder})
	}
	return out
}
