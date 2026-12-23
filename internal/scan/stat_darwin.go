package scan

import (
	"os"
	"syscall"
)

// StatOf extracts the fields that reveal a change.
func StatOf(fi os.FileInfo) Stat {
	st := Stat{Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		st.CTime, st.Ino = sys.Ctimespec.Nano(), sys.Ino
	}
	return st
}
