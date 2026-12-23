package replica

import (
	"context"
	"os"
	"time"
)

// Lock is a held lock file.
type Lock struct{ f *os.File }

// TryLock takes the lock at path, or returns nil if someone else holds it.
func TryLock(path string) (*Lock, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	ok, err := tryLock(f)
	if !ok || err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f}, nil
}

// WaitLock keeps trying until the lock is free or ctx ends.
func WaitLock(ctx context.Context, path string) (*Lock, error) {
	for {
		l, err := TryLock(path)
		if l != nil || err != nil {
			return l, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Unlock releases the lock.
func (l *Lock) Unlock() {
	if l != nil {
		l.f.Close()
	}
}
