//go:build !linux && !darwin

package scan

import "os"

// StatOf extracts the fields that reveal a change.
func StatOf(fi os.FileInfo) Stat {
	return Stat{Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
}
