// Package scan reads a folder into a path map. Files whose size and timestamps
// match the index are not opened again.
package scan

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/store"
)

// DefaultMaxSize is the size above which a file is left out unless a
// .synignore rule includes it.
const DefaultMaxSize = 50 << 20

// TempPrefix starts the name of everything synonym creates temporarily inside a
// synced folder. Leftovers from a crash are removed by the next scan.
const TempPrefix = ".syn-tmp-"

// Reason says why a path was left out.
type Reason string

const (
	Large      Reason = "large"      // over the size limit
	Secret     Reason = "secret"     // looks like credentials
	Database   Reason = "database"   // a database file
	Cache      Reason = "cache"      // marked as a cache or virtual environment
	Special    Reason = "special"    // a socket, device, junction, ...
	Unreadable Reason = "unreadable" // could not be opened
	Busy       Reason = "busy"       // kept changing while it was read
	BadName    Reason = "name"       // not valid UTF-8
)

// Skipped is a path that exists but was left out. For a folder it covers
// everything inside.
type Skipped struct {
	Path   string `json:"path"`
	Dir    bool   `json:"dir,omitempty"`
	Reason Reason `json:"reason"`
	Size   int64  `json:"size,omitempty"`
}

// Options configures a scan.
type Options struct {
	Root     string
	Index    Index
	Store    *store.Store // receives the content of small files
	MaxSize  int64
	Progress func(files int, bytes int64) // called now and then with totals
	// Rules replace the ignore files of some folders. Both sides of a sync use
	// the same rules, even while the ignore files themselves still differ.
	Rules []ignore.DirRules
}

// Result is the state of a folder.
type Result struct {
	Files   object.Files
	Skipped []Skipped
	Rules   []ignore.DirRules
	Index   Index
}

type job struct {
	path string
	stat Stat
	perm os.FileMode
	incl bool // explicitly included
}

type scanner struct {
	Options
	given map[string]ignore.DirRules
	match *ignore.Matcher
	res   *Result
	jobs  []job
}

// Run scans a folder.
func Run(o Options) (*Result, error) {
	if o.MaxSize == 0 {
		o.MaxSize = DefaultMaxSize
	}
	if st, err := os.Stat(o.Root); err != nil {
		return nil, err
	} else if !st.IsDir() {
		return nil, errors.New(o.Root + " is not a folder")
	}
	s := &scanner{Options: o, given: map[string]ignore.DirRules{}, match: ignore.New(nil), res: &Result{Files: object.Files{}, Index: Index{}}}
	for _, r := range o.Rules {
		s.given[r.Dir] = r
	}
	if _, err := s.walk(""); err != nil {
		return nil, err
	}
	if err := s.read(); err != nil {
		return nil, err
	}
	return s.res, nil
}

func (s *scanner) abs(path string) string {
	return filepath.Join(s.Root, filepath.FromSlash(path))
}

func (s *scanner) skip(path string, dir bool, why Reason, size int64) {
	s.res.Skipped = append(s.res.Skipped, Skipped{strings.ToValidUTF8(path, "?"), dir, why, size})
}

// walk lists one folder and queues the files that need reading. It reports
// whether the folder holds anything at all: only a truly empty folder is synced
// as such. One that merely looks empty because its files are ignored is not, or
// it would keep coming back on the other side after being deleted there.
func (s *scanner) walk(dir string) (any bool, err error) {
	entries, err := os.ReadDir(s.abs(dir))
	if err != nil {
		if dir == "" {
			return false, err
		}
		s.skip(dir, true, Unreadable, 0)
		return true, nil
	}
	rules := ignore.DirRules{Dir: dir}
	for _, e := range entries {
		switch e.Name() {
		case ignore.GitFile, ignore.SynFile:
			text, err := os.ReadFile(s.abs(join(dir, e.Name())))
			if err != nil {
				return false, err // guessing here could sync files that must stay
			}
			if e.Name() == ignore.GitFile {
				rules.Git = string(text)
			} else {
				rules.Syn = string(text)
			}
		case "CACHEDIR.TAG", "pyvenv.cfg":
			if dir != "" && isCache(s.abs(join(dir, e.Name()))) {
				s.skip(dir, true, Cache, 0)
				return true, nil
			}
		}
	}
	if given, ok := s.given[dir]; ok {
		rules = given
	}
	if rules.Git != "" || rules.Syn != "" {
		s.match.Add(rules)
		s.res.Rules = append(s.res.Rules, rules)
	}
	for _, e := range entries {
		path := join(dir, e.Name())
		if strings.HasPrefix(e.Name(), TempPrefix) {
			os.RemoveAll(s.abs(path)) // left behind by an interrupted run
			continue
		}
		any = true
		if !utf8.ValidString(e.Name()) {
			s.skip(path, e.IsDir(), BadName, 0)
			continue
		}
		d := s.match.Check(path, e.IsDir())
		if d == ignore.Ignore {
			continue
		}
		if e.IsDir() {
			inside, err := s.walk(path)
			if err != nil {
				return false, err
			}
			if !inside {
				s.res.Files[path] = object.EmptyDir
			}
			continue
		}
		fi, err := e.Info()
		if errors.Is(err, os.ErrNotExist) {
			continue // deleted while we were looking
		}
		if err != nil {
			s.skip(path, false, Unreadable, 0)
			continue
		}
		switch {
		case d == ignore.Secret:
			s.skip(path, false, Secret, fi.Size())
		case d == ignore.Database:
			s.skip(path, false, Database, fi.Size())
		case fi.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(s.abs(path))
			if err != nil {
				s.skip(path, false, Unreadable, 0)
				continue
			}
			h, err := s.Store.Put(object.Blob, []byte(filepath.ToSlash(target)))
			if err != nil {
				return false, err
			}
			s.res.Files[path] = object.Entry{Mode: object.Link, Hash: h, Size: int64(len(target))}
			s.res.Index[path] = IndexEntry{Stat: StatOf(fi), Mode: object.Link, Hash: h}
		case !fi.Mode().IsRegular():
			s.skip(path, false, Special, 0)
		case fi.Size() > s.MaxSize && d != ignore.Include:
			s.skip(path, false, Large, fi.Size())
		default:
			s.jobs = append(s.jobs, job{path, StatOf(fi), fi.Mode().Perm(), d == ignore.Include})
		}
	}
	return any, nil
}

func join(dir, name string) string {
	if dir == "" {
		return name
	}
	return dir + "/" + name
}

// isCache checks the marker files that caches and Python environments carry.
func isCache(path string) bool {
	if filepath.Base(path) == "pyvenv.cfg" {
		return true
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 43)
	io.ReadFull(f, head)
	return string(head) == "Signature: 8a477f597d28d172789f06886806bc55"
}

// read hashes the queued files, several at a time.
func (s *scanner) read() error {
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		first error
		files int
		total int64
	)
	record := func(j job, e IndexEntry, why Reason) {
		mu.Lock()
		defer mu.Unlock()
		files++
		total += j.stat.Size
		if s.Progress != nil && files%64 == 0 {
			s.Progress(files, total)
		}
		switch e.Class {
		case ignore.Secret:
			why = Secret
		case ignore.Database:
			why = Database
		}
		if j.incl && (why == Secret || why == Database) {
			why = ""
		}
		if why != "" {
			s.skip(j.path, false, why, j.stat.Size)
		} else {
			s.res.Files[j.path] = object.Entry{Mode: e.Mode, Hash: e.Hash, Size: e.Size}
		}
		if why != Busy && why != Unreadable {
			s.res.Index[j.path] = e
		}
	}
	queue := make(chan job)
	for range max(1, min(runtime.NumCPU(), 8)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range queue {
				e, why, err := s.readOne(j)
				if err != nil {
					mu.Lock()
					first = errors.Join(first, err)
					mu.Unlock()
					continue
				}
				record(j, e, why)
			}
		}()
	}
	for _, j := range s.jobs {
		if old, ok := s.Index[j.path]; ok && old.Stat == j.stat && !old.Fresh && old.Mode != object.Link {
			if hasExecBit {
				old.Mode = modeOf(j.perm)
			}
			record(j, old, s.inUse(j, old.Class))
			continue
		}
		queue <- j
	}
	close(queue)
	wg.Wait()
	return first
}

// inUse reports a database that has changes waiting in its write-ahead log.
// Copying only the main file would give the other side a torn database.
func (s *scanner) inUse(j job, class ignore.Decision) Reason {
	if class == ignore.Database && j.incl {
		if st, err := os.Stat(s.abs(j.path) + "-wal"); err == nil && st.Size() > 0 {
			return Busy
		}
	}
	return ""
}

var hasExecBit = runtime.GOOS != "windows"

func modeOf(perm os.FileMode) object.Mode {
	if perm&0o100 != 0 {
		return object.Exec
	}
	return object.File
}

// readOne hashes a file and, if it is small, stores its content. The error is
// for the store only; trouble with the file itself comes back as a Reason.
func (s *scanner) readOne(j job) (IndexEntry, Reason, error) {
	for try := 0; try < 3; try++ {
		if try > 0 {
			time.Sleep(50 * time.Millisecond)
		}
		started := time.Now().UnixNano()
		f, err := os.Open(s.abs(j.path))
		if err != nil {
			return IndexEntry{}, Unreadable, nil
		}
		before, err1 := f.Stat()
		h, head, small, err2 := s.hash(f)
		after, err3 := f.Stat()
		f.Close()
		if errors.Join(err1, err2, err3) != nil {
			return IndexEntry{}, Unreadable, nil
		}
		st := StatOf(after)
		if StatOf(before) != st {
			continue // written to while we were reading
		}
		e := IndexEntry{Stat: st, Mode: modeOf(after.Mode()), Hash: h, Class: ignore.Sniff(head)}
		e.Fresh = started-max(st.MTime, st.CTime) < int64(2*time.Second)
		if !hasExecBit {
			e.Mode = object.File
			if old, ok := s.Index[j.path]; ok && old.Mode != object.Link {
				e.Mode = old.Mode
			} else if bytes.HasPrefix(head, []byte("#!")) {
				e.Mode = object.Exec
			}
		}
		if small != nil && (e.Class == ignore.Normal || j.incl) {
			if _, err := s.Store.Put(object.Blob, small); err != nil {
				return IndexEntry{}, "", err
			}
		}
		return e, s.inUse(j, e.Class), nil
	}
	return IndexEntry{}, Busy, nil
}

// hash reads a whole file. Content up to the small limit is also returned.
func (s *scanner) hash(f *os.File) (h object.Hash, head, small []byte, err error) {
	buf := make([]byte, store.SmallLimit+1)
	n, err := io.ReadFull(f, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		small = buf[:n]
		return object.Sum(object.Blob, small), small[:min(n, 200)], small, nil
	}
	if err != nil {
		return h, nil, nil, err
	}
	sum := object.NewHasher(object.Blob)
	sum.Write(buf[:n])
	head = bytes.Clone(buf[:200])
	if _, err := io.CopyBuffer(sum, struct{ io.Reader }{f}, buf); err != nil {
		return h, nil, nil, err
	}
	return object.Finish(sum), head, nil, nil
}
