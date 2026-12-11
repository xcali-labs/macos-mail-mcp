//go:build darwin || linux

package mail

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// saveFolder is an open folder that attachments are written into. Every write
// goes through the open handle, so the folder that was checked is the folder
// that is written, even if a path is swapped for a link in between.
type saveFolder struct {
	dir  *os.File
	real string
}

// openFolder opens a folder and asks the system where it really is, with
// every link resolved.
func openFolder(path string) (*saveFolder, error) {
	fd, err := retryInterrupted(func() (int, error) {
		return unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		return nil, err
	}
	real, err := folderRealPath(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return &saveFolder{dir: os.NewFile(uintptr(fd), path), real: filepath.Clean(real)}, nil
}

func (s *saveFolder) Close() error { return s.dir.Close() }

// retryInterrupted opens again when a signal cut the call short. macOS does
// that under load, and the os package retries in the same way.
func retryInterrupted(open func() (int, error)) (int, error) {
	for {
		fd, err := open()
		if err != unix.EINTR {
			return fd, err
		}
	}
}

// create makes a new file in the folder. It never replaces a file and never
// follows a link planted under the name.
func (s *saveFolder) create(name string) (*os.File, error) {
	fd, err := retryInterrupted(func() (int, error) {
		return unix.Openat(int(s.dir.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	})
	if err != nil {
		return nil, &os.PathError{Op: "create", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), filepath.Join(s.real, name)), nil
}

func (s *saveFolder) remove(name string) error {
	return unix.Unlinkat(int(s.dir.Fd()), name, 0)
}

// realFolder is where a folder really is, with every link resolved.
func realFolder(path string) (string, error) {
	f, err := openFolder(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	return f.real, nil
}

// openSaveFolder opens dir for saving after checking, on its real path, that
// it is a save folder or a folder inside one, and not in a place that stays
// closed (hidden, Library outside iCloud Drive, a folder the owner of this
// Mac protected).
func (c *Client) openSaveFolder(dir string) (*saveFolder, error) {
	return c.openAllowedFolder(dir, savePurpose)
}

// openAttachFolder opens the folder of a file to attach to a draft. The
// folders are the save folders, with the same rules.
func (c *Client) openAttachFolder(dir string) (*saveFolder, error) {
	return c.openAllowedFolder(dir, attachPurpose)
}

// folderPurpose words the refusals: the rules are the same for saving a file
// and for attaching one.
type folderPurpose struct {
	notSetUp   string
	noHome     string
	cannotUse  string // %s: the default folder, %s: the reason
	notFolder  string // %s: the folder
	notAllowed error
	protected  error
}

var (
	savePurpose = folderPurpose{
		notSetUp:   "saving attachments is not set up on this computer",
		noHome:     "nothing was saved: the home folder of this Mac's user could not be found",
		cannotUse:  "nothing was saved: %s cannot be used (%s)",
		notFolder:  "nothing was saved: %s is not a folder",
		notAllowed: errFolderNotAllowed,
		protected:  errFolderProtected,
	}
	attachPurpose = folderPurpose{
		notSetUp:   "attaching files is not set up on this computer",
		noHome:     "nothing was attached: the home folder of this Mac's user could not be found",
		cannotUse:  "nothing was attached: %s cannot be used (%s)",
		notFolder:  "nothing was attached: the folder %s could not be opened",
		notAllowed: errAttachNotAllowed,
		protected:  errAttachProtected,
	}
)

func (c *Client) openAllowedFolder(dir string, p folderPurpose) (*saveFolder, error) {
	if c.save.Default == "" {
		return nil, errors.New(p.notSetUp)
	}
	res := c.save.resolve()
	roots, home, listProblem := res.roots, res.home, res.listProblem
	if home == "" {
		return nil, errors.New(p.noHome)
	}
	var usable []string
	for _, root := range roots {
		if root.Usable {
			usable = append(usable, root.real)
		}
	}
	if len(usable) == 0 {
		return nil, fmt.Errorf(p.cannotUse, c.save.Default, roots[0].Problem)
	}
	folder, err := openFolder(dir)
	if err != nil {
		return nil, fmt.Errorf(p.notFolder, dir)
	}
	if err := checkSaveFolder(folder.real, usable, home, res.trees); err != nil {
		_ = folder.Close()
		if errors.Is(err, errFolderNotAllowed) {
			return nil, notAllowedError(p.notAllowed, roots, listProblem)
		}
		return nil, p.protected
	}
	return folder, nil
}

// statRegularFile opens a file by name relative to the folder's descriptor,
// never following a link and never waiting on a pipe, and says how big it is.
// The content is not read. It is an error unless the file is a regular file
// with at least one byte.
func (s *saveFolder) statRegularFile(name string) (int64, error) {
	fd, err := retryInterrupted(func() (int, error) {
		return unix.Openat(int(s.dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		switch err {
		case unix.ELOOP:
			return 0, errFileIsLink
		case unix.ENOENT:
			return 0, errFileMissing
		}
		return 0, errFileUnreadable
	}
	defer unix.Close(fd)
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return 0, errFileUnreadable
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
	case unix.S_IFDIR:
		return 0, errFileIsFolder
	default:
		return 0, errFileNotRegular
	}
	if st.Size < 1 {
		return 0, errFileEmpty
	}
	return st.Size, nil
}
