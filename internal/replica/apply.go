package replica

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/scan"
	"github.com/TheSorry404/synonym/internal/store"
)

// Failure is a change that could not be made. Quiet ones need no attention.
type Failure struct {
	Path  string `json:"path"`
	Why   string `json:"why"`
	Quiet bool   `json:"quiet,omitempty"`
}

// IncomingPath is where a large content waits between arriving and being put in
// place. A file with this name is complete and verified.
func (r *Replica) IncomingPath(h object.Hash) string {
	return filepath.Join(r.Dir, "incoming", h.String())
}

// HasContent reports whether Apply could write a file with this content.
func (r *Replica) HasContent(h object.Hash) bool {
	if r.Store.Has(h) {
		return true
	}
	if _, err := os.Stat(r.IncomingPath(h)); err == nil {
		return true
	}
	return r.pathOf(h) != ""
}

// pathOf finds a file in the folder that has the content. The first call after a
// scan builds a lookup table; later changes to the folder may make an answer
// stale, which readers notice because they check the hash.
func (r *Replica) pathOf(h object.Hash) string {
	r.contents.Do(func() {
		r.byHash = make(map[object.Hash]string, len(r.Files))
		for p, e := range r.Files {
			if e.IsFile() {
				r.byHash[e.Hash] = p
			}
		}
	})
	return r.byHash[h]
}

// Packed returns a small object in compressed form.
func (r *Replica) Packed(h object.Hash) (object.Kind, []byte, error) { return r.Store.Packed(h) }

// PutPacked stores a small object that arrived.
func (r *Replica) PutPacked(h object.Hash, k object.Kind, packed []byte) error {
	return r.Store.PutPacked(h, k, packed)
}

// OpenContent finds a content in the store, among arrived files, or in the
// folder itself, trying the hinted path first. The reader checks the hash.
func (r *Replica) OpenContent(h object.Hash, hint string) (io.ReadCloser, error) {
	f, err := r.Store.Open(h)
	if !errors.Is(err, store.ErrMissing) {
		return f, err
	}
	if f, err := os.Open(r.IncomingPath(h)); err == nil {
		return f, nil
	}
	p := hint
	if e, ok := r.Files[p]; !ok || e.Hash != h {
		p = r.pathOf(h)
	}
	if p == "" {
		return nil, store.ErrMissing
	}
	return os.Open(filepath.Join(r.Root, filepath.FromSlash(p)))
}

// applier carries the state of one Apply call.
type applier struct {
	*Replica
	root   *os.Root
	tmp    string
	failed map[string]Failure
	real   map[string]bool // folders known to be real folders, not links
	each   bool            // flush files one by one instead of all at once
	mu     sync.Mutex
}

func (a *applier) fail(p, why string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, ok := a.failed[p]; !ok {
		a.failed[p] = Failure{Path: p, Why: why}
	}
}

func (a *applier) didFail(p string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.failed[p]
	return ok
}

// Apply makes changes to the folder and updates Files and the index.
//
// A file is replaced or deleted only if it is still what the last scan saw and
// its content is safely in the store. All new content is written to a temporary
// folder first, so the files switch over in one quick burst of renames. Changes
// that cannot be made are returned and leave their path as it was.
func (r *Replica) Apply(changes []merge.Change) ([]Failure, error) {
	if len(changes) == 0 {
		return nil, nil
	}
	root, err := os.OpenRoot(r.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	r.pathOf(object.Hash{}) // build the table before several goroutines use it
	defer func() { r.contents = sync.Once{} }()
	a := &applier{Replica: r, root: root, tmp: scan.TempPrefix + RandomID(), failed: map[string]Failure{}, real: map[string]bool{"": true}}

	for _, c := range changes {
		if !object.ValidPath(c.Path) {
			a.fail(c.Path, "refused: not a safe path")
		} else if !object.Same(r.Files.Get(c.Path), c.Old) {
			a.fail(c.Path, "changed during the sync")
		} else if c.Old != nil && c.Old.IsFile() && (c.New == nil || c.New.Hash != c.Old.Hash) {
			if err := a.keep(c.Path, c.Old.Hash); err != nil {
				a.fail(c.Path, reason(err))
			}
		}
	}
	if err := r.Store.Flush(); err != nil {
		return nil, err
	}

	if err := root.Mkdir(a.tmp, 0o700); err != nil {
		return nil, err
	}
	defer root.RemoveAll(a.tmp)
	// New contents have to be on disk before they get their names, and the
	// names before anyone records that this sync happened. Otherwise a power
	// failure could leave an empty file that the next sync takes for an edit.
	a.each = !disk.FlushesAll || len(changes) <= fewFiles
	a.stageAll(changes)
	if !a.each {
		if err := a.flushAll(); err != nil {
			return nil, err
		}
	}

	if deletesFirst(changes, r.Fold) {
		a.deleteAll(changes)
		a.placeAll(changes)
	} else {
		a.placeAll(changes)
		a.deleteAll(changes)
	}

	if err := a.flushNames(changes); err != nil {
		return nil, err
	}

	if r.Tree, err = r.PutTree(r.Files); err != nil {
		return nil, err
	}
	if err := r.Store.Flush(); err != nil {
		return nil, err
	}
	out := make([]Failure, 0, len(a.failed))
	for _, f := range a.failed {
		out = append(out, f)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, r.Last.Index.Save(r.indexPath())
}

// fewFiles is how many files are flushed one by one where there is a choice.
// Flushing everything at once also writes out what other programs have waiting,
// so on a busy server it is only worth it for a lot of files.
const fewFiles = 200

func (a *applier) flushAll() error {
	dir, err := a.root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return disk.FlushAll(dir)
}

// flushNames makes renames and deletions safe. They are recorded in folders.
func (a *applier) flushNames(changes []merge.Change) error {
	if !a.each {
		return a.flushAll()
	}
	if runtime.GOOS == "windows" {
		return nil // folders cannot be flushed; the file system keeps the order
	}
	done := map[string]bool{}
	for _, c := range changes {
		// If the folder is gone as well, that was recorded in the one above.
		for d := path.Dir(c.Path); !done[d]; d = path.Dir(d) {
			done[d] = true
			st, err := a.root.Lstat(d)
			if err != nil || !st.IsDir() {
				continue
			}
			dir, err := a.root.Open(d)
			if err != nil {
				return err
			}
			err = disk.Sync(dir)
			dir.Close()
			if err != nil {
				return err
			}
			break
		}
	}
	return nil
}

func reason(err error) string {
	var pe *os.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &pe):
		err = pe.Err
	case errors.As(err, &le):
		err = le.Err
	}
	switch {
	case errors.Is(err, syscall.ENOSPC):
		return "the disk is full"
	case errors.Is(err, os.ErrPermission):
		return "no permission, or the file is in use"
	}
	return err.Error()
}

var errChanged = errors.New("changed during the sync")

// keep makes sure the content about to disappear can be brought back.
func (a *applier) keep(p string, h object.Hash) error {
	if a.Store.Has(h) {
		return nil
	}
	f, err := a.root.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := a.Store.PutLarge(h, f); err != nil {
		if a.unchanged(p, a.Files.Get(p)) != nil {
			return errChanged
		}
		return err
	}
	return nil
}

func (a *applier) staged(i int) string { return fmt.Sprintf("%s/%d", a.tmp, i) }

func needsContent(c merge.Change) bool {
	return c.New != nil && c.New.IsFile() && (c.Old == nil || !c.Old.IsFile() || c.Old.Hash != c.New.Hash)
}

// stageAll writes all new contents to the temporary folder.
func (a *applier) stageAll(changes []merge.Change) {
	uses := map[object.Hash]int{}
	for _, c := range changes {
		if needsContent(c) {
			uses[c.New.Hash]++
		}
	}
	queue := make(chan int)
	var wg sync.WaitGroup
	for range max(1, min(runtime.NumCPU(), 8)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range queue {
				c := changes[i]
				if err := a.stage(i, c, uses[c.New.Hash] == 1); err != nil {
					if errors.Is(err, store.ErrMissing) {
						a.fail(c.Path, "its content did not arrive")
					} else {
						a.fail(c.Path, reason(err))
					}
				}
			}
		}()
	}
	for i, c := range changes {
		if needsContent(c) && !a.didFail(c.Path) {
			queue <- i
		}
	}
	close(queue)
	wg.Wait()
}

func (a *applier) stage(i int, c merge.Change, only bool) error {
	perm := os.FileMode(0o666)
	if c.New.Mode == object.Exec {
		perm = 0o777
	}
	if only {
		// A large file that just arrived can simply be moved.
		err := os.Rename(a.IncomingPath(c.New.Hash), filepath.Join(a.Root, filepath.FromSlash(a.staged(i))))
		if err == nil {
			if err := a.flush(a.staged(i)); err != nil {
				return err
			}
			f, err := a.root.OpenFile(a.staged(i)+"p", os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
			if err != nil {
				return err
			}
			st, err := f.Stat() // has the permissions a new file gets here
			f.Close()
			if err != nil {
				return err
			}
			return a.root.Chmod(a.staged(i), st.Mode().Perm())
		}
	}
	src, err := a.OpenContent(c.New.Hash, "")
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := a.root.OpenFile(a.staged(i), os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	sum := object.NewHasher(object.Blob)
	_, err = io.Copy(io.MultiWriter(dst, sum), src)
	if err == nil && a.each {
		err = disk.Sync(dst)
	}
	if err := errors.Join(err, dst.Close()); err != nil {
		return err
	}
	if object.Finish(sum) != c.New.Hash {
		return errChanged
	}
	return nil
}

func (a *applier) flush(p string) error {
	if !a.each {
		return nil
	}
	f, err := a.root.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return disk.Sync(f)
}

// deletesFirst reports whether something new can only be created after something
// old is gone: a folder in place of a file, a file in place of a folder, or a
// name that differs only in letter case.
func deletesFirst(changes []merge.Change, fold bool) bool {
	key := func(p string) string {
		if fold {
			return strings.ToLower(p)
		}
		return p
	}
	gone := map[string]bool{}
	folders := map[string]string{} // folders that lose files, as they are spelled
	for _, c := range changes {
		if c.New != nil {
			continue
		}
		gone[key(c.Path)] = true
		for d := path.Dir(c.Path); d != "."; d = path.Dir(d) {
			folders[key(d)] = d
		}
	}
	if len(gone) == 0 {
		return false
	}
	for _, c := range changes {
		if c.New == nil {
			continue
		}
		if _, ok := folders[key(c.Path)]; gone[key(c.Path)] || ok && c.New.Mode != object.Dir {
			return true
		}
		for d := path.Dir(c.Path); d != "."; d = path.Dir(d) {
			if spelled, ok := folders[key(d)]; gone[key(d)] || ok && spelled != d {
				return true
			}
		}
	}
	return false
}

// unchanged checks that a path still holds what the last scan found.
func (a *applier) unchanged(p string, old *object.Entry) error {
	st, err := a.root.Lstat(p)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		if old == nil {
			return nil
		}
		return errChanged
	}
	if err != nil {
		return err
	}
	switch {
	case old == nil:
		return errors.New("something that is not synced is in the way")
	case old.Mode == object.Dir:
		if !st.IsDir() {
			return errChanged
		}
	case old.Mode == object.Link:
		if target, err := a.root.Readlink(p); err != nil || object.Sum(object.Blob, []byte(filepath.ToSlash(target))) != old.Hash {
			return errChanged
		}
	default:
		if !st.Mode().IsRegular() || scan.StatOf(st) != a.Last.Index[p].Stat {
			return errChanged
		}
	}
	return nil
}

// folder creates the folder at dir if needed and refuses to go through links,
// which could lead outside.
func (a *applier) folder(dir string) error {
	if dir == "." {
		dir = ""
	}
	if a.real[dir] {
		return nil
	}
	parent := path.Dir(dir)
	if err := a.folder(parent); err != nil {
		return err
	}
	st, err := a.root.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := a.root.Mkdir(dir, 0o777); err != nil {
			return err
		}
		like, _ := a.root.Stat(parent)
		inheritOwner(a.root, dir, like)
	} else if err != nil {
		return err
	} else if !st.IsDir() {
		return errors.New("a file that is not synced is in the way of the folder " + dir)
	}
	a.real[dir] = true
	return nil
}

func (a *applier) placeAll(changes []merge.Change) {
	for i, c := range changes {
		if c.New == nil || a.didFail(c.Path) {
			continue
		}
		if err := a.place(i, c); err != nil {
			a.fail(c.Path, reason(err))
			continue
		}
		a.Files[c.Path] = *c.New
		// A folder stops being an empty one when something is put in it.
		for d := path.Dir(c.Path); d != "."; d = path.Dir(d) {
			if a.Files[d] == object.EmptyDir {
				delete(a.Files, d)
			}
		}
	}
}

func (a *applier) place(i int, c merge.Change) error {
	if err := a.folder(path.Dir(c.Path)); err != nil {
		return err
	}
	if err := a.unchanged(c.Path, c.Old); err != nil {
		if st, e := a.root.Lstat(c.Path); c.Old == nil && c.New.Mode == object.Dir && e == nil && st.IsDir() {
			return nil // the folder is already there
		}
		return err
	}
	old, _ := a.root.Lstat(c.Path)
	if c.Old != nil && (c.Old.Mode == object.Dir || c.New.Mode == object.Dir || c.New.Mode == object.Link) {
		if err := a.root.Remove(c.Path); err != nil {
			return err
		}
		old = nil
	}
	like := old
	if like == nil {
		like, _ = a.root.Stat(path.Dir(c.Path))
	}
	switch {
	case c.New.Mode == object.Dir:
		return a.folder(c.Path)
	case c.New.Mode == object.Link:
		target, err := a.Store.Get(c.New.Hash)
		if err != nil {
			return err
		}
		if err := a.root.Symlink(filepath.FromSlash(string(target)), c.Path); err != nil {
			if runtime.GOOS == "windows" {
				return errors.New("Windows did not allow creating a symbolic link (turn on Developer Mode)")
			}
			return err
		}
		inheritOwner(a.root, c.Path, like)
	case !needsContent(c):
		// Only the executable bit changed.
		if err := a.setPerm(c.Path, old, c.New.Mode); err != nil {
			return err
		}
	default:
		tmp := a.staged(i)
		if old != nil && old.Mode().IsRegular() {
			if err := a.setPerm(tmp, old, c.New.Mode); err != nil {
				return err
			}
		}
		inheritOwner(a.root, tmp, like)
		if err := patiently(func() error { return a.rename(tmp, c.Path) }); err != nil {
			return err
		}
	}
	st, err := a.root.Lstat(c.Path)
	if err != nil {
		return err
	}
	a.Last.Index[c.Path] = scan.IndexEntry{Stat: scan.StatOf(st), Mode: c.New.Mode, Hash: c.New.Hash, Fresh: true}
	return nil
}

// setPerm gives p the permissions of the file it replaces, with the executable
// bits adjusted.
func (a *applier) setPerm(p string, old os.FileInfo, mode object.Mode) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	perm := old.Mode().Perm() &^ 0o111
	if mode == object.Exec {
		perm |= perm & 0o444 >> 2
	}
	return a.root.Chmod(p, perm)
}

// rename moves a finished file into place. If another file system is mounted
// inside the folder, the content is first copied over to it.
func (a *applier) rename(from, to string) error {
	err := a.root.Rename(from, to)
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	src, err := a.root.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	st, err := src.Stat()
	if err != nil {
		return err
	}
	near := path.Join(path.Dir(to), scan.TempPrefix+RandomID())
	defer a.root.Remove(near)
	dst, err := a.root.OpenFile(near, os.O_CREATE|os.O_EXCL|os.O_WRONLY, st.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, src)
	if err == nil {
		err = disk.Sync(dst)
	}
	if err := errors.Join(err, dst.Close()); err != nil {
		return err
	}
	return a.root.Rename(near, to)
}

// patiently retries for a moment when another program has the file open.
func patiently(do func() error) (err error) {
	for wait := 10 * time.Millisecond; ; wait *= 2 {
		if err = do(); err == nil || !transient(err) || wait > 700*time.Millisecond {
			return err
		}
		time.Sleep(wait)
	}
}

func (a *applier) deleteAll(changes []merge.Change) {
	var emptied []string
	for _, c := range changes {
		if c.New != nil || a.didFail(c.Path) {
			continue
		}
		err := a.unchanged(c.Path, c.Old)
		if err == nil {
			err = patiently(func() error { return a.root.Remove(c.Path) })
		}
		if err != nil {
			if c.Old.Mode == object.Dir {
				// Not empty anymore, or already gone. Either way it is no news.
				a.failed[c.Path] = Failure{Path: c.Path, Why: "not empty", Quiet: true}
				if _, err := a.root.Lstat(c.Path); errors.Is(err, os.ErrNotExist) {
					delete(a.failed, c.Path)
					delete(a.Files, c.Path)
				}
				continue
			}
			a.fail(c.Path, reason(err))
			continue
		}
		delete(a.Files, c.Path)
		delete(a.Last.Index, c.Path)
		emptied = append(emptied, c.Path)
	}
	a.prune(emptied)
}

// prune removes folders that have nothing left in them, as deleting the last
// file does on the side where the change was made.
func (a *applier) prune(deleted []string) {
	if len(deleted) == 0 {
		return
	}
	needed := map[string]bool{}
	for p, e := range a.Files {
		if e.Mode == object.Dir {
			needed[p] = true
		}
		for d := path.Dir(p); d != "." && !needed[d]; d = path.Dir(d) {
			needed[d] = true
		}
	}
	for _, p := range deleted {
		for d := path.Dir(p); d != "." && !needed[d]; d = path.Dir(d) {
			if a.root.Remove(d) != nil {
				break
			}
			delete(a.real, d)
		}
	}
}

// Revert undoes what an event did to the files here. Files that changed again
// since then are left alone and returned in kept.
func (r *Replica) Revert(e Event) (reverted, kept []string, failed []Failure, err error) {
	before, err := r.Load(e.Before)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the state before %s is no longer kept: %w", e.ID, err)
	}
	after, err := r.Load(e.After)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the state after %s is no longer kept: %w", e.ID, err)
	}
	var changes []merge.Change
	for _, c := range Diff(after, before) {
		now := r.Files.Get(c.Path)
		switch {
		case object.Same(now, c.New):
			reverted = append(reverted, c.Path) // already back
		case object.Same(now, c.Old):
			changes = append(changes, c)
		default:
			kept = append(kept, c.Path)
		}
	}
	failed, err = r.Apply(changes)
	if err != nil {
		return nil, nil, nil, err
	}
	bad := map[string]bool{}
	for _, f := range failed {
		bad[f.Path] = true
	}
	for _, c := range changes {
		if !bad[c.Path] {
			reverted = append(reverted, c.Path)
		}
	}
	sort.Strings(reverted)
	return reverted, kept, failed, nil
}

// Diff lists the changes that turn one state into another.
func Diff(from, to object.Files) []merge.Change {
	var out []merge.Change
	for p, e := range from {
		if t := to.Get(p); !object.Same(&e, t) {
			out = append(out, merge.Change{Path: p, Old: from.Get(p), New: t})
		}
	}
	for p := range to {
		if _, ok := from[p]; !ok {
			out = append(out, merge.Change{Path: p, New: to.Get(p)})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// ClearIncoming deletes arrived contents that were not used.
func (r *Replica) ClearIncoming() { os.RemoveAll(filepath.Join(r.Dir, "incoming")) }

// TreesBeyond lists the trees below root that are not also below known. A known
// tree that is missing here counts as unknown.
func (r *Replica) TreesBeyond(root, known object.Hash) ([]object.Hash, error) {
	seen := map[object.Hash]bool{}
	if !known.IsZero() {
		object.Walk(known, r.Store.Get, func(h object.Hash) bool {
			if seen[h] || !r.Store.Has(h) {
				return false
			}
			seen[h] = true
			return true
		}, nil)
	}
	var out []object.Hash
	if root.IsZero() {
		return nil, nil
	}
	err := object.Walk(root, r.Store.Get, func(h object.Hash) bool {
		if seen[h] {
			return false
		}
		seen[h] = true
		out = append(out, h)
		return true
	}, nil)
	return out, err
}
