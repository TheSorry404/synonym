// Package wire moves messages and file contents over any two-way byte stream:
// an ssh session, a TLS connection, the pipes of a child process.
//
// Every frame is a type byte, a flag byte, a four-byte length and the payload.
// One side asks and the other answers, so bulk data only ever flows one way at a
// time and neither side can block the other.
package wire

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Protocol changes whenever the two sides could misunderstand each other.
const Protocol = 1

// Greeting is the first thing the answering side sends. The asking side skips
// anything before it, because login scripts on servers like to print things.
const Greeting = "\x00synonym-wire\x00\n"

// Type says what a frame carries.
type Type byte

const (
	Request  Type = 'Q'
	Response Type = 'R'
	Progress Type = 'P'
	Output   Type = 'L' // text printed by a task
	Object   Type = 'O'
	Done     Type = 'D' // end of a run of objects sent with a request
	ping     Type = 'K' // nothing to say, but still here
)

const (
	flagPacked = 1
	maxFrame   = 256 << 20
	packAbove  = 1 << 10
)

type frame struct {
	t    Type
	data []byte
}

// Conn is one end of a connection. Sending is safe from several goroutines.
type Conn struct {
	c    io.ReadWriteCloser
	r    *bufio.Reader
	done chan struct{} // closed by Close
	once sync.Once

	// A goroutine reads all frames, so that pings are noticed even while
	// nobody is waiting for a message.
	start  sync.Once
	frames chan frame
	failed error // why the reader ended, valid once frames is closed
	born   time.Time
	heard  atomic.Int64 // when bytes last arrived, counted from born
	parked atomic.Bool  // the reader waits for the receiver and cannot listen
	dec    *zstd.Decoder

	rmu    sync.Mutex // held while waiting for a frame
	peeked *frame

	mu  sync.Mutex // held while writing
	w   *bufio.Writer
	enc *zstd.Encoder
}

// New wraps a stream.
func New(stream io.ReadWriteCloser) *Conn {
	enc, _ := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20), zstd.WithLowerEncoderMem(true))
	dec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxFrame))
	c := &Conn{c: stream, done: make(chan struct{}), frames: make(chan frame, 2), born: time.Now(), enc: enc, dec: dec}
	c.r = bufio.NewReaderSize(listener{c}, 64<<10)
	c.w = bufio.NewWriterSize(stream, 64<<10)
	return c
}

// listener notes when something arrives.
type listener struct{ c *Conn }

func (l listener) Read(p []byte) (int, error) {
	n, err := l.c.c.Read(p)
	l.c.hear()
	return n, err
}

func (c *Conn) hear() { c.heard.Store(int64(time.Since(c.born))) }

// Close ends the connection. Both directions stop.
func (c *Conn) Close() (err error) {
	c.once.Do(func() {
		close(c.done)
		err = c.c.Close()
	})
	return err
}

// KeepAlive sends a sign of life every now and then, so that the other side can
// tell a quiet connection from a dead one.
func (c *Conn) KeepAlive(every time.Duration) {
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				if c.send(ping, 0, 0) != nil || c.Flush() != nil {
					return
				}
			}
		}
	}()
}

// Watch calls gone if nothing arrives for longer than limit. The other side has
// to call KeepAlive. Without this, a machine that lost its network would keep
// the folder on the other side locked until TCP gives up, many minutes later.
func (c *Conn) Watch(limit time.Duration, gone func()) {
	c.hear()
	c.listen()
	go func() {
		t := time.NewTicker(limit / 5)
		defer t.Stop()
		for {
			select {
			case <-c.done:
				return
			case <-t.C:
				if c.parked.Load() {
					c.hear()
				} else if time.Since(c.born)-time.Duration(c.heard.Load()) > limit {
					gone()
					return
				}
			}
		}
	}()
}

// Greet sends the greeting.
func (c *Conn) Greet() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.w.WriteString(Greeting)
	return c.w.Flush()
}

// ErrNoGreeting means the other end is not synonym. Noise is what it said.
type ErrNoGreeting struct {
	Noise string
	Err   error
}

func (e *ErrNoGreeting) Error() string {
	if e.Noise == "" {
		return "the other side did not answer"
	}
	return fmt.Sprintf("the other side did not answer as synonym, it said: %q", e.Noise)
}

func (e *ErrNoGreeting) Unwrap() error { return e.Err }

// AwaitGreeting reads up to and including the greeting.
func (c *Conn) AwaitGreeting() error { return SkipToGreeting(c.r) }

// SkipToGreeting reads up to and including a greeting.
func SkipToGreeting(r io.ByteReader) error {
	var seen []byte
	for {
		b, err := r.ReadByte()
		if err != nil {
			return &ErrNoGreeting{string(seen[:min(len(seen), 300)]), err}
		}
		seen = append(seen, b)
		if n := len(seen) - len(Greeting); n >= 0 && string(seen[n:]) == Greeting {
			return nil
		}
		if len(seen) > 64<<10 {
			return &ErrNoGreeting{string(seen[:300]), errors.New("too much output")}
		}
	}
}

// SendRaw sends one frame. It is buffered until Flush.
func (c *Conn) SendRaw(t Type, payload ...[]byte) error {
	n := 0
	for _, p := range payload {
		n += len(p)
	}
	return c.send(t, 0, n, payload...)
}

func (c *Conn) send(t Type, flags byte, n int, payload ...[]byte) error {
	if n > maxFrame {
		return errors.New("message too large")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var head [6]byte
	head[0], head[1] = byte(t), flags
	binary.BigEndian.PutUint32(head[2:], uint32(n))
	if _, err := c.w.Write(head[:]); err != nil {
		return err
	}
	for _, p := range payload {
		if _, err := c.w.Write(p); err != nil {
			return err
		}
	}
	return nil
}

// Send sends a message and flushes.
func (c *Conn) Send(t Type, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	flags := byte(0)
	if len(data) > packAbove {
		c.mu.Lock()
		data = c.enc.EncodeAll(data, nil)
		c.mu.Unlock()
		flags = flagPacked
	}
	if err := c.send(t, flags, len(data), data); err != nil {
		return err
	}
	return c.Flush()
}

// Flush pushes out buffered frames.
func (c *Conn) Flush() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.w.Flush()
}

// listen starts the reader. Before that, AwaitGreeting has the stream to itself.
func (c *Conn) listen() { c.start.Do(func() { go c.readAll() }) }

func (c *Conn) readAll() {
	defer close(c.frames)
	for {
		f, err := c.read()
		if err != nil {
			c.failed = err
			return
		}
		if f.t == ping {
			continue
		}
		c.parked.Store(true)
		select {
		case c.frames <- f:
		case <-c.done:
			c.failed = ErrClosed
			return
		}
		c.hear()
		c.parked.Store(false)
	}
}

func (c *Conn) read() (f frame, err error) {
	var head [6]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return f, err
	}
	n := binary.BigEndian.Uint32(head[2:])
	if n > maxFrame {
		return f, errors.New("damaged connection: oversized message")
	}
	data := make([]byte, 0, min(n, 1<<20))
	for len(data) < int(n) {
		// Grow as data really arrives, not on the word of the header.
		step := min(int(n)-len(data), 1<<20)
		data = append(data, make([]byte, step)...)
		if _, err := io.ReadFull(c.r, data[len(data)-step:]); err != nil {
			return f, err
		}
	}
	if head[1]&flagPacked != 0 {
		if data, err = c.dec.DecodeAll(data, nil); err != nil {
			return f, fmt.Errorf("damaged connection: %w", err)
		}
	}
	return frame{Type(head[0]), data}, nil
}

// peek waits for the next frame and leaves it in place.
func (c *Conn) peek() (frame, error) {
	if c.peeked != nil {
		return *c.peeked, nil
	}
	c.listen()
	select {
	case f, ok := <-c.frames:
		if !ok {
			return frame{}, c.failed
		}
		c.peeked = &f
		return f, nil
	case <-c.done:
		return frame{}, ErrClosed
	}
}

// Recv reads the next frame.
func (c *Conn) Recv() (Type, []byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	f, err := c.peek()
	c.peeked = nil
	return f.t, f.data, err
}

// WaitHangup blocks until the other side hangs up or sends something. It is for
// noticing a disconnect while a long task runs. What was sent stays readable.
func (c *Conn) WaitHangup() error {
	c.rmu.Lock()
	defer c.rmu.Unlock()
	_, err := c.peek()
	return err
}

// Call is the payload of a Request frame.
type Call struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Reply is the payload of a Response frame.
type Reply struct {
	Error  string          `json:"error,omitempty"`
	Code   string          `json:"code,omitempty"` // lets the caller recognize some errors
	Result json.RawMessage `json:"result,omitempty"`
}

// RemoteError is an error reported by the other side.
type RemoteError struct{ Code, Message string }

func (e *RemoteError) Error() string { return e.Message }

// Ask sends a request. Await the answer after sending any objects that go with it.
func (c *Conn) Ask(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.Send(Request, Call{method, raw})
}

// Await reads frames until the response arrives and decodes it into result.
// Other frames are passed to on.
func (c *Conn) Await(result any, on func(Type, []byte) error) error {
	for {
		t, data, err := c.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return ErrClosed
			}
			return err
		}
		if t != Response {
			if on == nil {
				if t == Progress {
					continue
				}
				return fmt.Errorf("unexpected message %q", t)
			}
			if err := on(t, data); err != nil {
				return err
			}
			continue
		}
		var r Reply
		if err := json.Unmarshal(data, &r); err != nil {
			return err
		}
		if r.Error != "" {
			return &RemoteError{r.Code, r.Error}
		}
		if result == nil || len(r.Result) == 0 {
			return nil
		}
		return json.Unmarshal(r.Result, result)
	}
}

// ErrClosed means the connection ended in the middle of something.
var ErrClosed = errors.New("the connection was lost")
