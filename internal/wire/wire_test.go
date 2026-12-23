package wire

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/store"
)

func pipe(t *testing.T) (a, b *Conn) {
	c1, c2 := net.Pipe()
	a, b = New(c1), New(c2)
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestGreeting(t *testing.T) {
	c1, c2 := net.Pipe()
	a, b := New(c1), New(c2)
	defer a.Close()
	go func() {
		c2.Write([]byte("Welcome to Ubuntu!\n\x00synonym-wi not yet\n"))
		b.Greet()
		b.Send(Response, Reply{})
	}()
	if err := a.AwaitGreeting(); err != nil {
		t.Fatal(err)
	}
	if err := a.Await(nil, nil); err != nil {
		t.Error("the message after the greeting was lost:", err)
	}

	a, b = pipe(t)
	go func() { b.c.Write([]byte("bash: syn: command not found\n")); b.Close() }()
	var none *ErrNoGreeting
	if err := a.AwaitGreeting(); !errors.As(err, &none) || !strings.Contains(err.Error(), "command not found") {
		t.Errorf("got %v", err)
	}
}

func TestCalls(t *testing.T) {
	a, b := pipe(t)
	long := strings.Repeat("compress me ", 10_000)
	go func() {
		for {
			_, data, err := b.Recv()
			if err != nil {
				return
			}
			b.Send(Progress, "working")
			if bytes.Contains(data, []byte("bad")) {
				b.Send(Response, Reply{Error: "no", Code: "refused"})
			} else {
				b.Send(Response, Reply{Result: []byte(`"` + long + `"`)})
			}
		}
	}()
	if err := a.Ask("good", nil); err != nil {
		t.Fatal(err)
	}
	var got string
	if err := a.Await(&got, nil); err != nil || got != long {
		t.Errorf("got %d bytes, %v", len(got), err)
	}
	a.Ask("bad", nil)
	var re *RemoteError
	if err := a.Await(nil, nil); !errors.As(err, &re) || re.Code != "refused" || re.Message != "no" {
		t.Errorf("got %v", err)
	}
	b.Close()
	a.Ask("x", nil)
	if err := a.Await(nil, nil); err == nil {
		t.Error("no error after the connection closed")
	}
}

func TestDamagedFrames(t *testing.T) {
	for name, raw := range map[string][]byte{
		"oversized": {'R', 0, 0xff, 0xff, 0xff, 0xff},
		"cut off":   {'R', 0, 0, 0, 0, 9, 1, 2},
		"bad pack":  {'R', flagPacked, 0, 0, 0, 3, 1, 2, 3},
	} {
		c1, c2 := net.Pipe()
		a := New(c1)
		go func() { c2.Write(raw); c2.Close() }()
		if _, _, err := a.Recv(); err == nil {
			t.Errorf("%s: no error", name)
		}
		a.Close()
	}
}

// TestSilence checks that a peer that stops answering is noticed, and that one
// that is merely busy is not.
func TestSilence(t *testing.T) {
	const limit = 250 * time.Millisecond
	a, b := pipe(t)
	gone := make(chan struct{})
	b.Watch(limit, func() { close(gone) })
	a.KeepAlive(limit / 10)
	hung := make(chan error, 1)
	go func() { hung <- b.WaitHangup() }()
	select {
	case <-gone:
		t.Error("a quiet but living peer was given up on")
	case err := <-hung:
		t.Error("a sign of life was taken for a message:", err)
	case <-time.After(3 * limit):
	}
	// A message ends the wait and is still there afterwards.
	a.Ask("hello", nil)
	if err := <-hung; err != nil {
		t.Error(err)
	}
	if typ, data, err := b.Recv(); err != nil || typ != Request || !bytes.Contains(data, []byte("hello")) {
		t.Errorf("got %q %s %v", typ, data, err)
	}

	// Nobody receives: the reader is stuck, which says nothing about the peer.
	go func() {
		for range 10 {
			a.Ask("queued", nil)
		}
	}()
	select {
	case <-gone:
		t.Error("gave up on a peer whose messages were waiting to be read")
	case <-time.After(3 * limit):
	}
	for range 10 {
		if _, _, err := b.Recv(); err != nil {
			t.Fatal(err)
		}
	}

	c, d := pipe(t) // c never says anything
	silent := make(chan struct{})
	d.Watch(limit, func() { close(silent) })
	select {
	case <-silent:
	case <-time.After(10 * limit):
		t.Error("a dead peer was not noticed")
	}
	_ = c
}

type endpoint struct {
	*store.Store
	files map[object.Hash][]byte // contents that only exist as files
	dir   string
}

func (e *endpoint) OpenContent(h object.Hash, path string) (io.ReadCloser, error) {
	if data, ok := e.files[h]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return e.Store.Open(h)
}

func (e *endpoint) IncomingPath(h object.Hash) string { return filepath.Join(e.dir, h.String()) }

func TestObjects(t *testing.T) {
	open := func() *endpoint {
		dir := t.TempDir()
		st, err := store.Open(filepath.Join(dir, "store"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return &endpoint{st, map[object.Hash][]byte{}, dir}
	}
	src, dst := open(), open()
	random := func(n int) []byte { b := make([]byte, n); rand.Read(b); return b }
	contents := [][]byte{{}, []byte("small"), random(store.SmallLimit), random(store.SmallLimit + 1), bytes.Repeat([]byte("long "), 700_000), random(3 << 20)}
	var items []Item
	for i, c := range contents {
		h := object.Sum(object.Blob, c)
		if i%2 == 0 {
			src.files[h] = c // straight from the folder
		} else if len(c) <= store.SmallLimit {
			src.Put(object.Blob, c)
		} else {
			src.PutLarge(h, bytes.NewReader(c))
		}
		items = append(items, Item{Hash: h, Path: "f", Size: int64(len(c))})
	}
	lost := object.Sum(object.Blob, []byte("not there"))
	items = append(items[:2], append([]Item{{Hash: lost, Size: 9}}, items[2:]...)...)

	a, b := pipe(t)
	go func() {
		a.SendObjects(src, items, nil)
		a.Send(Done, nil)
	}()
	recv := &Receiver{Sink: dst}
	defer recv.Close()
	for {
		typ, data, err := b.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if typ == Done {
			break
		}
		if err := recv.Frame(data); err != nil {
			t.Fatal(err)
		}
	}
	for i, c := range contents {
		h := object.Sum(object.Blob, c)
		got, err := dst.Get(h)
		if err != nil {
			got, err = os.ReadFile(dst.IncomingPath(h))
		}
		if err != nil || !bytes.Equal(got, c) {
			t.Errorf("content %d (%d bytes): got %d bytes, %v", i, len(c), len(got), err)
		}
	}
	if dst.Has(lost) {
		t.Error("a content that does not exist arrived")
	}
}

// TestWrongContent makes sure that content is checked against its name.
func TestWrongContent(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dst := &endpoint{st, nil, dir}
	for _, size := range []int{10, store.SmallLimit * 3} {
		claimed := object.Sum(object.Blob, []byte("something else"))
		liar := &endpoint{st, map[object.Hash][]byte{claimed: bytes.Repeat([]byte("x"), size)}, dir}
		a, b := pipe(t)
		go func() {
			a.SendObjects(liar, []Item{{Hash: claimed, Size: int64(size)}}, nil)
			a.Send(Done, nil)
		}()
		recv := &Receiver{Sink: dst}
		for {
			typ, data, err := b.Recv()
			if err != nil || typ == Done {
				break
			}
			recv.Frame(data)
		}
		recv.Close()
		if _, err := os.Stat(dst.IncomingPath(claimed)); st.Has(claimed) || err == nil {
			t.Errorf("%d bytes of wrong content were accepted", size)
		}
	}
}
