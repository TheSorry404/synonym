package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		tasks.Supervise(os.Args[2])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "print-env" {
		tasks.PrintEnv(os.Stdout)
		return
	}
	disk.Relaxed = true
	home, err := os.MkdirTemp("", "synonym-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("SYNONYM_HOME", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}

// pair is two linked folders on this machine.
type pair struct {
	t    testing.TB
	a, b string
	here *replica.Replica
}

func newPair(t testing.TB) *pair {
	p := &pair{t: t, a: filepath.Join(t.TempDir(), "a"), b: filepath.Join(t.TempDir(), "b")}
	os.Mkdir(p.a, 0o755)
	os.Mkdir(p.b, 0o755)
	var err error
	if p.here, err = replica.Create(p.a); err != nil {
		t.Fatal(err)
	}
	return p
}

// flaky is a stream that dies after a number of bytes, or instead of sending a
// certain message.
type flaky struct {
	net.Conn
	mu   sync.Mutex
	left int
	on   string
}

func (f *flaky) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.on != "" && bytes.Contains(p, []byte(f.on)) {
		f.left = 0
	}
	if f.left < len(p) {
		n, _ := f.Conn.Write(p[:f.left])
		f.left = 0
		f.Conn.Close()
		return n, errors.New("cable pulled")
	}
	f.left -= len(p)
	return f.Conn.Write(p)
}

// The moments that matter most: the other side has made its changes but this
// side has not, and one side has recorded the new common state but not the other.
const (
	beforeApply  = `"method":"apply"`
	afterApply   = `"result":{"failed"`
	beforeCommit = `"method":"commit"`
)

// connect opens a session. A cut, if not negative, limits how many bytes a
// direction carries before the connection dies.
func (p *pair) connect(cutHere, cutThere int) (*Session, func(), error) {
	near, far := net.Pipe()
	const never = 1 << 60
	n, f := &flaky{Conn: near, left: never}, &flaky{Conn: far, left: never}
	if cutHere >= 0 {
		n.left = cutHere
	}
	if cutThere >= 0 {
		f.left = cutThere
	}
	return p.over(n, f)
}

func (p *pair) over(near, far net.Conn) (*Session, func(), error) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		Serve(context.Background(), far, ServeOptions{})
	}()
	s, err := Connect(context.Background(), near, p.here, p.b, false)
	wait := func() {
		if s != nil {
			s.Close()
		}
		near.Close()
		<-done
	}
	if err != nil {
		wait()
		return nil, nil, err
	}
	return s, wait, nil
}

func (p *pair) try(cutHere, cutThere int, choose func(string) merge.Choice) (*Report, error) {
	s, done, err := p.connect(cutHere, cutThere)
	if err != nil {
		return nil, err
	}
	return finish(s, done, choose)
}

// cutOn syncs over a connection that dies when either side sends a message.
func (p *pair) cutOn(message string) error {
	near, far := net.Pipe()
	s, done, err := p.over(&flaky{Conn: near, left: 1 << 60, on: message}, &flaky{Conn: far, left: 1 << 60, on: message})
	if err != nil {
		return err
	}
	_, err = finish(s, done, nil)
	return err
}

func finish(s *Session, done func(), choose func(string) merge.Choice) (*Report, error) {
	defer done()
	c, err := s.Compare(context.Background(), choose)
	if err != nil {
		return nil, err
	}
	return s.Sync(context.Background(), c, func(Deletion) bool { return true })
}

func (p *pair) sync() *Report {
	p.t.Helper()
	r, err := p.try(-1, -1, nil)
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

func write(t testing.TB, dir, name, text string) {
	t.Helper()
	path := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func remove(t testing.TB, dir, name string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(dir, filepath.FromSlash(name))); err != nil {
		t.Fatal(err)
	}
}

// contentsOf reads a folder directly, without any synonym code. Empty folders
// show up with a trailing slash.
func contentsOf(t testing.TB, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if entries, _ := os.ReadDir(path); len(entries) == 0 && rel != "." {
				out[rel+"/"] = ""
			}
			return nil
		}
		data, err := os.ReadFile(path)
		out[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func show(m map[string]string) string {
	var out []string
	for k, v := range m {
		if len(v) > 40 {
			v = fmt.Sprintf("%s...(%d)", v[:20], len(v))
		}
		out = append(out, fmt.Sprintf("%s=%q", k, v))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (p *pair) want(a, b map[string]string) {
	p.t.Helper()
	if got := contentsOf(p.t, p.a); !reflect.DeepEqual(got, a) {
		p.t.Errorf("here:\n got %s\nwant %s", show(got), show(a))
	}
	if got := contentsOf(p.t, p.b); !reflect.DeepEqual(got, b) {
		p.t.Errorf("there:\n got %s\nwant %s", show(got), show(b))
	}
}

func TestFirstSync(t *testing.T) {
	p := newPair(t)
	write(t, p.a, "index.html", "hi")
	write(t, p.a, "same.txt", "same")
	write(t, p.a, "differs.txt", "from a")
	write(t, p.b, "same.txt", "same")
	write(t, p.b, "differs.txt", "from b")
	write(t, p.b, "only/there.txt", "b")
	r := p.sync()
	if len(r.Conflicts) != 1 || r.Conflicts[0].Path != "differs.txt" {
		t.Errorf("conflicts: %+v", r.Conflicts)
	}
	both := map[string]string{"index.html": "hi", "same.txt": "same", "only/there.txt": "b"}
	a, b := map[string]string{"differs.txt": "from a"}, map[string]string{"differs.txt": "from b"}
	for k, v := range both {
		a[k], b[k] = v, v
	}
	p.want(a, b)

	if r, err := p.try(-1, -1, func(string) merge.Choice { return merge.Ours }); err != nil || len(r.Conflicts) != 0 || len(r.Sent) != 1 {
		t.Errorf("choosing ours: %+v, %v", r, err)
	}
	b["differs.txt"] = "from a"
	p.want(a, b)
	if r := p.sync(); len(r.Sent)+len(r.Received)+len(r.Conflicts) != 0 {
		t.Errorf("a second sync had something to do: %+v", r)
	}
}

func TestEverydayChanges(t *testing.T) {
	p := newPair(t)
	const text = "one\ntwo\nthree\nfour\nfive\n"
	big := strings.Repeat("0123456789abcdef", 40_000) // above the small limit
	write(t, p.a, "a.txt", text)
	write(t, p.a, "dir/x", "x")
	write(t, p.a, "dir/y", "y")
	write(t, p.a, "big.bin", big)
	write(t, p.a, "becomes-folder", "f")
	p.sync()
	p.want(contentsOf(t, p.a), contentsOf(t, p.a))

	write(t, p.a, "a.txt", strings.Replace(text, "one", "ONE", 1))
	write(t, p.b, "a.txt", strings.Replace(text, "five", "FIVE", 1))
	remove(t, p.a, "dir")
	write(t, p.b, "new/deep/file", "n")
	remove(t, p.b, "big.bin")
	write(t, p.b, "renamed.bin", big)
	remove(t, p.a, "becomes-folder")
	write(t, p.a, "becomes-folder/inside", "i")
	r := p.sync()
	if !reflect.DeepEqual(r.Combined, []string{"a.txt"}) || len(r.Conflicts) != 0 {
		t.Errorf("combined %v, conflicts %v", r.Combined, r.Conflicts)
	}
	want := map[string]string{"a.txt": "ONE\ntwo\nthree\nfour\nFIVE\n", "new/deep/file": "n", "renamed.bin": big, "becomes-folder/inside": "i"}
	p.want(want, want)
}

func TestLeavesOthersAlone(t *testing.T) {
	p := newPair(t)
	write(t, p.a, "app.js", "1")
	write(t, p.a, ".env", "DB=dev")
	write(t, p.a, "node_modules/x/index.js", "windows build")
	write(t, p.b, ".env", "DB=production")
	write(t, p.b, "node_modules/x/index.js", "linux build")
	write(t, p.b, "data/app.db", "SQLite format 3\x00live")
	write(t, p.b, "data/notes", "SQLite format 3\x00no telling name")
	p.sync()
	p.want(map[string]string{"app.js": "1", ".env": "DB=dev", "node_modules/x/index.js": "windows build"},
		map[string]string{"app.js": "1", ".env": "DB=production", "node_modules/x/index.js": "linux build", "data/app.db": "SQLite format 3\x00live", "data/notes": "SQLite format 3\x00no telling name"})

	// Deleting a folder leaves what is not synced, and the folder does not
	// come back as an empty one.
	write(t, p.a, "src/a.py", "a")
	p.sync()
	write(t, p.b, "src/__pycache__/a.pyc", "cache")
	remove(t, p.a, "src")
	p.sync()
	if r := p.sync(); len(r.Sent)+len(r.Received) != 0 {
		t.Errorf("not settled: %+v %+v", r.Sent, r.Received)
	}
	if _, err := os.Stat(filepath.Join(p.a, "src")); err == nil {
		t.Error("the deleted folder came back")
	}
	if got := contentsOf(t, p.b)["src/__pycache__/a.pyc"]; got != "cache" {
		t.Error("an ignored file was deleted")
	}

	// A new rule does not delete anything, not even if the file is then
	// deleted on one side.
	write(t, p.a, "report.log", "r")
	p.sync()
	write(t, p.a, ".gitignore", "*.log\n")
	remove(t, p.a, "report.log")
	p.sync()
	p.sync()
	if contentsOf(t, p.b)["report.log"] != "r" {
		t.Error("ignoring a file deleted it on the other side")
	}
}

// TestNewRulesApplyAtOnce checks that a change to an ignore file takes effect on
// both sides in the same sync that brings it over.
func TestNewRulesApplyAtOnce(t *testing.T) {
	p := newPair(t)
	write(t, p.a, "keep", "k")
	write(t, p.a, ".env", "SECRET=1")
	write(t, p.b, "a.log", "there")
	write(t, p.b, ".gitignore", "*.log\n")
	p.sync()
	write(t, p.a, ".synignore", "!/.env\n!*.log\n")
	p.sync()
	want := map[string]string{"keep": "k", ".env": "SECRET=1", "a.log": "there", ".gitignore": "*.log\n", ".synignore": "!/.env\n!*.log\n"}
	p.want(want, want)
	write(t, p.b, ".synignore", "/keep\n")
	remove(t, p.a, "keep")
	p.sync()
	if contentsOf(t, p.b)["keep"] != "k" {
		t.Error("a file was deleted although a rule from that side now excludes it")
	}
}

// TestInterruptedMerge cuts a line-by-line merge off halfway. Finishing it later
// has to give the same text, also when lines repeat and the merge could be read
// in more than one way.
func TestInterruptedMerge(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	text := func(n int) string {
		var b strings.Builder
		for range n {
			fmt.Fprintf(&b, "line %d\n", rng.Intn(3))
		}
		return b.String()
	}
	tested := 0
	for tested < 6 {
		base, ours, theirs := text(8), text(8), text(8)
		merged, ok := merge.Text([]byte(base), []byte(ours), []byte(theirs))
		if !ok || base == ours || base == theirs || ours == theirs {
			continue
		}
		again, ok := merge.Text([]byte(base), []byte(ours), merged)
		if ok && bytes.Equal(again, merged) {
			continue // not ambiguous
		}
		tested++
		for _, moment := range []string{beforeApply, afterApply, beforeCommit} {
			p := newPair(t)
			write(t, p.a, "f", base)
			p.sync()
			write(t, p.a, "f", ours)
			write(t, p.b, "f", theirs)
			if err := p.cutOn(moment); err == nil {
				t.Fatal("the connection was not cut")
			}
			r := p.sync()
			want := map[string]string{"f": string(merged)}
			p.want(want, want)
			if len(r.Conflicts) != 0 || t.Failed() {
				t.Fatalf("cut at %s: base %q ours %q theirs %q", moment, base, ours, theirs)
			}
		}
	}
}

// TestFileBecameFolder replaces a file with a folder on one side and with an empty
// folder on the other.
func TestFileBecameFolder(t *testing.T) {
	for _, swap := range []bool{false, true} {
		p := newPair(t)
		full, empty := p.a, p.b
		if swap {
			full, empty = p.b, p.a
		}
		write(t, p.a, "e", "a file")
		p.sync()
		remove(t, full, "e")
		write(t, full, "e/f", "inside")
		remove(t, empty, "e")
		if err := os.Mkdir(filepath.Join(empty, "e"), 0o755); err != nil {
			t.Fatal(err)
		}
		if r := p.sync(); len(r.Sent)+len(r.Received) != 1 || len(r.Conflicts) != 0 {
			t.Errorf("sent %v, received %v, conflicts %v", r.Sent, r.Received, r.Conflicts)
		}
		both := map[string]string{"e/f": "inside"}
		p.want(both, both)
		if r := p.sync(); len(r.Sent)+len(r.Received) != 0 {
			t.Errorf("the second sync still did something: sent %v, received %v", r.Sent, r.Received)
		}
	}
}

func TestLargeDeletionNeedsConsent(t *testing.T) {
	p := newPair(t)
	for i := range 10 {
		write(t, p.a, fmt.Sprintf("f%d", i), fmt.Sprint(i))
	}
	p.sync()
	for i := range 6 {
		remove(t, p.a, fmt.Sprintf("f%d", i))
	}
	s, done, err := p.connect(-1, -1)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Compare(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var asked Deletion
	_, err = s.Sync(context.Background(), c, func(d Deletion) bool { asked = d; return false })
	done()
	if !errors.Is(err, ErrDeclined) || asked != (Deletion{true, 6, 10}) || len(contentsOf(t, p.b)) != 10 {
		t.Errorf("err %v, asked %+v, %d files left", err, asked, len(contentsOf(t, p.b)))
	}
	p.sync()
	if len(contentsOf(t, p.b)) != 4 {
		t.Error("the confirmed deletion did not happen")
	}

	// Moving everything into a folder is not a deletion.
	for i := 6; i < 10; i++ {
		remove(t, p.a, fmt.Sprintf("f%d", i))
		write(t, p.a, fmt.Sprintf("moved/f%d", i), fmt.Sprint(i))
	}
	s, done, err = p.connect(-1, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if c, err = s.Compare(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sync(context.Background(), c, nil); err != nil {
		t.Errorf("a move was taken for a deletion: %v", err)
	}
}

func TestUndo(t *testing.T) {
	p := newPair(t)
	big := strings.Repeat("large file ", 50_000)
	write(t, p.a, "site.html", "v1")
	write(t, p.a, "big.bin", big)
	write(t, p.b, "server.txt", "s1")
	p.sync()

	write(t, p.a, "site.html", "v2 broken")
	remove(t, p.a, "big.bin")
	write(t, p.a, "new.html", "n")
	write(t, p.b, "server.txt", "s2")
	p.sync()
	write(t, p.b, "new.html", "edited since")

	undo := func() *UndoReport {
		t.Helper()
		events, err := p.here.History()
		if err != nil {
			t.Fatal(err)
		}
		e, ok := LastUndoable(events)
		if !ok {
			t.Fatal("nothing to undo")
		}
		s, done, err := p.connect(-1, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer done()
		r, err := s.Undo(context.Background(), e, false)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := undo()
	if !reflect.DeepEqual(r.There, []string{"big.bin", "site.html"}) || !reflect.DeepEqual(r.KeptThere, []string{"new.html"}) || !reflect.DeepEqual(r.Here, []string{"server.txt"}) {
		t.Errorf("undo: %+v", r)
	}
	p.want(map[string]string{"site.html": "v2 broken", "new.html": "n", "server.txt": "s1"},
		map[string]string{"site.html": "v1", "big.bin": big, "server.txt": "s2", "new.html": "edited since"})

	// Syncing again does the same thing again, plus the newer edit.
	p.sync()
	after := map[string]string{"site.html": "v2 broken", "new.html": "edited since", "server.txt": "s2"}
	p.want(after, after)

	undo() // that sync
	undo() // and the very first one, which filled both folders
	if got := contentsOf(t, p.b); got["server.txt"] == "" {
		t.Errorf("undo deleted a file that was there before linking: %s", show(got))
	}
}

func TestRunsTasks(t *testing.T) {
	p := newPair(t)
	write(t, p.a, "syn.yml", "run: echo built > out.txt\n")
	write(t, p.a, "main.c", "int main(){}")
	s, done, err := p.connect(-1, -1)
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	c, err := s.Compare(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Sync(context.Background(), c, nil)
	if err != nil || !r.HasTasks {
		t.Fatalf("%+v, %v", r, err)
	}
	var kinds []string
	run, err := s.Run(r.ChangedThere(), nil, false, false, func(e tasks.Event) { kinds = append(kinds, e.Kind) })
	if err != nil || len(run.Results) != 1 || run.Results[0].Status != "ok" || !reflect.DeepEqual(run.Made, []string{"out.txt"}) {
		t.Errorf("%+v, %v", run, err)
	}
	if !reflect.DeepEqual(kinds, []string{"step", "ok"}) {
		t.Errorf("events: %v", kinds)
	}
	// The connection is still good for the next request.
	if l, err := s.Tasks(); err != nil || len(l) != 1 {
		t.Errorf("tasks: %+v, %v", l, err)
	}
}

func TestExtra(t *testing.T) {
	before := object.Files{"src/a": {}, "README": {}}
	got := Extra([]string{"bin/app", "bin/lib/x", "src/a.o", "src/gen/b", "app.log"}, before)
	if want := []string{"bin/", "src/a.o", "src/gen/", "app.log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no executable bit")
	}
	p := newPair(t)
	write(t, p.a, "run.sh", "#!/bin/sh\n")
	os.Chmod(filepath.Join(p.a, "run.sh"), 0o755)
	write(t, p.a, "secretive", "x")
	p.sync()
	mode := func(name string) os.FileMode {
		st, err := os.Stat(filepath.Join(p.b, name))
		if err != nil {
			t.Fatal(err)
		}
		return st.Mode().Perm()
	}
	if mode("run.sh")&0o100 == 0 || mode("secretive")&0o111 != 0 {
		t.Errorf("modes %v %v", mode("run.sh"), mode("secretive"))
	}
	// Replacing a file keeps the permissions it has on that side.
	os.Chmod(filepath.Join(p.b, "secretive"), 0o600)
	p.sync()
	write(t, p.a, "secretive", "y")
	os.Chmod(filepath.Join(p.a, "run.sh"), 0o644)
	p.sync()
	if mode("secretive") != 0o600 || mode("run.sh")&0o111 != 0 {
		t.Errorf("modes %v %v", mode("secretive"), mode("run.sh"))
	}
	if err := os.Symlink("run.sh", filepath.Join(p.a, "link")); err != nil {
		t.Fatal(err)
	}
	p.sync()
	if got, _ := os.Readlink(filepath.Join(p.b, "link")); got != "run.sh" {
		t.Errorf("link points to %q", got)
	}
}

// TestNoEscape makes sure nothing is written through a link that leads outside.
func TestNoEscape(t *testing.T) {
	p := newPair(t)
	outside := t.TempDir()
	write(t, p.a, "sub/file", "x")
	if err := os.Symlink(outside, filepath.Join(p.b, "sub")); err != nil {
		t.Skip("cannot create links here:", err)
	}
	p.sync()
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("wrote %v outside the folder", entries)
	}
}

// TestRandom runs random edits, interruptions and undos against rules that must
// always hold.
func TestRandom(t *testing.T) {
	seeds, rounds := 24, 14
	if testing.Short() {
		seeds = 6
	}
	first := time.Now().UnixNano()
	if s := os.Getenv("SYN_SEED"); s != "" {
		fmt.Sscan(s, &first)
		seeds = 1
	}
	slots := make(chan struct{}, max(2, runtime.NumCPU()/2))
	for i := range seeds {
		seed := first + int64(i)
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			(&model{pair: newPair(t), rng: rand.New(rand.NewSource(seed))}).run(rounds)
		})
	}
}

type model struct {
	*pair
	rng  *rand.Rand
	id   int
	cuts int
}

var modelNames = []string{"a", "b", "c.txt", "d.txt", "dir/a", "dir/b", "dir/sub/c", "e/f/g", "e/f", "e", ".env", "x.log", "node_modules/m", "logs"}

func (m *model) text(old string) string {
	m.id++
	switch m.rng.Intn(6) {
	case 0: // a large file
		return strings.Repeat(fmt.Sprintf("%d,", m.id), 100_000)
	case 1, 2, 3: // edit one line, repeated lines included
		lines := strings.SplitAfter(old, "\n")
		if len(lines) > 3 && len(old) < 10_000 {
			lines[m.rng.Intn(len(lines)-1)] = fmt.Sprintf("line %d\n", m.rng.Intn(5))
			return strings.Join(lines, "")
		}
	}
	var b strings.Builder
	for range 3 + m.rng.Intn(8) {
		fmt.Fprintf(&b, "line %d\n", m.rng.Intn(5))
	}
	return b.String()
}

func (m *model) mutate(dir string) {
	for range m.rng.Intn(4) {
		name := modelNames[m.rng.Intn(len(modelNames))]
		path := filepath.Join(dir, filepath.FromSlash(name))
		switch m.rng.Intn(5) {
		case 0:
			os.RemoveAll(path) // fails if a parent is a file, which is fine
		case 1:
			if name == "logs" {
				remove(m.t, dir, name)
				os.Mkdir(path, 0o755)
			}
		default:
			old, _ := os.ReadFile(path)
			// Make room: a parent may be a file, or the name a folder.
			for d := filepath.Dir(path); len(d) > len(dir); d = filepath.Dir(d) {
				if st, err := os.Stat(d); err == nil && !st.IsDir() {
					os.Remove(d)
				}
			}
			os.RemoveAll(path)
			write(m.t, dir, name, m.text(string(old)))
		}
	}
	if m.rng.Intn(12) == 0 {
		write(m.t, dir, ".gitignore", []string{"*.log\n", "# nothing\n"}[m.rng.Intn(2)])
	}
}

func unsynced(name string) bool {
	return name == ".env" || strings.HasPrefix(name, "node_modules/")
}

// recoverable reports whether a content is on either side or in either store.
func (m *model) recoverable(text string, now ...map[string]string) bool {
	for _, files := range now {
		for _, v := range files {
			if v == text {
				return true
			}
		}
	}
	h := object.Sum(object.Blob, []byte(text))
	for _, dir := range []string{m.a, m.b} {
		r, err := replica.Open(dir)
		if err != nil {
			continue
		}
		if err := r.Lock(context.Background()); err != nil {
			m.t.Fatal(err)
		}
		ok := false
		if f, err := r.Store.Open(h); err == nil {
			data, _ := io.ReadAll(f)
			f.Close()
			ok = string(data) == text
		}
		r.Unlock()
		if ok {
			return true
		}
	}
	return false
}

func (m *model) run(rounds int) {
	t := m.t
	for round := range rounds {
		m.mutate(m.a)
		m.mutate(m.b)
		if m.rng.Intn(5) == 0 {
			// The same new content on both sides, not a conflict.
			text := m.text("")
			for _, d := range []string{m.a, m.b} {
				if st, err := os.Stat(filepath.Join(d, "c.txt")); err != nil || !st.IsDir() {
					write(t, d, "c.txt", text)
				}
			}
		}
		a0, b0 := contentsOf(t, m.a), contentsOf(t, m.b)
		check := func(when string) (a, b map[string]string) {
			t.Helper()
			a, b = contentsOf(t, m.a), contentsOf(t, m.b)
			for i, side := range []struct{ before, after map[string]string }{{a0, a}, {b0, b}} {
				for name, text := range side.before {
					if strings.HasSuffix(name, "/") {
						continue
					}
					if unsynced(name) {
						if side.after[name] != text {
							t.Fatalf("round %d, %s: side %d: %s must not be touched", round, when, i, name)
						}
					} else if side.after[name] != text && !m.recoverable(text, a, b) {
						t.Fatalf("round %d, %s: side %d: the old content of %s is gone", round, when, i, name)
					}
				}
				for name := range side.after {
					if strings.Contains(name, ".syn-tmp-") && when == "after a full sync" {
						t.Fatalf("round %d: leftover %s", round, name)
					}
				}
			}
			return a, b
		}

		// Pull the cable at a random moment, sometimes twice.
		for range m.rng.Intn(3) {
			var err error
			switch m.rng.Intn(3) {
			case 0:
				_, err = m.try(m.rng.Intn(6000), -1, nil)
			case 1:
				_, err = m.try(-1, m.rng.Intn(6000), nil)
			default:
				err = m.cutOn([]string{beforeApply, afterApply, beforeCommit}[m.rng.Intn(3)])
			}
			if err != nil {
				m.cuts++
			}
			check("after an interruption")
		}

		r, err := m.try(-1, -1, nil)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		a, b := check("after a full sync")
		if len(r.FailedHere)+len(r.FailedThere) > 0 {
			t.Fatalf("round %d: failures %+v %+v", round, r.FailedHere, r.FailedThere)
		}

		// Apart from conflicts and what is ignored, both sides are now equal.
		conflict := func(name string) bool {
			for _, c := range r.Conflicts {
				if name == c.Path || strings.HasPrefix(name, c.Path+"/") {
					return true
				}
			}
			return false
		}
		ignoresLogs := strings.Contains(a[".gitignore"]+b[".gitignore"], "*.log")
		for _, x := range []struct{ this, other map[string]string }{{a, b}, {b, a}} {
			for name, text := range x.this {
				if unsynced(name) || conflict(strings.TrimSuffix(name, "/")) || ignoresLogs && name == "x.log" {
					continue
				}
				if got, ok := x.other[name]; !ok || got != text {
					// A folder can hold ignored files on one side only.
					if strings.HasSuffix(name, "/") {
						if st, err := os.Stat(filepath.Join(m.a, name)); err == nil && st.IsDir() {
							if st, err := os.Stat(filepath.Join(m.b, name)); err == nil && st.IsDir() {
								continue
							}
						}
					}
					t.Fatalf("round %d: sides differ at %s: %q and %q (%v)\nhere:  %s\nthere: %s", round, name, text, got, ok, show(a), show(b))
				}
			}
		}
		// Every conflict is real: both sides changed it and still differ.
		for _, c := range r.Conflicts {
			if !c.Folder && a[c.Path] == b[c.Path] {
				t.Fatalf("round %d: %s is reported as a conflict but is the same on both sides", round, c.Path)
			}
			if !c.Folder && (a[c.Path] != a0[c.Path] && b[c.Path] != b0[c.Path]) {
				t.Fatalf("round %d: a conflict changed %s", round, c.Path)
			}
		}

		// Nothing is left to do.
		if again := m.sync(); len(again.Sent)+len(again.Received) != 0 {
			t.Fatalf("round %d: not settled: %+v %+v", round, again.Sent, again.Received)
		}

		// Undo gives back exactly what was there before the sync, provided the
		// sync was not preceded by a partial one.
		if len(r.Sent)+len(r.Received) > 0 && m.rng.Intn(4) == 0 {
			events, err := m.here.History()
			if err != nil {
				t.Fatal(err)
			}
			e, _ := LastUndoable(events)
			if e.ID != r.ID {
				t.Fatalf("round %d: the last undoable event is %s, not %s", round, e.ID, r.ID)
			}
			s, done, err := m.connect(-1, -1)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Undo(context.Background(), e, false); err != nil {
				t.Fatalf("round %d: undo: %v", round, err)
			}
			done()
			redo := m.sync()
			if len(redo.Sent) != len(r.Sent) || len(redo.Received) != len(r.Received) {
				t.Fatalf("round %d: redo after undo did %d and %d changes, the first time it was %d and %d",
					round, len(redo.Sent), len(redo.Received), len(r.Sent), len(r.Received))
			}
			if a2, b2 := contentsOf(t, m.a), contentsOf(t, m.b); !reflect.DeepEqual(a2, a) || !reflect.DeepEqual(b2, b) {
				t.Fatalf("round %d: undo and redo do not cancel out\nhere:  %s\n  now  %s\nthere: %s\n  now  %s", round, show(a), show(a2), show(b), show(b2))
			}
		}
	}
	t.Logf("%d interrupted syncs", m.cuts)
}
