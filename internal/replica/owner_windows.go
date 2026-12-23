package replica

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

func inheritOwner(*os.Root, string, os.FileInfo) {}

// transient reports errors that virus scanners and indexers cause by opening a
// file for a moment.
func transient(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
