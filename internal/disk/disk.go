// Package disk writes files so that a crash leaves either the old or the new
// content, never a mix.
package disk

import (
	"os"
	"path/filepath"
	"time"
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
	return write(path, data, perm, nil)
}

// Rewrite is WriteFile for a file that is there already and stays what it is:
// mode and owner are the same afterwards. It fails if the file is protected
// against changes, even where it could be replaced.
func Rewrite(path string, data []byte) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	f.Close()
	if err != nil {
		return err
	}
	return write(path, data, st.Mode().Perm(), st)
}

func write(path string, data []byte, perm os.FileMode, like os.FileInfo) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := sameOwner(f, like); err != nil {
		f.Close()
		return err
	}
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
	return Rename(f.Name(), path)
}

// Patiently retries for a moment when another program has the file open. Only
// Windows minds that; there, virus scanners open every new file.
func Patiently(do func() error) (err error) {
	for wait := 10 * time.Millisecond; ; wait *= 2 {
		if err = do(); err == nil || !transient(err) || wait > 700*time.Millisecond {
			return err
		}
		time.Sleep(wait)
	}
}

// Rename is os.Rename with patience.
func Rename(from, to string) error { return Patiently(func() error { return os.Rename(from, to) }) }

// Remove is os.Remove with patience.
func Remove(path string) error { return Patiently(func() error { return os.Remove(path) }) }
