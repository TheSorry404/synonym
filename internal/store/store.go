// Package store keeps objects on disk, compressed and addressed by hash.
//
// Small objects are written in batches to pack files: one file per batch, with a
// sorted index at the end. Large file contents get a file of their own. A pack
// appears under its final name only once it is complete and flushed, so a crash
// can lose the newest batch but never damage what was there before.
//
// A store has one user at a time; the caller holds the folder's lock.
package store

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/klauspost/compress/zstd"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/object"
)

// SmallLimit is the largest file content that is stored while scanning. Larger
// contents are stored only when they are about to be overwritten or deleted.
const SmallLimit = 256 << 10

// ErrMissing is returned for an object the store does not have.
var ErrMissing = errors.New("content is not in the store")

const (
	packMagic  = "SYNPACK1"
	recordSize = 32 + 1 + 8 + 4
	footerSize = 8 + 8 + 8 + 8
	maxPacks   = 16 // small packs are merged when there are more than this
	smallPack  = 4 << 20
	maxObject  = 512 << 20 // refuse to unpack anything larger into memory
)

type location struct {
	kind object.Kind
	off  int64
	size uint32
}

type pack struct {
	path  string
	f     *os.File
	index []byte // sorted records
	size  int64
}

func (p *pack) count() int { return len(p.index) / recordSize }

func (p *pack) record(i int) (h object.Hash, loc location) {
	r := p.index[i*recordSize:]
	copy(h[:], r)
	return h, location{object.Kind(r[32]), int64(binary.BigEndian.Uint64(r[33:])), binary.BigEndian.Uint32(r[41:])}
}

func (p *pack) find(h object.Hash) (location, bool) {
	i := sort.Search(p.count(), func(i int) bool {
		return bytes.Compare(p.index[i*recordSize:i*recordSize+32], h[:]) >= 0
	})
	if i < p.count() {
		if got, loc := p.record(i); got == h {
			return loc, true
		}
	}
	return location{}, false
}

// Store is an open object store.
type Store struct {
	dir string
	enc *zstd.Encoder
	dec *zstd.Decoder

	mu      sync.Mutex
	packs   []*pack
	pending *writer
	// Warnings lists packs that could not be read and were set aside.
	Warnings []string
}

// Open opens the store in dir, creating it if needed.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(filepath.Join(dir, "large"), 0o700); err != nil {
		return nil, err
	}
	enc, err := zstd.NewWriter(nil, zstd.WithWindowSize(1<<20), zstd.WithLowerEncoderMem(true))
	if err != nil {
		return nil, err
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(maxObject), zstd.WithDecoderConcurrency(0))
	if err != nil {
		return nil, err
	}
	s := &Store{dir: dir, enc: enc, dec: dec}
	names, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, n := range names {
		path := filepath.Join(dir, n.Name())
		switch {
		case strings.HasPrefix(n.Name(), "tmp-"):
			os.Remove(path)
		case strings.HasPrefix(n.Name(), "pack-"):
			p, err := openPack(path)
			if err != nil {
				os.Rename(path, filepath.Join(dir, "damaged-"+n.Name()))
				s.Warnings = append(s.Warnings, fmt.Sprintf("%s: %v", n.Name(), err))
				continue
			}
			s.packs = append(s.packs, p)
		}
	}
	return s, nil
}

// Close releases the files. Objects that were not flushed are dropped.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != nil {
		s.pending.discard()
		s.pending = nil
	}
	for _, p := range s.packs {
		p.f.Close()
	}
	s.packs = nil
	s.dec.Close()
	return s.enc.Close()
}

func openPack(path string) (*pack, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	p, err := readPack(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	p.path = path
	return p, nil
}

func readPack(f *os.File) (*pack, error) {
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var foot [footerSize]byte
	if st.Size() < int64(len(packMagic)+footerSize) {
		return nil, errors.New("pack is cut short")
	}
	if _, err := f.ReadAt(foot[:], st.Size()-footerSize); err != nil {
		return nil, err
	}
	off, n := int64(binary.BigEndian.Uint64(foot[0:])), int64(binary.BigEndian.Uint64(foot[8:]))
	if string(foot[24:]) != packMagic || off < 0 || n < 0 || off+n*recordSize+footerSize != st.Size() {
		return nil, errors.New("pack is damaged")
	}
	index := make([]byte, n*recordSize)
	if _, err := f.ReadAt(index, off); err != nil && n > 0 {
		return nil, err
	}
	if sum := sha256.Sum256(index); !bytes.Equal(sum[:8], foot[16:24]) {
		return nil, errors.New("pack index is damaged")
	}
	return &pack{f: f, index: index, size: st.Size()}, nil
}

// writer builds one pack.
type writer struct {
	f    *os.File
	off  int64
	recs map[object.Hash]location
}

func (s *Store) newWriter() (*writer, error) {
	f, err := os.CreateTemp(s.dir, "tmp-*")
	if err != nil {
		return nil, err
	}
	if _, err := f.WriteString(packMagic); err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return &writer{f: f, off: int64(len(packMagic)), recs: map[object.Hash]location{}}, nil
}

func (w *writer) discard() {
	w.f.Close()
	os.Remove(w.f.Name())
}

func (w *writer) add(h object.Hash, k object.Kind, packed []byte) error {
	if _, err := w.f.WriteAt(packed, w.off); err != nil {
		return err
	}
	w.recs[h] = location{k, w.off, uint32(len(packed))}
	w.off += int64(len(packed))
	return nil
}

func (s *Store) finish(w *writer) (*pack, error) {
	hashes := make([]object.Hash, 0, len(w.recs))
	for h := range w.recs {
		hashes = append(hashes, h)
	}
	sort.Slice(hashes, func(i, j int) bool { return bytes.Compare(hashes[i][:], hashes[j][:]) < 0 })
	index := make([]byte, 0, len(hashes)*recordSize)
	for _, h := range hashes {
		loc := w.recs[h]
		index = append(index, h[:]...)
		index = append(index, byte(loc.kind))
		index = binary.BigEndian.AppendUint64(index, uint64(loc.off))
		index = binary.BigEndian.AppendUint32(index, loc.size)
	}
	sum := sha256.Sum256(index)
	tail := binary.BigEndian.AppendUint64(index, uint64(w.off))
	tail = binary.BigEndian.AppendUint64(tail, uint64(len(hashes)))
	tail = append(tail, sum[:8]...)
	tail = append(tail, packMagic...)
	if _, err := w.f.WriteAt(tail, w.off); err != nil {
		w.discard()
		return nil, err
	}
	if err := disk.Sync(w.f); err != nil {
		w.discard()
		return nil, err
	}
	if err := w.f.Close(); err != nil {
		os.Remove(w.f.Name())
		return nil, err
	}
	var id [8]byte
	rand.Read(id[:])
	path := filepath.Join(s.dir, "pack-"+hex.EncodeToString(id[:]))
	if err := disk.Rename(w.f.Name(), path); err != nil {
		os.Remove(w.f.Name())
		return nil, err
	}
	return openPack(path)
}

func (s *Store) find(h object.Hash) (*os.File, location, bool) {
	if s.pending != nil {
		if loc, ok := s.pending.recs[h]; ok {
			return s.pending.f, loc, true
		}
	}
	for i := len(s.packs) - 1; i >= 0; i-- {
		if loc, ok := s.packs[i].find(h); ok {
			return s.packs[i].f, loc, true
		}
	}
	return nil, location{}, false
}

func (s *Store) largePath(h object.Hash) string {
	name := h.String()
	return filepath.Join(s.dir, "large", name[:2], name)
}

// Has reports whether the store has the object.
func (s *Store) Has(h object.Hash) bool {
	s.mu.Lock()
	_, _, ok := s.find(h)
	s.mu.Unlock()
	if ok {
		return true
	}
	_, err := os.Stat(s.largePath(h))
	return err == nil
}

// Put adds an object to the current batch. It can be read back at once but is
// durable only after Flush.
func (s *Store) Put(k object.Kind, data []byte) (object.Hash, error) {
	h := object.Sum(k, data)
	if s.Has(h) {
		return h, nil
	}
	return h, s.add(h, k, s.enc.EncodeAll(data, nil))
}

// PutPacked adds an object that arrived compressed, after checking its hash.
func (s *Store) PutPacked(h object.Hash, k object.Kind, packed []byte) error {
	data, err := s.dec.DecodeAll(packed, nil)
	if err != nil {
		return err
	}
	if object.Sum(k, data) != h {
		return errors.New("content does not match its hash")
	}
	return s.add(h, k, packed)
}

func (s *Store) add(h object.Hash, k object.Kind, packed []byte) (err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, _, ok := s.find(h); ok {
		return nil
	}
	if s.pending == nil {
		if s.pending, err = s.newWriter(); err != nil {
			return err
		}
	}
	return s.pending.add(h, k, packed)
}

// PutLarge streams a file content of any size into the store. The content must
// match h.
func (s *Store) PutLarge(h object.Hash, r io.Reader) error {
	if s.Has(h) {
		return nil
	}
	path := s.largePath(h)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(s.dir, "tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	enc, err := zstd.NewWriter(f, zstd.WithEncoderConcurrency(1))
	if err != nil {
		return err
	}
	sum := object.NewHasher(object.Blob)
	if _, err := io.Copy(io.MultiWriter(enc, sum), r); err != nil {
		return err
	}
	if object.Finish(sum) != h {
		return errors.New("content does not match its hash")
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if err := disk.Sync(f); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return disk.Rename(f.Name(), path)
}

// Packed returns the compressed form of a small object, ready to send.
func (s *Store) Packed(h object.Hash) (object.Kind, []byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, loc, ok := s.find(h)
	if !ok {
		return 0, nil, ErrMissing
	}
	buf := make([]byte, loc.size)
	_, err := f.ReadAt(buf, loc.off)
	return loc.kind, buf, err
}

// Get returns a small object, checked against its hash.
func (s *Store) Get(h object.Hash) ([]byte, error) {
	k, packed, err := s.Packed(h)
	if err != nil {
		return nil, err
	}
	data, err := s.dec.DecodeAll(packed, nil)
	if err != nil {
		return nil, fmt.Errorf("stored content is damaged: %w", err)
	}
	if object.Sum(k, data) != h {
		return nil, errors.New("stored content is damaged")
	}
	return data, nil
}

// Open streams a file content of any size. The caller checks the hash.
func (s *Store) Open(h object.Hash) (io.ReadCloser, error) {
	data, err := s.Get(h)
	if err == nil {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	if !errors.Is(err, ErrMissing) {
		return nil, err
	}
	f, err := os.Open(s.largePath(h))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrMissing
		}
		return nil, err
	}
	dec, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		f.Close()
		return nil, err
	}
	return &largeReader{dec, f}, nil
}

type largeReader struct {
	*zstd.Decoder
	f *os.File
}

func (r *largeReader) Close() error {
	r.Decoder.Close()
	return r.f.Close()
}

// Flush makes everything added so far durable.
func (s *Store) Flush() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending == nil {
		return nil
	}
	w := s.pending
	s.pending = nil
	p, err := s.finish(w)
	if err != nil {
		return err
	}
	s.packs = append(s.packs, p)
	return s.mergeSmall()
}

// mergeSmall keeps the number of packs low, so opening the store stays fast.
func (s *Store) mergeSmall() error {
	var small, rest []*pack
	for _, p := range s.packs {
		if p.size < smallPack {
			small = append(small, p)
		} else {
			rest = append(rest, p)
		}
	}
	if len(small) <= maxPacks {
		return nil
	}
	merged, _, err := s.rewrite(small, func(object.Hash) bool { return true })
	if err != nil {
		return err
	}
	s.packs = rest
	if merged != nil {
		s.packs = append(s.packs, merged)
	}
	return nil
}

// rewrite copies the objects that keep accepts into one new pack, then removes
// the old packs. It returns nil if nothing was kept.
func (s *Store) rewrite(packs []*pack, keep func(object.Hash) bool) (*pack, int, error) {
	w, err := s.newWriter()
	if err != nil {
		return nil, 0, err
	}
	dropped := 0
	for _, p := range packs {
		for i := 0; i < p.count(); i++ {
			h, loc := p.record(i)
			if _, dup := w.recs[h]; dup {
				continue
			}
			if !keep(h) {
				dropped++
				continue
			}
			buf := make([]byte, loc.size)
			if _, err := p.f.ReadAt(buf, loc.off); err != nil {
				w.discard()
				return nil, 0, err
			}
			if err := w.add(h, loc.kind, buf); err != nil {
				w.discard()
				return nil, 0, err
			}
		}
	}
	var out *pack
	if len(w.recs) == 0 {
		w.discard()
	} else if out, err = s.finish(w); err != nil {
		return nil, 0, err
	}
	for _, p := range packs {
		p.f.Close()
		os.Remove(p.path)
	}
	return out, dropped, nil
}

// Sweep deletes every object that live does not accept and returns how many
// were removed.
func (s *Store) Sweep(live func(object.Hash) bool) (int, error) {
	if err := s.Flush(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	merged, dropped, err := s.rewrite(s.packs, live)
	if err != nil {
		return 0, err
	}
	s.packs = nil
	if merged != nil {
		s.packs = []*pack{merged}
	}
	err = filepath.WalkDir(filepath.Join(s.dir, "large"), func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		var h object.Hash
		if h.UnmarshalText([]byte(d.Name())) != nil || live(h) {
			return nil
		}
		dropped++
		return os.Remove(path)
	})
	return dropped, err
}
