//go:build unix

package disk

import (
	"os"
	"syscall"
)

// sameOwner gives a new file the owner of another one, and its group if possible.
func sameOwner(f *os.File, like os.FileInfo) error {
	if like == nil {
		return nil
	}
	mine, err := f.Stat()
	if err != nil {
		return err
	}
	a, b := mine.Sys().(*syscall.Stat_t), like.Sys().(*syscall.Stat_t)
	if a.Uid != b.Uid {
		return f.Chown(int(b.Uid), int(b.Gid))
	}
	if a.Gid != b.Gid {
		f.Chown(-1, int(b.Gid))
	}
	return nil
}

func transient(error) bool { return false }
