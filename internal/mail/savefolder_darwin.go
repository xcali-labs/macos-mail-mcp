package mail

import (
	"bytes"
	"errors"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// folderRealPath asks macOS for the path of an open folder (F_GETPATH).
//
// The buffer's address is converted inside the syscall.Syscall call itself.
// That is the one form Go keeps valid. Handed on as a plain number through an
// ordinary function (unix.FcntlInt, as in v0.6.1), the address goes stale when
// the goroutine's stack is moved first: macOS then writes the path into
// memory the buffer has left, and the buffer stays empty.
func folderRealPath(fd int) (string, error) {
	var buf [1024]byte // MAXPATHLEN
	if _, _, errno := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), uintptr(unix.F_GETPATH), uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return "", errno
	}
	n := bytes.IndexByte(buf[:], 0)
	if n <= 0 {
		return "", errors.New("the folder's path could not be read")
	}
	return string(buf[:n]), nil
}
