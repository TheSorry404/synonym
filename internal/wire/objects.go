package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/klauspost/compress/zstd"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/object"
)

// An Object frame starts with one of these.
const (
	objSmall = 1 // kind, hash, compressed content: a whole small object
	objBegin = 2 // hash, size: a large file content follows
	objData  = 3 // the next piece of it, compressed
	objEnd   = 4 // it is complete
	objAbort = 5 // it could not be read after all; forget it
)

const chunk = 128 << 10

// Item names a content and a path where it can be found.
type Item struct {
	Hash object.Hash `json:"h"`
	Path string      `json:"p,omitempty"`
	Size int64       `json:"s,omitempty"`
}

// Source supplies objects to send.
type Source interface {
	// Packed returns a small object in compressed form.
	Packed(h object.Hash) (object.Kind, []byte, error)
	// OpenContent streams any file content.
	OpenContent(h object.Hash, hint string) (io.ReadCloser, error)
}

// SendObjects sends contents. One that cannot be read is skipped; the receiver
// notices that it is missing. sent is called with the bytes covered so far.
func (c *Conn) SendObjects(src Source, items []Item, sent func(int64)) error {
	for _, it := range items {
		if k, packed, err := src.Packed(it.Hash); err == nil {
			if err := c.SendRaw(Object, []byte{objSmall, byte(k)}, it.Hash[:], packed); err != nil {
				return err
			}
			if sent != nil {
				sent(it.Size)
			}
			continue
		}
		f, err := src.OpenContent(it.Hash, it.Path)
		if err != nil {
			continue
		}
		err = c.sendLarge(it, f, sent)
		f.Close()
		if err != nil {
			return err
		}
	}
	return c.Flush()
}

type dataWriter struct {
	c   *Conn
	err error
}

func (w *dataWriter) Write(p []byte) (int, error) {
	for off := 0; off < len(p); off += chunk {
		if w.err = w.c.SendRaw(Object, []byte{objData}, p[off:min(len(p), off+chunk)]); w.err != nil {
			return off, w.err
		}
	}
	return len(p), nil
}

func (c *Conn) sendLarge(it Item, f io.Reader, sent func(int64)) error {
	size := binary.BigEndian.AppendUint64(nil, uint64(it.Size))
	if err := c.SendRaw(Object, []byte{objBegin}, it.Hash[:], size); err != nil {
		return err
	}
	out := &dataWriter{c: c}
	enc, err := zstd.NewWriter(out, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest))
	if err != nil {
		return err
	}
	buf := make([]byte, chunk)
	var readErr error
	for {
		n, err := f.Read(buf)
		if n > 0 {
			if _, werr := enc.Write(buf[:n]); werr != nil {
				return errors.Join(werr, out.err)
			}
			if sent != nil {
				sent(int64(n))
			}
		}
		if err != nil {
			if err != io.EOF {
				readErr = err
			}
			break
		}
	}
	if err := enc.Close(); err != nil {
		return err
	}
	end := byte(objEnd)
	if readErr != nil {
		end = objAbort
	}
	return c.SendRaw(Object, []byte{end})
}

// Sink stores arriving objects.
type Sink interface {
	PutPacked(h object.Hash, k object.Kind, packed []byte) error
	// IncomingPath is where a verified large content is left.
	IncomingPath(h object.Hash) string
}

// Receiver turns Object frames back into objects.
type Receiver struct {
	Sink Sink
	Got  func(n int64) // called with the size of what arrived
	// Broken counts contents that did not match their hash, for example because
	// the file changed while it was being sent. They are dropped.
	Broken int

	cur *incoming
}

type incoming struct {
	hash object.Hash
	f    *os.File
	pw   *io.PipeWriter
	done chan error
}

// Frame handles one Object frame.
func (r *Receiver) Frame(data []byte) error {
	bad := errors.New("damaged connection: malformed object")
	if len(data) == 0 {
		return bad
	}
	op, data := data[0], data[1:]
	var h object.Hash
	switch op {
	case objSmall:
		if len(data) < 1+len(h) {
			return bad
		}
		copy(h[:], data[1:])
		packed := data[1+len(h):]
		if err := r.Sink.PutPacked(h, object.Kind(data[0]), packed); err != nil {
			return fmt.Errorf("receiving content: %w", err)
		}
		if r.Got != nil {
			r.Got(int64(len(packed)))
		}
		return nil
	case objBegin:
		if len(data) != len(h)+8 || r.cur != nil {
			return bad
		}
		copy(h[:], data)
		return r.begin(h)
	}
	if r.cur == nil {
		return bad
	}
	switch op {
	case objData:
		if r.Got != nil {
			r.Got(int64(len(data)))
		}
		if _, err := r.cur.pw.Write(data); err != nil {
			return err
		}
		return nil
	case objEnd, objAbort:
		return r.end(op == objEnd)
	}
	return bad
}

func (r *Receiver) begin(h object.Hash) error {
	dst := r.Sink.IncomingPath(h)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(dst), "part-*")
	if err != nil {
		return err
	}
	pr, pw := io.Pipe()
	r.cur = &incoming{hash: h, f: f, pw: pw, done: make(chan error, 1)}
	go func(in *incoming) {
		err := func() error {
			dec, err := zstd.NewReader(pr, zstd.WithDecoderConcurrency(1))
			if err != nil {
				return err
			}
			defer dec.Close()
			sum := object.NewHasher(object.Blob)
			if _, err := io.Copy(io.MultiWriter(in.f, sum), dec); err != nil {
				return err
			}
			if object.Finish(sum) != in.hash {
				return errMismatch
			}
			return nil
		}()
		// Keep reading so the sender is never stuck on a broken content.
		if errors.Is(err, errMismatch) || errors.Is(err, zstd.ErrMagicMismatch) || errors.Is(err, io.ErrUnexpectedEOF) {
			io.Copy(io.Discard, pr)
		}
		pr.CloseWithError(err)
		in.done <- err
	}(r.cur)
	return nil
}

var errMismatch = errors.New("content does not match its hash")

func (r *Receiver) end(complete bool) error {
	in := r.cur
	r.cur = nil
	in.pw.Close()
	err := <-in.done
	if cerr := in.f.Close(); err == nil {
		err = cerr
	}
	if err == nil && complete {
		return disk.Rename(in.f.Name(), r.Sink.IncomingPath(in.hash))
	}
	os.Remove(in.f.Name())
	if err == nil || errors.Is(err, errMismatch) || errors.Is(err, io.ErrUnexpectedEOF) {
		r.Broken++
		return nil
	}
	return err
}

// Close drops a content that was still arriving when the connection ended.
func (r *Receiver) Close() {
	if in := r.cur; in != nil {
		r.cur = nil
		in.pw.CloseWithError(ErrClosed)
		<-in.done
		in.f.Close()
		os.Remove(in.f.Name())
	}
}
