package mail

import (
	"os"
	"strconv"
)

// folderRealPath reads the path of an open folder from /proc. Linux runs the
// tests only; the tool itself ships for macOS.
func folderRealPath(fd int) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
}
