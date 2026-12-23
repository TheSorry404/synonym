package disk

import (
	"os"

	"golang.org/x/sys/unix"
)

// FlushesAll says that FlushAll exists here.
const FlushesAll = true

// FlushAll does what Sync does for everything written so far to the file system
// that holds dir. For many small files that is far quicker.
func FlushAll(dir *os.File) error {
	if Relaxed {
		return nil
	}
	return unix.Syncfs(int(dir.Fd()))
}
