package store

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/TheSorry404/synonym/internal/object"
)

func open(t *testing.T, dir string) *Store {
	t.Helper()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func blob(i int) []byte { return bytes.Repeat([]byte(fmt.Sprintf("content %d ", i)), i%50+1) }

func (s *Store) check(t *testing.T, i int) {
	t.Helper()
	if got, err := s.Get(object.Sum(object.Blob, blob(i))); err != nil || !bytes.Equal(got, blob(i)) {
		t.Errorf("content %d: %d bytes, %v", i, len(got), err)
	}
}

func TestStore(t *testing.T) {
	dir := t.TempDir()
	// Many small batches, so that packs get merged.
	for batch := range 40 {
		s := open(t, dir)
		for i := range 5 {
			h, err := s.Put(object.Blob, blob(batch*5+i))
			if err != nil || h != object.Sum(object.Blob, blob(batch*5+i)) {
				t.Fatal(h, err)
			}
			s.check(t, batch*5+i) // readable before it is flushed
		}
		if err := s.Flush(); err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	if packs, _ := filepath.Glob(filepath.Join(dir, "pack-*")); len(packs) > maxPacks+1 {
		t.Errorf("%d packs were never merged", len(packs))
	}
	s := open(t, dir)
	defer s.Close()
	for i := range 200 {
		s.check(t, i)
	}
	if _, err := s.Get(object.Hash{1}); !errors.Is(err, ErrMissing) {
		t.Errorf("a content that is not there: %v", err)
	}
	// The same bytes as a file and as a tree are different objects.
	if s.Has(object.Sum(object.Tree, blob(1))) {
		t.Error("kinds are mixed up")
	}

	removed, err := s.Sweep(func(h object.Hash) bool { return h == object.Sum(object.Blob, blob(7)) })
	if err != nil || removed != 199 {
		t.Errorf("swept %d, %v", removed, err)
	}
	s.check(t, 7)
	if s.Has(object.Sum(object.Blob, blob(8))) {
		t.Error("a swept content is still there")
	}
}

func TestLarge(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	data := make([]byte, 3<<20)
	rand.New(rand.NewSource(1)).Read(data)
	h := object.Sum(object.Blob, data)
	if err := s.PutLarge(object.Hash{9}, bytes.NewReader(data)); err == nil || s.Has(object.Hash{9}) {
		t.Errorf("content with the wrong hash was accepted: %v", err)
	}
	if err := s.PutLarge(h, bytes.NewReader(data)); err != nil || !s.Has(h) {
		t.Fatal(err)
	}
	f, err := s.Open(h)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(f)
	f.Close()
	if err != nil || !bytes.Equal(got, data) {
		t.Errorf("%d bytes, %v", len(got), err)
	}
	if n, err := s.Sweep(func(object.Hash) bool { return false }); err != nil || n != 1 || s.Has(h) {
		t.Errorf("swept %d, %v", n, err)
	}
}

// TestDamage breaks packs in all kinds of ways. The store must open, say so, and
// never hand out wrong content.
func TestDamage(t *testing.T) {
	for name, harm := range map[string]func([]byte) []byte{
		"cut short":     func(b []byte) []byte { return b[:len(b)/2] },
		"empty":         func(b []byte) []byte { return nil },
		"index flipped": func(b []byte) []byte { b[len(b)-footerSize-3] ^= 1; return b },
		"data flipped":  func(b []byte) []byte { b[len(packMagic)+9] ^= 0xff; return b },
		"zeros":         func(b []byte) []byte { return make([]byte, len(b)) },
	} {
		dir := t.TempDir()
		s := open(t, dir)
		s.Put(object.Blob, blob(1))
		s.Flush()
		s.Put(object.Blob, blob(2))
		s.Flush()
		s.Close()
		packs, _ := filepath.Glob(filepath.Join(dir, "pack-*"))
		if len(packs) != 2 {
			t.Fatalf("%d packs", len(packs))
		}
		data, _ := os.ReadFile(packs[0])
		os.WriteFile(packs[0], harm(data), 0o600)

		s = open(t, dir)
		readable := 0
		for i := 1; i <= 2; i++ {
			got, err := s.Get(object.Sum(object.Blob, blob(i)))
			if err == nil && !bytes.Equal(got, blob(i)) {
				t.Errorf("%s: wrong content", name)
			}
			if err == nil {
				readable++
			}
		}
		if readable != 1 {
			t.Errorf("%s: %d of 2 contents readable, want the one in the intact pack", name, readable)
		}
		if name != "data flipped" && len(s.Warnings) != 1 {
			t.Errorf("%s: warnings %v", name, s.Warnings)
		}
		s.Close()
	}

	// A crash in the middle of a batch leaves a temporary file behind.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "tmp-123"), []byte("half"), 0o600)
	open(t, dir).Close()
	if left, _ := filepath.Glob(filepath.Join(dir, "tmp-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestConcurrentPut(t *testing.T) {
	s := open(t, t.TempDir())
	defer s.Close()
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				if _, err := s.Put(object.Blob, blob(i)); err != nil {
					t.Error(err)
				}
				if i%50 == w {
					if err := s.Flush(); err != nil {
						t.Error(err)
					}
				}
			}
		}()
	}
	wg.Wait()
	for i := range 200 {
		s.check(t, i)
	}
}
