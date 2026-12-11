package mail

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// SaveFolders says where attachments may be saved.
//
// Default is always allowed, and is where a save goes when no folder is
// named. List is a file with more folders, chosen by the owner of this Mac:
//
//	{"version":1,"folders":["/Users/x/Documents/Inbox"]}
//
// A missing list means Default only. So does a damaged one, and the report
// says so. The list is read again on every save.
//
// Whatever the list says, nothing is saved in a hidden folder or in Library
// outside iCloud Drive: those places hold what runs on this Mac. Protected
// names a file, owned by root, with more folders that stay closed in the
// same way, for example:
//
//	{"version":1,"trees":[{"tree":"Work","open":["Work/downloads"]}]}
//
// Each tree is a folder of the home folder; open lists the few folders
// inside it that a list may still open. A missing file adds nothing. A file
// that is damaged, not owned by root, writable by anyone but root, or a
// link closes every folder: nothing is saved and nothing is attached until
// the owner fixes it. Home is where all of these are measured from, so it
// must be the real home folder (RealHome), never one read from the
// environment.
type SaveFolders struct {
	Home      string
	Default   string
	List      string
	Protected string
}

// SaveFolderStatus is one folder attachments could be saved in.
type SaveFolderStatus struct {
	Path    string `json:"path"`
	Usable  bool   `json:"usable"`
	Default bool   `json:"default,omitempty"`
	Problem string `json:"problem,omitempty"`
}

// SaveFolderReport is every save folder with its state, for people and for
// the settings pane.
type SaveFolderReport struct {
	Folders          []SaveFolderStatus `json:"save_folders"`
	ListFile         string             `json:"list_file,omitempty"`
	ListProblem      string             `json:"list_problem,omitempty"`
	ProtectedFile    string             `json:"protected_file,omitempty"`
	ProtectedProblem string             `json:"protected_problem,omitempty"`
}

const (
	maxSaveListBytes   = 64 << 10
	maxSaveListEntries = 32

	maxProtectedBytes = 16 << 10
	maxProtectedTrees = 32
	maxProtectedOpen  = 8

	// DefaultProtectedFile is where the owner of a Mac lists more folders
	// that stay closed. Only root can write it.
	DefaultProtectedFile = "/private/etc/apple-mail-mcp/protected-folders.json"
)

var (
	// errFolderNotAllowed is a save into a folder that is not on the list.
	errFolderNotAllowed = errors.New("nothing was saved: attachments are saved only in these folders or a folder inside one of them")
	// errFolderProtected is a save into a place no list can open.
	errFolderProtected = errors.New("nothing was saved: " + protectedReason)
	// The same two rules, for a file to attach to a draft.
	errAttachNotAllowed = errors.New("nothing was attached: files can be attached only from these folders or a folder inside one of them")
	errAttachProtected  = errors.New("nothing was attached: " + attachProtectedReason)
)

const (
	protectedReason       = "attachments are never saved in a hidden folder, in Library outside iCloud Drive, or in a folder this Mac's owner protected"
	attachProtectedReason = "files are never attached from a hidden folder, from Library outside iCloud Drive, or from a folder this Mac's owner protected"
	tooBroadReason        = "too broad: choose a folder inside the home folder, not the home folder itself or one above it"
)

// protectedTree is a folder of the home folder that stays closed, with the
// few folders inside it that a list may open. Both are relative to the home
// folder.
type protectedTree struct {
	tree string
	open []string
}

// builtinProtected stay closed on every Mac. The owner's file adds to them.
var builtinProtected = []protectedTree{
	{"Library", []string{"Library/Mobile Documents/com~apple~CloudDocs"}},
}

// protectedFileOwner and protectedDirOwner are the user ids the
// protected-folders file and its folder must belong to: root. Tests in this
// package set their own, since they cannot make a file owned by root; two
// variables let each check be tested alone.
var (
	protectedFileOwner uint32 = 0
	protectedDirOwner  uint32 = 0
)

// RealHome is the user's home folder as the system's user database has it.
// $HOME is only the fallback: a caller who sets HOME must not be able to move
// the closed folders somewhere else.
func RealHome() string {
	if home, ok := databaseHome(); ok {
		return home
	}
	home, _ := os.UserHomeDir()
	return home
}

// databaseHome is the home folder from the user database alone, with no
// fallback. The XCOM Broker socket is found with it, so $HOME can never move it.
func databaseHome() (string, bool) {
	u, err := user.LookupId(strconv.Itoa(os.Getuid()))
	if err != nil || u.HomeDir == "" {
		return "", false
	}
	return u.HomeDir, true
}

// UseSaveFolders sets where attachments may be saved. With no Default,
// saving is refused.
func (c *Client) UseSaveFolders(s SaveFolders) {
	c.save = s
}

// Report lists every save folder and whether it can be used right now.
func (s SaveFolders) Report() SaveFolderReport {
	res := s.resolve()
	r := SaveFolderReport{Folders: []SaveFolderStatus{}, ListFile: s.List, ListProblem: res.listProblem, ProtectedFile: s.Protected, ProtectedProblem: res.protectedProblem}
	for _, root := range res.roots {
		r.Folders = append(r.Folders, root.SaveFolderStatus)
	}
	return r
}

// saveRoot is a save folder with its real path (every link resolved).
type saveRoot struct {
	SaveFolderStatus
	real string
}

// resolvedFolders is the save folders as they are right now.
type resolvedFolders struct {
	roots []saveRoot
	// home is the real home folder: "" when it cannot be found, and then
	// nothing is usable.
	home string
	// trees are the folders that stay closed: the built-in ones and the
	// owner's.
	trees            []protectedTree
	listProblem      string
	protectedProblem string
}

// resolve checks the protected-folders file, the default folder and every
// listed folder afresh, and returns the folders in order. When the
// protected-folders file is damaged no folder is usable.
func (s SaveFolders) resolve() resolvedFolders {
	res := resolvedFolders{home: s.realHome()}
	extra, err := readProtectedFile(s.Protected)
	if err != nil {
		res.protectedProblem = err.Error()
	}
	res.trees = append(append([]protectedTree{}, builtinProtected...), extra...)
	home := res.home
	seen := map[string]bool{}
	add := func(path string, isDefault bool) {
		root := saveRoot{SaveFolderStatus: SaveFolderStatus{Path: path, Default: isDefault}}
		root.real, root.Problem = saveRootProblem(path, home, res.trees)
		if root.Problem == "" && res.protectedProblem != "" {
			root.Problem = res.protectedProblem + ", so nothing is saved or attached until the owner of this Mac fixes it"
		}
		root.Usable = root.Problem == ""
		key := root.real
		if key == "" {
			key = filepath.Clean(path)
		}
		if seen[key] {
			return
		}
		seen[key] = true
		res.roots = append(res.roots, root)
	}
	if s.Default != "" {
		add(s.Default, true)
	}
	listed, err := readSaveList(s.List)
	if err != nil {
		res.listProblem = err.Error()
		return res
	}
	for _, path := range listed {
		add(path, false)
	}
	return res
}

// realHome is Home with every link resolved. A home folder that exists but
// cannot be opened gives "", which closes everything.
func (s SaveFolders) realHome() string {
	if s.Home == "" || !filepath.IsAbs(s.Home) {
		return ""
	}
	real, err := realFolder(s.Home)
	if err == nil {
		return real
	}
	if errors.Is(err, fs.ErrNotExist) {
		return filepath.Clean(s.Home)
	}
	return ""
}

// saveRootProblem says why a folder cannot be a save folder, or "".
func saveRootProblem(path, home string, trees []protectedTree) (real, problem string) {
	if !filepath.IsAbs(path) {
		return "", "not a full path"
	}
	real, err := realFolder(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", "this folder does not exist"
		}
		return "", "this folder cannot be opened"
	}
	if home == "" {
		return real, "the home folder of this Mac's user could not be found"
	}
	if real == "/" || within(home, real) {
		return real, tooBroadReason
	}
	if protectedPath(real, home, trees) {
		return real, protectedReason
	}
	return real, ""
}

// checkSaveFolder works on real paths only: real is the folder to write,
// roots are the usable save folders, home is the user's home folder, trees
// are the folders that stay closed.
func checkSaveFolder(real string, roots []string, home string, trees []protectedTree) error {
	inside := false
	for _, root := range roots {
		if root != "" && root != "/" && within(real, root) {
			inside = true
			break
		}
	}
	if !inside {
		return errFolderNotAllowed
	}
	if home == "" || protectedPath(real, home, trees) {
		return errFolderProtected
	}
	return nil
}

// protectedPath reports whether a real path is somewhere nothing is saved.
// Names are compared without case: the Mac's disk does not tell Library from
// library.
func protectedPath(real, home string, trees []protectedTree) bool {
	for _, part := range strings.Split(real, "/") {
		if strings.HasPrefix(part, ".") {
			return true
		}
	}
	if home == "" || home == "/" {
		return true
	}
	for _, t := range trees {
		if !withinFold(real, filepath.Join(home, t.tree)) {
			continue
		}
		opened := false
		for _, o := range t.open {
			if withinFold(real, filepath.Join(home, o)) {
				opened = true
				break
			}
		}
		if !opened {
			return true
		}
	}
	return false
}

func within(path, folder string) bool {
	return path == folder || strings.HasPrefix(path, folder+"/")
}

func withinFold(path, folder string) bool {
	return within(strings.ToLower(path), strings.ToLower(folder))
}

// readSaveList reads the owner's list of extra save folders. A missing file
// is an empty list.
func readSaveList(path string) ([]string, error) {
	if path == "" {
		return nil, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("the list of save folders cannot be read")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the list of save folders is not a plain file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("the list of save folders cannot be read")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxSaveListBytes+1))
	if err != nil {
		return nil, errors.New("the list of save folders cannot be read")
	}
	if len(data) > maxSaveListBytes {
		return nil, errors.New("the list of save folders is too large")
	}
	var list struct {
		Version int      `json:"version"`
		Folders []string `json:"folders"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, errors.New("the list of save folders is damaged")
	}
	if list.Version != 1 {
		return nil, errors.New("the list of save folders has a version this program does not know")
	}
	if len(list.Folders) > maxSaveListEntries {
		return nil, fmt.Errorf("the list of save folders is too long (at most %d folders)", maxSaveListEntries)
	}
	return list.Folders, nil
}

// notAllowedError names the folders a save may go to.
func notAllowedError(base error, roots []saveRoot, listProblem string) error {
	var names []string
	for _, root := range roots {
		if root.Usable {
			names = append(names, strconv.Quote(root.Path))
		}
	}
	msg := strings.Join(names, ", ") + ". The owner of this Mac chooses the list"
	if listProblem != "" {
		msg += " (" + listProblem + ", so only the default folder is used)"
	}
	return fmt.Errorf("%w: %s", base, msg)
}

// readProtectedFile reads the owner's protected folders. A missing file is
// none. The file and its folder must be owned by root (protectedFileOwner)
// and writable by no one else, and the file must not be a link: otherwise
// it counts as damaged, and a damaged file closes every folder.
func readProtectedFile(path string) ([]protectedTree, error) {
	if path == "" {
		return nil, nil
	}
	damaged := errors.New("the list of protected folders (" + path + ") is damaged")
	if dir, err := os.Lstat(filepath.Dir(path)); err == nil {
		if !dir.IsDir() || !ownedByRootOnly(dir, protectedDirOwner) {
			return nil, errors.New("the folder of the list of protected folders (" + filepath.Dir(path) + ") is not owned by root alone")
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, damaged
	}
	fd, err := retryInterrupted(func() (int, error) {
		return unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	})
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, damaged
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, damaged
	}
	if !ownedByRootOnly(info, protectedFileOwner) {
		return nil, errors.New("the list of protected folders (" + path + ") is not owned by root alone")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxProtectedBytes+1))
	if err != nil || len(data) > maxProtectedBytes {
		return nil, damaged
	}
	var file struct {
		Version int `json:"version"`
		Trees   []struct {
			Tree string   `json:"tree"`
			Open []string `json:"open"`
		} `json:"trees"`
	}
	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil || dec.More() {
		return nil, damaged
	}
	if file.Version != 1 || len(file.Trees) > maxProtectedTrees {
		return nil, damaged
	}
	trees := make([]protectedTree, 0, len(file.Trees))
	for _, t := range file.Trees {
		if !plainRelative(t.Tree) || len(t.Open) > maxProtectedOpen {
			return nil, damaged
		}
		for _, o := range t.Open {
			if !plainRelative(o) || o == t.Tree || !strings.HasPrefix(o, t.Tree+"/") {
				return nil, damaged
			}
		}
		trees = append(trees, protectedTree{tree: t.Tree, open: append([]string{}, t.Open...)})
	}
	return trees, nil
}

// ownedByRootOnly reports whether a file belongs to owner (root, outside
// tests) and no group or other user can write it.
func ownedByRootOnly(info fs.FileInfo, owner uint32) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == owner && info.Mode().Perm()&0o022 == 0
}

// plainRelative is a path below the home folder: not empty, not absolute,
// already clean, with no "." or ".." part. A hidden part is allowed here:
// hidden folders are closed anyway.
func plainRelative(p string) bool {
	if p == "" || filepath.IsAbs(p) || filepath.Clean(p) != p || len(p) > 1024 {
		return false
	}
	for _, part := range strings.Split(p, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}
