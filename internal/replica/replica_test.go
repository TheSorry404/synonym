package replica

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
)

func open(t *testing.T) *Replica {
	t.Helper()
	disk.Relaxed = true
	t.Setenv("SYNONYM_HOME", filepath.Join(t.TempDir(), "home"))
	r, err := Create(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Lock(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Unlock)
	return r
}

func (r *Replica) write(t *testing.T, name, text string) {
	t.Helper()
	path := filepath.Join(r.Root, filepath.FromSlash(name))
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (r *Replica) read(name string) string {
	data, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(name)))
	if err != nil {
		return "(none)"
	}
	return string(data)
}

func (r *Replica) rescan(t *testing.T) {
	t.Helper()
	if err := r.Scan(nil, nil); err != nil {
		t.Fatal(err)
	}
}

// entry stores a content and describes a file that has it.
func (r *Replica) entry(t *testing.T, text string) *object.Entry {
	t.Helper()
	h, err := r.Store.Put(object.Blob, []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return &object.Entry{Mode: object.File, Hash: h, Size: int64(len(text))}
}

func TestApplyLooksTwice(t *testing.T) {
	r := open(t)
	r.write(t, "edited", "old")
	r.write(t, "deleted", "old")
	r.write(t, "fine", "old")
	r.write(t, "busy/file", "old")
	r.write(t, ".gitignore", "/secret-plan\n/dir\n")
	r.write(t, "secret-plan", "mine")
	r.write(t, "dir", "a file, and ignored")
	r.rescan(t)
	old := func(p string) *object.Entry { return r.Files.Get(p) }
	// Someone keeps working while the sync is going on.
	r.write(t, "edited", "edited since")
	r.write(t, "deleted", "edited since, too")

	missing := &object.Entry{Mode: object.File, Hash: object.Hash{1}, Size: 1}
	failed, err := r.Apply([]merge.Change{
		{Path: "edited", Old: old("edited"), New: r.entry(t, "new")},
		{Path: "deleted", Old: old("deleted")},
		{Path: "fine", Old: old("fine"), New: r.entry(t, "new")},
		{Path: "secret-plan", New: r.entry(t, "new")},
		{Path: "dir/x", New: r.entry(t, "new")},
		{Path: "never-sent", New: missing},
		{Path: "../outside", New: r.entry(t, "new")},
		{Path: "a/b/c", New: r.entry(t, "deep")},
	})
	if err != nil {
		t.Fatal(err)
	}
	why := map[string]string{}
	for _, f := range failed {
		why[f.Path] = f.Why
	}
	for path, text := range map[string]string{
		"edited": "changed during", "deleted": "changed during", "secret-plan": "in the way",
		"dir/x": "in the way", "never-sent": "did not arrive", "../outside": "not a safe path",
	} {
		if !strings.Contains(why[path], text) {
			t.Errorf("%s: %q, want something about %q", path, why[path], text)
		}
		delete(why, path)
	}
	if len(why) != 0 {
		t.Errorf("unexpected failures: %v", why)
	}
	for path, text := range map[string]string{"edited": "edited since", "deleted": "edited since, too", "fine": "new", "secret-plan": "mine", "dir": "a file, and ignored", "a/b/c": "deep"} {
		if got := r.read(path); got != text {
			t.Errorf("%s holds %q, want %q", path, got, text)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(r.Root, ".syn-tmp-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
	// What Apply believes to be there is what a scan finds.
	believed := r.Files.Clone()
	r.rescan(t)
	delete(believed, "edited")
	delete(believed, "deleted")
	seen := r.Files.Clone()
	delete(seen, "edited")
	delete(seen, "deleted")
	if !reflect.DeepEqual(believed, seen) {
		t.Errorf("believed %v\nfound %v", believed, seen)
	}
}

func TestSwaps(t *testing.T) {
	r := open(t)
	r.write(t, "file", "f")
	r.write(t, "folder/a", "a")
	r.write(t, "folder/b", "b")
	r.write(t, "Case", "c")
	r.rescan(t)
	to := object.Files{"file/inside": *r.entry(t, "f"), "folder": *r.entry(t, "now a file"), "case": *r.entry(t, "c")}
	failed, err := r.Apply(Diff(r.Files, to))
	if err != nil || len(failed) != 0 {
		t.Fatalf("%v, %v", failed, err)
	}
	r.rescan(t)
	if !reflect.DeepEqual(r.Files, to) {
		t.Errorf("got %v, want %v", r.Files, to)
	}
}

func TestHistoryAndCleanup(t *testing.T) {
	r := open(t)
	day := 24 * time.Hour
	big := strings.Repeat("large ", 100_000)
	for i := range 60 {
		before := r.Tree
		if i == 0 {
			r.rescan(t)
			before = r.Tree
		}
		text := fmt.Sprintf("version %d", i)
		if i == 3 || i == 57 {
			text = big + text
		}
		failed, err := r.Apply([]merge.Change{{Path: "f", Old: r.Files.Get("f"), New: r.contentFor(t, text)}})
		if err != nil || len(failed) != 0 {
			t.Fatal(failed, err)
		}
		if err := r.Record(Event{ID: fmt.Sprintf("%012d", i), Kind: "sync", Peer: "p", Before: before, After: r.Tree, Time: time.Now().Add(-time.Duration(60-i) * day)}); err != nil {
			t.Fatal(err)
		}
	}
	if removed, err := r.GC(); err != nil || removed == 0 {
		t.Fatalf("removed %d, %v", removed, err)
	}
	events, err := r.History()
	if err != nil || len(events) < 29 || len(events) > 31 {
		t.Fatalf("%d events left, %v", len(events), err)
	}
	// All that is left in the history can be brought back.
	for _, e := range events {
		files, err := r.Load(e.After)
		if err != nil {
			t.Fatal(err)
		}
		if f, err := r.OpenContent(files["f"].Hash, "f"); err != nil {
			t.Errorf("%s: %v", e.ID, err)
		} else {
			f.Close()
		}
	}
	if r.Store.Has(object.Sum(object.Blob, []byte("version 5"))) {
		t.Error("old contents are kept forever")
	}
	back, kept, failed, err := r.Revert(events[len(events)-1])
	if err != nil || len(back) != 1 || len(kept)+len(failed) != 0 || r.read("f") != "version 58" {
		t.Errorf("revert: %v %v %v %v, now %q", back, kept, failed, err, r.read("f"))
	}

	// A line that was cut off by a crash does not make the rest unreadable.
	f, _ := os.OpenFile(r.historyPath(), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(`{"id":"half`)
	f.Close()
	if again, err := r.History(); err != nil || len(again) != len(events) {
		t.Errorf("%d events, %v", len(again), err)
	}
	if err := r.Record(Event{ID: "after", Kind: "sync"}); err != nil {
		t.Fatal(err)
	}
	if again, err := r.History(); err != nil || again[len(again)-1].ID != "after" {
		t.Errorf("an event after a damaged line is lost: %v", err)
	}
}

func (r *Replica) contentFor(t *testing.T, text string) *object.Entry {
	if len(text) < 1000 {
		return r.entry(t, text)
	}
	h := object.Sum(object.Blob, []byte(text))
	if err := r.Store.PutLarge(h, strings.NewReader(text)); err != nil {
		t.Fatal(err)
	}
	return &object.Entry{Mode: object.File, Hash: h, Size: int64(len(text))}
}

func TestRefusesFolders(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SYNONYM_HOME", "")
	for _, dir := range []string{home, filepath.Dir(home), filepath.VolumeName(home) + string(filepath.Separator)} {
		if _, err := Create(dir); err == nil {
			t.Errorf("%s was accepted", dir)
		}
	}
	project := filepath.Join(home, "project")
	os.MkdirAll(filepath.Join(project, "sub"), 0o755)
	if _, err := Find(project); !errors.Is(err, ErrUnknown) {
		t.Errorf("got %v", err)
	}
	r, err := Create(project)
	if err != nil {
		t.Fatal(err)
	}
	if found, err := Find(filepath.Join(project, "sub")); err != nil || found.ID != r.ID {
		t.Errorf("not found from a subfolder: %v", err)
	}
	if _, err := Create(filepath.Join(home, ".synonym")); err == nil {
		t.Error("synonym's own folder was accepted")
	}
}

func TestLocks(t *testing.T) {
	r := open(t)
	other, err := Open(r.Root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := other.Lock(ctx); !errors.Is(err, ErrBusy) && !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("a locked folder was locked again: %v", err)
	}
	r.Unlock()
	if err := other.Lock(context.Background()); err != nil {
		t.Error(err)
	}
	other.Unlock()
}
