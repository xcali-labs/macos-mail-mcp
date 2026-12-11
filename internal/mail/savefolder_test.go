//go:build darwin || linux

package mail

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const saveMessage = "mref:Work:INBOX:7"

func saveClient(t *testing.T, root string) (*Client, *[]string) {
	t.Helper()
	payload := attachmentPayload(1, "report.pdf", "application/pdf", "true", 0,
		rawMessage(fixturePart{header: "Content-Type: application/pdf; name=\"report.pdf\"", body: pdfBytes, enc: "base64"}))
	c, scripts := attachmentClient(t, payload, nil)
	c.useSaveDir(root)
	c.quarantine = func(context.Context, string) error { return nil }
	return c, scripts
}

// saveHome builds a home folder with the folders the rules talk about, and a
// client that saves by a list in it. It returns the home's real path.
func saveHome(t *testing.T, listed ...string) (*Client, *[]string, string) {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{
		"Downloads/Tax",
		"Documents/Inbox",
		"Library/LaunchAgents",
		"Library/Mobile Documents/com~apple~CloudDocs/Inbox",
		"Library/Mobile Documents/iCloud~md~obsidian/Documents",
		"Work/downloads/today",
		"Work/agents/private",
		".config/tool",
		"Documents/.secret",
	} {
		if err := os.MkdirAll(filepath.Join(home, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	c, scripts := saveClient(t, "")
	s := SaveFolders{Home: home, Default: filepath.Join(home, "Downloads"), List: filepath.Join(home, "save-folders.json"), Protected: writeProtectedFile(t, workTrees)}
	if listed != nil {
		writeSaveList(t, s.List, home, listed...)
	}
	c.UseSaveFolders(s)
	return c, scripts, home
}

// workTrees is the protected-folders file the tests use: Work stays closed
// except Work/downloads.
const workTrees = `{"version":1,"trees":[{"tree":"Work","open":["Work/downloads"]}]}`

// ownProtectedFiles lets this test's own files stand in for files owned by
// root, which a test cannot make.
func ownProtectedFiles(t *testing.T) {
	t.Helper()
	oldFile, oldDir := protectedFileOwner, protectedDirOwner
	protectedFileOwner, protectedDirOwner = uint32(os.Getuid()), uint32(os.Getuid())
	t.Cleanup(func() { protectedFileOwner, protectedDirOwner = oldFile, oldDir })
}

// useSaveDir allows saving in one folder only, with no protected-folders
// file. Tests only: the shipping paths build their folders with Protected.
func (c *Client) useSaveDir(dir string) {
	c.save = SaveFolders{Home: RealHome(), Default: dir}
}

// writeProtectedFile writes a protected-folders file in a folder of its own
// and returns its path.
func writeProtectedFile(t *testing.T, content string) string {
	t.Helper()
	ownProtectedFiles(t)
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "protected-folders.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeSaveList writes the list; entries not starting with "/" are inside home.
func writeSaveList(t *testing.T, file, home string, entries ...string) {
	t.Helper()
	folders := []string{}
	for _, e := range entries {
		if !strings.HasPrefix(e, "/") {
			e = filepath.Join(home, e)
		}
		folders = append(folders, e)
	}
	data, err := json.Marshal(map[string]any{"version": 1, "folders": folders})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func filesIn(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	return names
}

func TestSaveAttachmentToRefusesAFolderOutsideDownloads(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	c, scripts := saveClient(t, root)
	_, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, outside)
	if !errors.Is(err, errFolderNotAllowed) {
		t.Fatalf("err = %v, want errFolderNotAllowed", err)
	}
	if !strings.Contains(err.Error(), strconv.Quote(root)) {
		t.Fatalf("the message does not name the save folder: %v", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("written outside the save folder: %v", entries)
	}
	if len(*scripts) != 0 {
		t.Fatal("Mail was asked although the folder is refused")
	}
}

func TestSaveAttachmentToAcceptsASubfolder(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "Tax")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	c, _ := saveClient(t, root)
	saved, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, sub)
	if err != nil {
		t.Fatal(err)
	}
	realSub, _ := filepath.EvalSymlinks(sub)
	if filepath.Dir(saved.Path) != realSub {
		t.Fatalf("saved at %s", saved.Path)
	}
}

func TestSaveAttachmentToRefusesALinkOutOfDownloads(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "Tax")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	c, _ := saveClient(t, root)
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, link); !errors.Is(err, errFolderNotAllowed) {
		t.Fatalf("err = %v, want errFolderNotAllowed", err)
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("written through the link: %v", entries)
	}
}

func TestSaveAttachmentToRefusesAHiddenSubfolder(t *testing.T) {
	root := t.TempDir()
	hidden := filepath.Join(root, ".config")
	if err := os.Mkdir(hidden, 0o700); err != nil {
		t.Fatal(err)
	}
	c, _ := saveClient(t, root)
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, hidden); !errors.Is(err, errFolderProtected) {
		t.Fatalf("err = %v, want errFolderProtected", err)
	}
}

func TestSaveAttachmentToNeedsASaveFolder(t *testing.T) {
	c, scripts := attachmentClient(t, "", nil)
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, t.TempDir()); err == nil {
		t.Fatal("expected an error")
	}
	if len(*scripts) != 0 {
		t.Fatal("Mail was asked although nothing can be saved")
	}
}

func TestSaveAttachmentToAListedFolder(t *testing.T) {
	c, _, home := saveHome(t, "Documents/Inbox", "Library/Mobile Documents/com~apple~CloudDocs/Inbox", "Work/downloads")
	for _, dir := range []string{
		"Downloads",
		"Downloads/Tax",
		"Documents/Inbox",
		"Library/Mobile Documents/com~apple~CloudDocs/Inbox",
		"Work/downloads",
		"Work/downloads/today",
	} {
		target := filepath.Join(home, dir)
		saved, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, target)
		if err != nil {
			t.Errorf("%s: %v", dir, err)
			continue
		}
		if filepath.Dir(saved.Path) != target {
			t.Errorf("%s: saved at %s", dir, saved.Path)
		}
	}
}

func TestSaveAttachmentToRefusesAnUnlistedFolder(t *testing.T) {
	c, scripts, home := saveHome(t, "Documents/Inbox")
	for _, dir := range []string{
		"Documents",
		"Library/Mobile Documents/com~apple~CloudDocs/Inbox",
		"Work/downloads",
		"Work/agents/private",
		"Library/LaunchAgents",
		".config/tool",
	} {
		target := filepath.Join(home, dir)
		_, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, target)
		if !errors.Is(err, errFolderNotAllowed) {
			t.Errorf("%s: err = %v, want errFolderNotAllowed", dir, err)
			continue
		}
		for _, want := range []string{filepath.Join(home, "Downloads"), filepath.Join(home, "Documents/Inbox"), "owner of this Mac"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the message lacks %q: %v", dir, want, err)
			}
		}
		if names := filesIn(t, target); len(names) != 0 {
			t.Errorf("%s: written although refused: %v", dir, names)
		}
	}
	if len(*scripts) != 0 {
		t.Fatal("Mail was asked although the folder is refused")
	}
}

// A list cannot open the places that stay closed, even by naming them or a
// folder above them.
func TestSaveAttachmentToKeepsClosedFoldersClosed(t *testing.T) {
	c, scripts, home := saveHome(t,
		"Library", "Library/LaunchAgents", "Library/Mobile Documents", "Library/Mobile Documents/iCloud~md~obsidian/Documents",
		"Work", "Work/agents", ".config", "Documents")
	for _, dir := range []string{
		"Library/LaunchAgents",
		"Library/Mobile Documents/iCloud~md~obsidian/Documents",
		"Library/Mobile Documents/com~apple~CloudDocs/Inbox",
		"Work/agents/private",
		"Work/downloads",
		".config/tool",
		"Documents/.secret",
	} {
		target := filepath.Join(home, dir)
		_, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, target)
		if !errors.Is(err, errFolderNotAllowed) && !errors.Is(err, errFolderProtected) {
			t.Errorf("%s: err = %v, want a refusal", dir, err)
		}
		if names := filesIn(t, target); len(names) != 0 {
			t.Errorf("%s: written although refused: %v", dir, names)
		}
	}
	if len(*scripts) != 0 {
		t.Fatal("Mail was asked although the folder is refused")
	}
	// Documents is listed and open; only its hidden folder stays closed.
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Documents")); err != nil {
		t.Fatalf("Documents: %v", err)
	}
}

func TestSaveFoldersRefuseTheHomeFolderAndAbove(t *testing.T) {
	c, _, home := saveHome(t)
	writeSaveList(t, c.save.List, home, home, filepath.Dir(home), "/")
	for _, dir := range []string{home, filepath.Join(home, "Documents")} {
		if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, dir); !errors.Is(err, errFolderNotAllowed) {
			t.Errorf("%s: err = %v, want errFolderNotAllowed", dir, err)
		}
	}
	for _, f := range c.save.Report().Folders {
		if f.Default {
			continue
		}
		if f.Usable || f.Problem != tooBroadReason {
			t.Errorf("%s: usable=%v problem=%q", f.Path, f.Usable, f.Problem)
		}
	}
}

func TestSaveAttachmentToRefusesALinkOutOfAListedFolder(t *testing.T) {
	c, _, home := saveHome(t, "Documents/Inbox")
	for name, outside := range map[string]string{"agents": "Work/agents/private", "elsewhere": "Documents"} {
		link := filepath.Join(home, "Documents/Inbox", name)
		if err := os.Symlink(filepath.Join(home, outside), link); err != nil {
			t.Fatal(err)
		}
		if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, link); !errors.Is(err, errFolderNotAllowed) {
			t.Errorf("%s: err = %v, want errFolderNotAllowed", name, err)
		}
		if names := filesIn(t, filepath.Join(home, outside)); len(names) != 0 {
			t.Errorf("%s: written through the link: %v", name, names)
		}
	}
}

// A listed folder that is itself a link counts as the folder it points to.
func TestSaveFoldersResolveAListedLink(t *testing.T) {
	c, _, home := saveHome(t)
	link := filepath.Join(home, "Shortcut")
	if err := os.Symlink(filepath.Join(home, "Work/agents"), link); err != nil {
		t.Fatal(err)
	}
	writeSaveList(t, c.save.List, home, link)
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(link, "security")); err == nil {
		t.Fatal("saved into Work through a listed link")
	}
	if f := c.save.Report().Folders[1]; f.Usable || f.Problem != protectedReason {
		t.Fatalf("listed link: %+v", f)
	}
}

func TestSaveFoldersWithADamagedList(t *testing.T) {
	c, _, home := saveHome(t, "Documents/Inbox")
	inbox := filepath.Join(home, "Documents/Inbox")
	tooMany := `{"version":1,"folders":[` + strings.Repeat(`"/a",`, maxSaveListEntries) + `"/a"]}`
	for name, content := range map[string]string{
		"not json":      "{nope",
		"other version": `{"version":2,"folders":["` + inbox + `"]}`,
		"too many":      tooMany,
		"too large":     `{"version":1,"folders":["` + inbox + `"],"x":"` + strings.Repeat("y", maxSaveListBytes) + `"}`,
	} {
		if err := os.WriteFile(c.save.List, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, inbox)
		if !errors.Is(err, errFolderNotAllowed) || !strings.Contains(err.Error(), "list of save folders") {
			t.Errorf("%s: err = %v, want a refusal that names the list", name, err)
		}
		r := c.save.Report()
		if r.ListProblem == "" || len(r.Folders) != 1 || !r.Folders[0].Default || !r.Folders[0].Usable {
			t.Errorf("%s: report = %+v, want the default folder only and a problem", name, r)
		}
		if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Downloads")); err != nil {
			t.Errorf("%s: Downloads must keep working: %v", name, err)
		}
	}
	// A link in place of the list is not read.
	other := filepath.Join(home, "other.json")
	writeSaveList(t, other, home, "Documents/Inbox")
	if err := os.Remove(c.save.List); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, c.save.List); err != nil {
		t.Fatal(err)
	}
	if r := c.save.Report(); r.ListProblem == "" || len(r.Folders) != 1 {
		t.Errorf("link as list: report = %+v", r)
	}
}

func TestSaveFoldersReport(t *testing.T) {
	c, _, home := saveHome(t, "Documents/Inbox", "Downloads", "Documents/Missing", "relative/path", "Work/agents", "Documents/Inbox")
	r := c.save.Report()
	type row struct {
		path    string
		usable  bool
		problem string
	}
	want := []row{
		{filepath.Join(home, "Downloads"), true, ""},
		{filepath.Join(home, "Documents/Inbox"), true, ""},
		{filepath.Join(home, "Documents/Missing"), false, "this folder does not exist"},
		{filepath.Join(home, "relative/path"), false, "this folder does not exist"},
		{filepath.Join(home, "Work/agents"), false, protectedReason},
	}
	if len(r.Folders) != len(want) {
		t.Fatalf("report = %+v", r.Folders)
	}
	for i, w := range want {
		got := r.Folders[i]
		if got.Path != w.path || got.Usable != w.usable || got.Problem != w.problem || got.Default != (i == 0) {
			t.Errorf("row %d = %+v, want %+v", i, got, w)
		}
	}
	if r.ListFile != c.save.List || r.ListProblem != "" {
		t.Errorf("list = %q, problem = %q", r.ListFile, r.ListProblem)
	}

	if err := os.WriteFile(c.save.List, []byte(`{"version":1,"folders":["Documents/Inbox"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if f := c.save.Report().Folders[1]; f.Usable || f.Problem != "not a full path" {
		t.Errorf("relative entry: %+v", f)
	}
}

// The closed folders are measured from the real home folder, so a caller
// cannot move them by setting HOME.
func TestRealHomeIgnoresHOME(t *testing.T) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || u.HomeDir == "" {
		t.Skip("this system has no user record to read the home folder from")
	}
	t.Setenv("HOME", t.TempDir())
	if got := RealHome(); got != u.HomeDir {
		t.Fatalf("RealHome() = %q with HOME set elsewhere, want %q", got, u.HomeDir)
	}
}

func TestSaveFoldersWithoutAHomeFolderSaveNothing(t *testing.T) {
	root := t.TempDir()
	c, scripts := saveClient(t, root)
	c.UseSaveFolders(SaveFolders{Home: "", Default: root})
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, root); err == nil {
		t.Fatal("saved without knowing the home folder")
	}
	if len(*scripts) != 0 || len(filesIn(t, root)) != 0 {
		t.Fatal("something was done although nothing can be saved")
	}
}

func TestCheckSaveFolder(t *testing.T) {
	const home = "/Users/x"
	downloads := []string{"/Users/x/Downloads"}
	trees := append(append([]protectedTree{}, builtinProtected...), protectedTree{"Work", []string{"Work/downloads"}})
	icloud := "/Users/x/Library/Mobile Documents/com~apple~CloudDocs"
	for _, tc := range []struct {
		real  string
		roots []string
		want  error
	}{
		{"/Users/x/Downloads", downloads, nil},
		{"/Users/x/Downloads/Tax/2026", downloads, nil},
		{"/Users/x/DownloadsEvil", downloads, errFolderNotAllowed},
		{"/Users/x/Documents", downloads, errFolderNotAllowed},
		{"/Users/x/Downloads/.ssh", downloads, errFolderProtected},
		{"/Users/x/Documents/Inbox", []string{"/Users/x/Downloads", "/Users/x/Documents/Inbox"}, nil},
		{"/Volumes/Disk/Inbox/a", []string{"/Volumes/Disk/Inbox"}, nil},
		{"/Volumes/Disk/.Trashes", []string{"/Volumes/Disk"}, errFolderProtected},
		{icloud + "/Inbox", []string{icloud + "/Inbox"}, nil},
		{icloud, []string{icloud}, nil},
		{"/Users/x/Library/Mobile Documents", []string{"/Users/x/Library/Mobile Documents"}, errFolderProtected},
		{"/Users/x/Library/Mobile Documents/com~apple~CloudDocsEvil", []string{"/Users/x/Library"}, errFolderProtected},
		{"/Users/x/Library/LaunchAgents", []string{"/Users/x/Library"}, errFolderProtected},
		{"/Users/x/library/LaunchAgents", []string{"/Users/x/library"}, errFolderProtected},
		{"/Users/x/Work/agents", []string{"/Users/x/Work"}, errFolderProtected},
		{"/Users/x/work/agents", []string{"/Users/x/work"}, errFolderProtected},
		{"/Users/x/Work", []string{"/Users/x/Work"}, errFolderProtected},
		{"/Users/x/Work/downloads", []string{"/Users/x/Work/downloads"}, nil},
		{"/Users/x/Work/downloads/a/b", []string{"/Users/x/Work/downloads"}, nil},
		{"/Users/x/Work/downloads_evil", []string{"/Users/x/Work"}, errFolderProtected},
		{"/Users/x/.Trash/Downloads", []string{"/Users/x/.Trash/Downloads"}, errFolderProtected},
		{"/tmp", []string{"/"}, errFolderNotAllowed},
		{"/tmp", []string{""}, errFolderNotAllowed},
		{"/tmp", nil, errFolderNotAllowed},
	} {
		if err := checkSaveFolder(tc.real, tc.roots, home, trees); err != tc.want {
			t.Errorf("checkSaveFolder(%q, %q) = %v, want %v", tc.real, tc.roots, err, tc.want)
		}
	}
	if err := checkSaveFolder("/Users/x/Downloads", downloads, "", trees); err != errFolderProtected {
		t.Errorf("with no home folder: %v, want errFolderProtected", err)
	}
}

// A folder's real path must come back right however deep the caller's stack
// is. v0.6.1 gave macOS the buffer's address as a plain number: when Go moved
// the goroutine's stack before the call, the path was written somewhere else,
// the buffer stayed empty and the save was refused. Each new goroutine starts
// on a small stack, so walking the depth up makes the stack move at every
// possible point of the call.
func TestRealFolderAtAnyStackDepth(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for depth := 0; depth < 600; depth++ {
		for _, descend := range []func(string, int) error{realFolderBelow, realFolderBelowWide} {
			done := make(chan error, 1)
			go func() { done <- descend(dir, depth) }()
			if err := <-done; err != nil {
				t.Fatalf("depth %d: %v", depth, err)
			}
		}
	}
}

//go:noinline
func realFolderBelow(dir string, depth int) error {
	var pad [16]byte
	defer runtime.KeepAlive(&pad)
	if depth > 0 {
		return realFolderBelow(dir, depth-1)
	}
	return checkRealFolder(dir)
}

//go:noinline
func realFolderBelowWide(dir string, depth int) error {
	var pad [56]byte
	defer runtime.KeepAlive(&pad)
	if depth > 0 {
		return realFolderBelowWide(dir, depth-1)
	}
	return checkRealFolder(dir)
}

func checkRealFolder(dir string) error {
	got, err := realFolder(dir)
	if err != nil {
		return err
	}
	if got != dir {
		return fmt.Errorf("real path %q, want %q", got, dir)
	}
	return nil
}

// Without the owner's file only the built-in places stay closed: the tool
// names no folder of anyone's own.
func TestProtectedFileMissingAddsNothing(t *testing.T) {
	c, _, home := saveHome(t, "Work/agents")
	c.save.Protected = filepath.Join(filepath.Dir(c.save.Protected), "missing.json")
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Work/agents/private")); err != nil {
		t.Fatalf("a listed folder with no protected file: %v", err)
	}
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Library/LaunchAgents")); err == nil {
		t.Fatal("Library stays closed without the file")
	}
	if r := c.save.Report(); r.ProtectedProblem != "" {
		t.Fatalf("a missing file is no problem: %+v", r)
	}
	c.save.Protected = ""
	if r := c.save.Report(); r.ProtectedProblem != "" || !r.Folders[1].Usable {
		t.Fatalf("no file named: %+v", r)
	}
}

// A listed folder inside a protected tree stays closed; its open folder works.
func TestProtectedFileClosesItsTrees(t *testing.T) {
	c, _, home := saveHome(t, "Work/agents", "Work/downloads")
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Work/agents/private")); err == nil {
		t.Fatal("saved into a protected tree")
	}
	if _, err := c.SaveAttachmentTo(context.Background(), saveMessage, 1, filepath.Join(home, "Work/downloads/today")); err != nil {
		t.Fatalf("the open folder of a protected tree: %v", err)
	}
	if f := c.save.Report().Folders[1]; f.Usable || f.Problem != protectedReason {
		t.Fatalf("Work/agents: %+v", f)
	}
}

// A damaged protected-folders file closes everything: Downloads too, and
// attaching too. The report and the refusal say why.
func TestProtectedFileDamagedClosesEverything(t *testing.T) {
	for name, content := range map[string]string{
		"not json":         "{nope",
		"two documents":    workTrees + workTrees,
		"other version":    `{"version":2,"trees":[]}`,
		"unknown field":    `{"version":1,"trees":[],"x":1}`,
		"absolute tree":    `{"version":1,"trees":[{"tree":"/Users/x/Work","open":[]}]}`,
		"empty tree":       `{"version":1,"trees":[{"tree":"","open":[]}]}`,
		"dot dot":          `{"version":1,"trees":[{"tree":"Work/../Documents","open":[]}]}`,
		"unclean":          `{"version":1,"trees":[{"tree":"Work/","open":[]}]}`,
		"open outside":     `{"version":1,"trees":[{"tree":"Work","open":["Documents"]}]}`,
		"open is the tree": `{"version":1,"trees":[{"tree":"Work","open":["Work"]}]}`,
		"open by prefix":   `{"version":1,"trees":[{"tree":"Work","open":["Workshop"]}]}`,
		"too many trees":   `{"version":1,"trees":[` + strings.Repeat(`{"tree":"a","open":[]},`, maxProtectedTrees) + `{"tree":"a","open":[]}]}`,
		"too many open":    `{"version":1,"trees":[{"tree":"a","open":[` + strings.Repeat(`"a/b",`, maxProtectedOpen) + `"a/b"]}]}`,
		"too large":        `{"version":1,"trees":[],"x":"` + strings.Repeat("y", maxProtectedBytes) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			env := newAttachEnv(t, "Documents/Inbox")
			if err := os.WriteFile(env.c.save.Protected, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			assertEverythingClosed(t, env)
		})
	}
}

func TestProtectedFileMustBeRootsAlone(t *testing.T) {
	t.Run("a link", func(t *testing.T) {
		env := newAttachEnv(t, "Documents/Inbox")
		other := filepath.Join(filepath.Dir(env.c.save.Protected), "other.json")
		if err := os.Rename(env.c.save.Protected, other); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, env.c.save.Protected); err != nil {
			t.Fatal(err)
		}
		assertEverythingClosed(t, env)
	})
	t.Run("a folder", func(t *testing.T) {
		env := newAttachEnv(t, "Documents/Inbox")
		if err := os.Remove(env.c.save.Protected); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(env.c.save.Protected, 0o755); err != nil {
			t.Fatal(err)
		}
		assertEverythingClosed(t, env)
	})
	for _, mode := range []os.FileMode{0o664, 0o646, 0o666} {
		t.Run("writable "+mode.String(), func(t *testing.T) {
			env := newAttachEnv(t, "Documents/Inbox")
			if err := os.Chmod(env.c.save.Protected, mode); err != nil {
				t.Fatal(err)
			}
			assertEverythingClosed(t, env)
		})
	}
	t.Run("a writable folder", func(t *testing.T) {
		env := newAttachEnv(t, "Documents/Inbox")
		if err := os.Chmod(filepath.Dir(env.c.save.Protected), 0o777); err != nil {
			t.Fatal(err)
		}
		assertEverythingClosed(t, env)
	})
	t.Run("a file of another owner", func(t *testing.T) {
		env := newAttachEnv(t, "Documents/Inbox")
		protectedFileOwner = uint32(os.Getuid()) + 1 // the folder still passes: the file check alone fails
		assertEverythingClosed(t, env)
	})
	t.Run("a folder of another owner", func(t *testing.T) {
		env := newAttachEnv(t, "Documents/Inbox")
		protectedDirOwner = uint32(os.Getuid()) + 1
		assertEverythingClosed(t, env)
	})
}

// The real owner is root: a file this test made is not trusted.
func TestProtectedFileOwnerIsRoot(t *testing.T) {
	if protectedFileOwner != 0 || protectedDirOwner != 0 {
		t.Fatalf("protectedFileOwner = %d, protectedDirOwner = %d, want root", protectedFileOwner, protectedDirOwner)
	}
	if os.Getuid() == 0 {
		t.Skip("running as root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "p.json")
	if err := os.WriteFile(path, []byte(workTrees), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readProtectedFile(path); err == nil {
		t.Fatal("a file owned by this user was trusted")
	}
}

func assertEverythingClosed(t *testing.T, env *attachEnv) {
	t.Helper()
	ctx := context.Background()
	r := env.c.save.Report()
	if r.ProtectedProblem == "" || !strings.Contains(r.ProtectedProblem, "protected folders") {
		t.Fatalf("the report does not name the problem: %+v", r)
	}
	for _, f := range r.Folders {
		if f.Usable {
			t.Errorf("%s is usable", f.Path)
		}
	}
	for _, dir := range []string{"Downloads", "Documents/Inbox"} {
		target := filepath.Join(env.home, dir)
		_, err := env.c.SaveAttachmentTo(ctx, saveMessage, 1, target)
		if err == nil || !strings.Contains(err.Error(), "protected folders") {
			t.Errorf("save into %s: %v", dir, err)
		}
		if names := filesIn(t, target); len(names) != 0 {
			t.Errorf("%s: written although closed: %v", dir, names)
		}
	}
	a := env.file("Downloads/a.pdf", 10)
	if _, err := env.c.prepareAttachments(ctx, []string{a}); err == nil || !strings.Contains(err.Error(), "protected folders") {
		t.Errorf("attach from Downloads: %v", err)
	}
	if _, err := env.c.CreateDraft(ctx, newDraftInput(a)); err == nil {
		t.Error("a draft with a file was made although every folder is closed")
	}
	if len(env.draftScripts()) != 0 {
		t.Error("Mail was asked to make a draft")
	}
}
