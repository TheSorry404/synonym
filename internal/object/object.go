// Package object defines the content-addressed data model: hashes, entries,
// directory trees, and the flat path map the rest of the program works on.
package object

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"sort"
	"strings"
)

// Hash identifies an object by its kind and content.
type Hash [sha256.Size]byte

func (h Hash) String() string { return hex.EncodeToString(h[:]) }
func (h Hash) IsZero() bool   { return h == Hash{} }

func (h Hash) MarshalText() ([]byte, error) { return []byte(h.String()), nil }

func (h *Hash) UnmarshalText(b []byte) error {
	if len(b) != 2*len(h) {
		return fmt.Errorf("bad hash length %d", len(b))
	}
	_, err := hex.Decode(h[:], b)
	return err
}

// Kind separates the hash space of file contents from that of trees, so a file
// can never be mistaken for a directory listing.
type Kind byte

const (
	Blob Kind = 'b'
	Tree Kind = 't'
)

// NewHasher returns a running hash for one object of the given kind.
func NewHasher(k Kind) hash.Hash {
	h := sha256.New()
	h.Write([]byte{byte(k), 0})
	return h
}

// Finish reads the hash out of a hasher made by NewHasher.
func Finish(h hash.Hash) (out Hash) {
	h.Sum(out[:0])
	return out
}

// Sum hashes a whole object held in memory.
func Sum(k Kind, data []byte) Hash {
	h := NewHasher(k)
	h.Write(data)
	return Finish(h)
}

// Mode says what a path is.
type Mode byte

const (
	File Mode = 'f'
	Exec Mode = 'x' // a file with the executable bit
	Link Mode = 'l' // a symbolic link; its content is the target
	Dir  Mode = 'd'
)

// Entry is what a path holds. Two entries are the same if they compare equal.
type Entry struct {
	Mode Mode  `json:"m"`
	Hash Hash  `json:"h"`
	Size int64 `json:"s,omitempty"`
}

// IsFile reports whether the entry is a regular file, executable or not.
func (e Entry) IsFile() bool { return e.Mode == File || e.Mode == Exec }

// Files maps slash-separated relative paths to entries. Directories are implied
// by the files inside them; only an empty directory has an entry of its own,
// with Mode Dir and a zero hash.
type Files map[string]Entry

// EmptyDir is the entry of a directory with nothing in it.
var EmptyDir = Entry{Mode: Dir}

// Paths returns the paths in sorted order.
func (f Files) Paths() []string {
	out := make([]string, 0, len(f))
	for p := range f {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// Clone returns a copy that can be changed independently.
func (f Files) Clone() Files {
	out := make(Files, len(f))
	for p, e := range f {
		out[p] = e
	}
	return out
}

// Get returns the entry at p, or nil if there is none.
func (f Files) Get(p string) *Entry {
	if e, ok := f[p]; ok {
		return &e
	}
	return nil
}

// Same compares two optional entries.
func Same(a, b *Entry) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

type treeEntry struct {
	name string
	Entry
}

// ValidName reports whether name can be one component of a path in a tree.
func ValidName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// ValidPath reports whether p is a clean relative path that stays inside its root.
func ValidPath(p string) bool {
	for _, c := range strings.Split(p, "/") {
		if !ValidName(c) {
			return false
		}
	}
	return true
}

func encodeTree(entries []treeEntry) []byte {
	var out []byte
	for _, e := range entries {
		out = append(out, byte(e.Mode))
		out = append(out, e.Hash[:]...)
		out = binary.AppendUvarint(out, uint64(e.Size))
		out = binary.AppendUvarint(out, uint64(len(e.name)))
		out = append(out, e.name...)
	}
	return out
}

var errTree = errors.New("damaged directory listing")

func decodeTree(data []byte) ([]treeEntry, error) {
	var out []treeEntry
	uvarint := func() (uint64, bool) {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return 0, false
		}
		data = data[n:]
		return v, true
	}
	for len(data) > 0 {
		var e treeEntry
		if len(data) < 1+len(e.Hash) {
			return nil, errTree
		}
		e.Mode = Mode(data[0])
		copy(e.Hash[:], data[1:])
		data = data[1+len(e.Hash):]
		size, ok1 := uvarint()
		n, ok2 := uvarint()
		if !ok1 || !ok2 || n > uint64(len(data)) || int64(size) < 0 {
			return nil, errTree
		}
		e.Size, e.name = int64(size), string(data[:n])
		data = data[n:]
		switch e.Mode {
		case File, Exec, Link, Dir:
		default:
			return nil, errTree
		}
		if !ValidName(e.name) || len(out) > 0 && out[len(out)-1].name >= e.name {
			return nil, errTree
		}
		out = append(out, e)
	}
	return out, nil
}

// Build turns a path map into nested trees, passing every encoded tree to put,
// children before parents, and returns the root hash.
func Build(files Files, put func(Hash, []byte) error) (Hash, error) {
	return build(files.Paths(), 0, files, put)
}

func build(paths []string, skip int, files Files, put func(Hash, []byte) error) (Hash, error) {
	var entries []treeEntry
	for i := 0; i < len(paths); {
		rest := paths[i][skip:]
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			e := treeEntry{rest, files[paths[i]]}
			if e.Mode == Dir {
				e.Hash = emptyTree
			}
			entries = append(entries, e)
			i++
			continue
		}
		dir := rest[:slash+1]
		j := i
		for j < len(paths) && strings.HasPrefix(paths[j][skip:], dir) {
			j++
		}
		h, err := build(paths[i:j], skip+slash+1, files, put)
		if err != nil {
			return Hash{}, err
		}
		entries = append(entries, treeEntry{dir[:slash], Entry{Mode: Dir, Hash: h}})
		i = j
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].name < entries[j].name })
	out := entries[:0]
	for _, e := range entries {
		if n := len(out); n > 0 && out[n-1].name == e.name {
			// A directory can be listed as empty and also have files in it.
			if out[n-1].Mode != Dir || e.Mode != Dir {
				return Hash{}, fmt.Errorf("%s is both a file and a folder", e.name)
			}
			if out[n-1].Hash == emptyTree {
				out[n-1] = e
			}
			continue
		}
		out = append(out, e)
	}
	data := encodeTree(out)
	h := Sum(Tree, data)
	return h, put(h, data)
}

var emptyTree = Sum(Tree, nil)

// Flatten loads the tree at root and everything below it into a path map. The
// zero hash is an empty folder.
func Flatten(root Hash, get func(Hash) ([]byte, error)) (Files, error) {
	files := Files{}
	if root.IsZero() {
		return files, nil
	}
	err := Walk(root, get, nil, func(path string, e Entry) { files[path] = e })
	return files, err
}

// Walk visits every file, link and empty directory below root. If enter is not
// nil it is called with each tree's hash first, and a false return skips it.
func Walk(root Hash, get func(Hash) ([]byte, error), enter func(Hash) bool, visit func(string, Entry)) error {
	var walk func(h Hash, prefix string) error
	walk = func(h Hash, prefix string) error {
		if enter != nil && !enter(h) {
			return nil
		}
		if h == emptyTree {
			if prefix != "" && visit != nil {
				visit(strings.TrimSuffix(prefix, "/"), EmptyDir)
			}
			return nil
		}
		data, err := get(h)
		if err != nil {
			return err
		}
		entries, err := decodeTree(data)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.Mode == Dir {
				if err := walk(e.Hash, prefix+e.name+"/"); err != nil {
					return err
				}
			} else if visit != nil {
				visit(prefix+e.name, e.Entry)
			}
		}
		return nil
	}
	return walk(root, "")
}
