//go:build unix

package replica

import (
	"os"
	"syscall"
)

// inheritOwner gives a new file the owner of what it replaces, or of its folder.
// It matters when root updates files that belong to a service account.
func inheritOwner(root *os.Root, path string, like os.FileInfo) {
	if os.Geteuid() != 0 || like == nil {
		return
	}
	if st, ok := like.Sys().(*syscall.Stat_t); ok && (st.Uid != 0 || st.Gid != 0) {
		root.Lchown(path, int(st.Uid), int(st.Gid))
	}
}

func transient(error) bool { return false }
