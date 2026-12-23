// Package disk writes files so that a crash leaves either the old or the new
// content, never a mix.
package disk

import (
	"os"
	"path/filepath"
)

// Relaxed skips waiting for the disk. Tests set it: they cut connections, not
// the power.
var Relaxed bool

// Sync waits until f is safely on disk.
func Sync(f *os.File) error {
	if Relaxed {
		return nil
	}
	return f.Sync()
}

// WriteFile replaces a file in one step.
func WriteFile(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	f.Chmod(perm)
	if err := Sync(f); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
