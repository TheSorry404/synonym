package scan

import (
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/store"
)

type folder struct {
	t    *testing.T
	root string
	st   *store.Store
	ix   Index
}

func newFolder(t *testing.T) *folder {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &folder{t: t, root: t.TempDir(), st: st}
}

func (f *folder) write(name, text string) {
	f.t.Helper()
	path := filepath.Join(f.root, filepath.FromSlash(name))
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *folder) scan(o Options) *Result {
	f.t.Helper()
	o.Root, o.Index, o.Store = f.root, f.ix, f.st
	r, err := Run(o)
	if err != nil {
		f.t.Fatal(err)
	}
	f.ix = r.Index
	return r
}

func TestScan(t *testing.T) {
	f := newFolder(t)
	f.write("a.txt", "a")
	f.write("dir/b.txt", "b")
	f.write(".gitignore", "*.log\n/build/\n")
	f.write("x.log", "")
	f.write("build/out", "")
	f.write("onlyignored/y.log", "")
	f.write("node_modules/m/index.js", "")
	f.write(".git/config", "")
	f.write(".env", "SECRET=1")
	f.write("app.db", "")
	f.write("data/no-telling-name", "SQLite format 3\x00...")
	f.write("deploy_key", "-----BEGIN OPENSSH PRIVATE KEY-----\n")
	f.write("cache/CACHEDIR.TAG", "Signature: 8a477f597d28d172789f06886806bc55\n")
	f.write("cache/huge", "")
	f.write("env/pyvenv.cfg", "")
	f.write("env/lib", "")
	f.write("large.bin", strings.Repeat("x", 2000))
	f.write("dir/.syn-tmp-123/0", "left behind")
	os.MkdirAll(filepath.Join(f.root, "empty/inner"), 0o755)

	r := f.scan(Options{MaxSize: 1000})
	want := []string{".gitignore", "a.txt", "dir/b.txt", "empty/inner"}
	if got := r.Files.Paths(); !reflect.DeepEqual(got, want) {
		t.Errorf("files:\n got %v\nwant %v", got, want)
	}
	if r.Files["empty/inner"] != object.EmptyDir {
		t.Error("an empty folder is not recorded as one")
	}
	got := map[string]Reason{}
	for _, s := range r.Skipped {
		got[s.Path] = s.Reason
	}
	skipped := map[string]Reason{".env": Secret, "app.db": Database, "data/no-telling-name": Database, "deploy_key": Secret, "cache": Cache, "env": Cache, "large.bin": Large}
	if !reflect.DeepEqual(got, skipped) {
		t.Errorf("skipped:\n got %v\nwant %v", got, skipped)
	}
	if _, err := os.Stat(filepath.Join(f.root, "dir/.syn-tmp-123")); err == nil {
		t.Error("leftovers of an interrupted sync were not removed")
	}
	if data, err := f.st.Get(object.Sum(object.Blob, []byte("b"))); err != nil || string(data) != "b" {
		t.Errorf("small contents are not in the store: %v", err)
	}
	if f.st.Has(object.Sum(object.Blob, []byte("SECRET=1"))) || f.st.Has(r.Index["deploy_key"].Hash) {
		t.Error("a secret was copied into the store")
	}

	f.write(".synignore", "!large.bin\n!.env\n")
	r = f.scan(Options{MaxSize: 1000})
	if r.Files.Get("large.bin") == nil || r.Files.Get(".env") == nil {
		t.Error(".synignore does not include files")
	}

	// Rules given by the caller replace the files in the folder.
	r = f.scan(Options{Rules: []ignore.DirRules{{Dir: "", Syn: "/a.txt\n"}}})
	if r.Files.Get("a.txt") != nil || r.Files.Get("x.log") == nil {
		t.Errorf("given rules were not used: %v", r.Files.Paths())
	}
}

// TestIndex checks that unchanged files are not read again and that a change is
// never missed, even one that keeps the size and comes right after a scan.
func TestIndex(t *testing.T) {
	f := newFolder(t)
	f.write("a", "one")
	first := f.scan(Options{}).Files["a"]
	f.write("a", "two")
	if f.scan(Options{}).Files["a"] == first {
		t.Error("a quick change of the same size was missed")
	}

	old := time.Now().Add(-time.Hour)
	path := filepath.Join(f.root, "a")
	os.Chtimes(path, old, old)
	f.scan(Options{})
	if runtime.GOOS == "windows" {
		// There is no change time here, so this file now counts as settled.
		f.scan(Options{})
	}
	e := f.ix["a"]
	e.Fresh, e.Hash = false, object.Hash{1}
	f.ix["a"] = e
	if got := f.scan(Options{}).Files["a"].Hash; got != (object.Hash{1}) {
		t.Error("an unchanged file was read again")
	}
	later := old.Add(time.Second)
	os.Chtimes(path, later, later)
	if got := f.scan(Options{}).Files["a"].Hash; got == (object.Hash{1}) {
		t.Error("a file with a new timestamp was not read")
	}

	// The index survives a round trip, and a damaged one is ignored.
	file := filepath.Join(t.TempDir(), "index")
	if err := f.ix.Save(file); err != nil {
		t.Fatal(err)
	}
	if got := LoadIndex(file); !reflect.DeepEqual(got, f.ix) {
		t.Errorf("got %v, want %v", got, f.ix)
	}
	data, _ := os.ReadFile(file)
	os.WriteFile(file, data[:len(data)/2], 0o600)
	if got := LoadIndex(file); len(got) != 0 {
		t.Errorf("a damaged index was used: %v", got)
	}
}

func TestUnixSpecials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links and permissions work differently")
	}
	f := newFolder(t)
	f.write("tool", "#!/bin/sh\n")
	os.Chmod(filepath.Join(f.root, "tool"), 0o755)
	os.Symlink("tool", filepath.Join(f.root, "link"))
	os.Symlink("/nowhere", filepath.Join(f.root, "broken"))
	os.Symlink(t.TempDir(), filepath.Join(f.root, "outside"))
	r := f.scan(Options{})
	if r.Files["tool"].Mode != object.Exec {
		t.Error("the executable bit was not seen")
	}
	for _, l := range []string{"link", "broken", "outside"} {
		if r.Files[l].Mode != object.Link {
			t.Errorf("%s: %+v", l, r.Files[l])
		}
	}
	if len(r.Files) != 4 {
		t.Errorf("followed a link: %v", r.Files.Paths())
	}
	os.Chmod(filepath.Join(f.root, "tool"), 0o644)
	if f.scan(Options{}).Files["tool"].Mode != object.File {
		t.Error("a change of the executable bit was missed")
	}
	if os.Getuid() != 0 {
		f.write("locked/x", "x")
		os.Chmod(filepath.Join(f.root, "locked"), 0)
		defer os.Chmod(filepath.Join(f.root, "locked"), 0o755)
		f.write("private", "x")
		os.Chmod(filepath.Join(f.root, "private"), 0)
		r := f.scan(Options{})
		n := 0
		for _, s := range r.Skipped {
			if s.Reason == Unreadable {
				n++
			}
		}
		if n != 2 {
			t.Errorf("skipped: %+v", r.Skipped)
		}
	}
}
