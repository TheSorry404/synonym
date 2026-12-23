// Package replica manages one synced folder on this machine: its settings, what
// it last agreed on with each peer, its history, and changes to its files.
//
// All of this lives outside the folder itself, under the synonym home.
package replica

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/scan"
	"github.com/TheSorry404/synonym/internal/store"
)

// Home returns the folder that holds all state: $SYNONYM_HOME or ~/.synonym.
func Home() (string, error) {
	if dir := os.Getenv("SYNONYM_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".synonym"), nil
}

// Link says where the other side of a folder is and how to reach it.
type Link struct {
	Kind    string   `json:"kind"`               // ssh, command, folder or device
	Target  string   `json:"target,omitempty"`   // ssh destination or host:port
	Also    []string `json:"also,omitempty"`     // other places where a paired device may be
	HostKey string   `json:"host_key,omitempty"` // beginning of the hash of its ssh server's key
	Command []string `json:"command,omitempty"`  // for command links
	Path    string   `json:"path"`               // folder on the other side
	Device  string   `json:"device,omitempty"`   // identity of a paired device
	Name    string   `json:"name"`               // what to call the other side
}

func (l *Link) String() string {
	if l.Kind == "folder" {
		return l.Path
	}
	return l.Name + ":" + l.Path
}

// Config is the stored description of a folder.
type Config struct {
	ID      string    `json:"id"`
	Root    string    `json:"root"`
	Created time.Time `json:"created"`
	Link    *Link     `json:"link,omitempty"`
}

// ErrUnknown means a folder has never been linked or saved.
var ErrUnknown = errors.New("this folder is not linked")

// Replica is one synced folder.
type Replica struct {
	Config
	Dir     string // where its state is kept
	Windows bool
	Fold    bool // the file system ignores letter case

	// Available while locked:
	Store *store.Store
	Files object.Files // state found by the last scan, updated by Apply
	Tree  object.Hash
	Last  *scan.Result
	lock  *Lock

	contents sync.Once
	byHash   map[object.Hash]string
}

// RandomID returns a fresh identifier.
func RandomID() string {
	var b [6]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

func stateDir(root string) (string, error) {
	home, err := Home()
	if err != nil {
		return "", err
	}
	key := root
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		key = strings.ToLower(key)
	}
	sum := sha256.Sum256([]byte(key))
	name := strings.Trim(unsafeName.ReplaceAllString(filepath.Base(root), "-"), "-.")
	return filepath.Join(home, "folders", strings.ToLower(name)+"-"+hex.EncodeToString(sum[:6])), nil
}

// Canonical resolves a folder to the one path its state is filed under.
func Canonical(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// Open loads a folder that already has state.
func Open(dir string) (*Replica, error) {
	root, err := Canonical(dir)
	if err != nil {
		return nil, err
	}
	state, err := stateDir(root)
	if err != nil {
		return nil, err
	}
	r := &Replica{Dir: state}
	data, err := os.ReadFile(filepath.Join(state, "folder.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrUnknown
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &r.Config); err != nil {
		return nil, fmt.Errorf("%s: %w", filepath.Join(state, "folder.json"), err)
	}
	r.Root = root
	r.Windows = runtime.GOOS == "windows"
	r.Fold = foldsCase(root)
	return r, nil
}

// Create opens a folder, setting up state for it if there is none.
func Create(dir string) (*Replica, error) {
	r, err := Open(dir)
	if !errors.Is(err, ErrUnknown) {
		return r, err
	}
	root, err := Canonical(dir)
	if err != nil {
		return nil, err
	}
	if err := Suitable(root); err != nil {
		return nil, err
	}
	state, err := stateDir(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	r = &Replica{Dir: state, Config: Config{ID: RandomID(), Root: root, Created: time.Now().UTC()}}
	if err := r.SaveConfig(); err != nil {
		return nil, err
	}
	return Open(dir)
}

// ErrTooMuch means that a folder holds far more than a project.
var ErrTooMuch = errors.New("choose a project folder")

// Suitable refuses folders that would sweep up far more than a project.
func Suitable(root string) error {
	if filepath.Dir(root) == root {
		return fmt.Errorf("refusing to sync a whole disk; %w", ErrTooMuch)
	}
	// This is where a terminal with administrator rights starts.
	if system := os.Getenv("SystemRoot"); runtime.GOOS == "windows" && system != "" && within(system, root) {
		return errors.New("this folder belongs to Windows; go to where your projects are first")
	}
	if home, err := os.UserHomeDir(); err == nil {
		if home, err = filepath.EvalSymlinks(home); err == nil && within(root, home) {
			return fmt.Errorf("refusing to sync your whole home folder; %w", ErrTooMuch)
		}
	}
	state, err := Home()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(state); err == nil {
		state = resolved
	}
	if within(root, state) {
		return fmt.Errorf("refusing to sync a folder that contains synonym's own data; %w", ErrTooMuch)
	}
	return nil
}

// within reports whether path is dir or inside it.
func within(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// Find opens the linked folder that dir is, or is inside of.
func Find(dir string) (*Replica, error) {
	root, err := Canonical(dir)
	if err != nil {
		return nil, err
	}
	for {
		r, err := Open(root)
		if !errors.Is(err, ErrUnknown) {
			return r, err
		}
		parent := filepath.Dir(root)
		if parent == root {
			return nil, ErrUnknown
		}
		root = parent
	}
}

// List returns the settings of every known folder.
func List() ([]Config, error) {
	home, err := Home()
	if err != nil {
		return nil, err
	}
	files, err := filepath.Glob(filepath.Join(home, "folders", "*", "folder.json"))
	if err != nil {
		return nil, err
	}
	var out []Config
	for _, f := range files {
		var c Config
		if data, err := os.ReadFile(f); err == nil && json.Unmarshal(data, &c) == nil {
			out = append(out, c)
		}
	}
	return out, nil
}

// SaveConfig writes the settings.
func (r *Replica) SaveConfig() error {
	return writeJSON(filepath.Join(r.Dir, "folder.json"), r.Config)
}

func writeJSON(path string, v any) error {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return disk.WriteFile(path, append(data, '\n'), 0o600)
}

// foldsCase looks up the folder under a name with its letter case flipped.
func foldsCase(root string) bool {
	dir, name := filepath.Split(root)
	flipped := strings.Map(func(c rune) rune {
		if unicode.IsUpper(c) {
			return unicode.ToLower(c)
		}
		return unicode.ToUpper(c)
	}, name)
	if flipped == name {
		return runtime.GOOS == "windows" || runtime.GOOS == "darwin"
	}
	a, err1 := os.Stat(root)
	b, err2 := os.Stat(filepath.Join(dir, flipped))
	return err1 == nil && err2 == nil && os.SameFile(a, b)
}

// ErrBusy means another process is working on the folder.
var ErrBusy = errors.New("another synonym process is working on this folder")

// Lock takes exclusive use of the folder's state and opens its store.
func (r *Replica) Lock(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lock, err := WaitLock(ctx, filepath.Join(r.Dir, "lock"))
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrBusy
	}
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(r.Dir, "store"))
	if err != nil {
		lock.Unlock()
		return err
	}
	r.lock, r.Store = lock, st
	return nil
}

// Unlock gives up exclusive use. It is safe to call when not locked.
func (r *Replica) Unlock() {
	if r.lock == nil {
		return
	}
	r.Store.Close()
	r.lock.Unlock()
	r.lock, r.Store, r.Files, r.Last = nil, nil, nil, nil
}

func (r *Replica) indexPath() string { return filepath.Join(r.Dir, "index") }

// Scan reads the folder's current state. The content of small files and all
// trees are in the store when it returns. Rules, if any, take the place of the
// ignore files in the folders they name.
func (r *Replica) Scan(rules []ignore.DirRules, progress func(files int, bytes int64)) error {
	res, err := scan.Run(scan.Options{
		Root:     r.Root,
		Index:    scan.LoadIndex(r.indexPath()),
		Store:    r.Store,
		Progress: progress,
		Rules:    rules,
	})
	if err != nil {
		return err
	}
	tree, err := r.PutTree(res.Files)
	if err != nil {
		return err
	}
	if err := r.Store.Flush(); err != nil {
		return err
	}
	r.Last, r.Files, r.Tree, r.contents = res, res.Files, tree, sync.Once{}
	return res.Index.Save(r.indexPath())
}

// PutTree stores a path map as trees and returns the root.
func (r *Replica) PutTree(files object.Files) (object.Hash, error) {
	return object.Build(files, func(h object.Hash, data []byte) error {
		_, err := r.Store.Put(object.Tree, data)
		return err
	})
}

// Load reads a stored tree back into a path map.
func (r *Replica) Load(tree object.Hash) (object.Files, error) {
	return object.Flatten(tree, r.Store.Get)
}

// Base returns the state last agreed on with a peer, or the zero hash.
func (r *Replica) Base(peer string) object.Hash {
	var h object.Hash
	data, err := os.ReadFile(filepath.Join(r.Dir, "base-"+unsafeName.ReplaceAllString(peer, "")))
	if err != nil || h.UnmarshalText(bytes.TrimSpace(data)) != nil {
		return object.Hash{}
	}
	return h
}

// SetBase records the state agreed on with a peer.
func (r *Replica) SetBase(peer string, h object.Hash) error {
	return disk.WriteFile(filepath.Join(r.Dir, "base-"+unsafeName.ReplaceAllString(peer, "")), []byte(h.String()+"\n"), 0o600)
}

// Event is one entry in a folder's history.
type Event struct {
	ID     string      `json:"id"` // the same on both sides of a sync
	Time   time.Time   `json:"time"`
	Kind   string      `json:"kind"`           // sync, undo, restore or save
	With   string      `json:"with,omitempty"` // the other machine
	Peer   string      `json:"peer,omitempty"`
	Before object.Hash `json:"before"`
	After  object.Hash `json:"after"`
	Base   object.Hash `json:"base"` // common state before the sync

	// The other folder before and after, on the side that started the sync.
	PeerBefore object.Hash `json:"peerBefore"`
	PeerAfter  object.Hash `json:"peerAfter"`

	In     int    `json:"in,omitempty"`
	Out    int    `json:"out,omitempty"`
	Note   string `json:"note,omitempty"`
	Undoes string `json:"undoes,omitempty"`
}

func (r *Replica) historyPath() string { return filepath.Join(r.Dir, "history.jsonl") }

// Record appends an event to the history.
func (r *Replica) Record(e Event) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC().Truncate(time.Second)
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(r.historyPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	end, err := f.Seek(0, 2)
	if err != nil {
		return err
	}
	if end > 0 {
		// Close off a line that a crash cut short.
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, end-1); err == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return disk.Sync(f)
}

// History returns all events, oldest first.
func (r *Replica) History() ([]Event, error) {
	f, err := os.Open(r.historyPath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	lines := bufio.NewScanner(f)
	lines.Buffer(nil, 1<<20)
	for lines.Scan() {
		var e Event
		if json.Unmarshal(lines.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out, lines.Err()
}

// Retention for GC.
const (
	keepEvents = 20
	keepFor    = 30 * 24 * time.Hour
)

// GC forgets history older than 30 days, except the newest 20 events, and
// deletes contents nothing refers to anymore.
func (r *Replica) GC() (removed int, err error) {
	events, err := r.History()
	if err != nil {
		return 0, err
	}
	cut := 0
	for cut < len(events)-keepEvents && time.Since(events[cut].Time) > keepFor {
		cut++
	}
	kept := events[cut:]
	live := map[object.Hash]bool{}
	mark := func(root object.Hash) {
		if root.IsZero() {
			return
		}
		// A tree that cannot be read is already lost; the rest still counts.
		object.Walk(root, r.Store.Get, func(h object.Hash) bool {
			if live[h] {
				return false
			}
			live[h] = true
			return true
		}, func(_ string, e object.Entry) { live[e.Hash] = true })
	}
	for _, e := range kept {
		mark(e.Before)
		mark(e.After)
		mark(e.Base)
		mark(e.PeerBefore)
		mark(e.PeerAfter)
	}
	bases, _ := filepath.Glob(filepath.Join(r.Dir, "base-*"))
	for _, b := range bases {
		mark(r.Base(strings.TrimPrefix(filepath.Base(b), "base-")))
	}
	for _, e := range scan.LoadIndex(r.indexPath()) {
		live[e.Hash] = true
	}
	if cut > 0 {
		var buf bytes.Buffer
		for _, e := range kept {
			line, err := json.Marshal(e)
			if err != nil {
				return 0, err
			}
			buf.Write(append(line, '\n'))
		}
		if err := disk.WriteFile(r.historyPath(), buf.Bytes(), 0o600); err != nil {
			return 0, err
		}
	}
	removed, err = r.Store.Sweep(func(h object.Hash) bool { return live[h] })
	if err != nil {
		return removed, err
	}
	return removed, disk.WriteFile(filepath.Join(r.Dir, "gc"), nil, 0o600)
}

// GCDue reports whether it is time for the weekly cleanup.
func (r *Replica) GCDue() bool {
	st, err := os.Stat(filepath.Join(r.Dir, "gc"))
	if err != nil {
		return time.Since(r.Created) > 7*24*time.Hour
	}
	return time.Since(st.ModTime()) > 7*24*time.Hour
}

// Forget deletes everything synonym keeps about the folder. The folder itself is
// not touched.
func (r *Replica) Forget() error { return os.RemoveAll(r.Dir) }
