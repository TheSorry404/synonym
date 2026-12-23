package device

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/wire"
)

// DefaultPort is where paired machines find each other.
const DefaultPort = 7420

// Status describes the server that answers paired machines.
type Status struct {
	Port    int    `json:"port"`
	Pid     int    `json:"pid"`
	Version string `json:"version"`
}

// Running returns the server's status, or nil if none is running.
func Running() *Status {
	path, err := homeFile("serve.json")
	if err != nil {
		return nil
	}
	lock, err := replica.TryLock(path + ".lock")
	lock.Unlock()
	if lock != nil || err != nil {
		return nil
	}
	var st Status
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &st) != nil {
		return nil
	}
	return &st
}

// Stop asks a running server to stop and waits until it has.
func Stop(ctx context.Context) error {
	path, err := homeFile("serve.json")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".stop", nil, 0o600); err != nil {
		return err
	}
	defer os.Remove(path + ".stop")
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	lock, err := replica.WaitLock(ctx, path+".lock")
	lock.Unlock()
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("the server did not stop")
	}
	return err
}

// StartInBackground starts a server that outlives this process. One that is still
// running from before an update is replaced.
func StartInBackground(port int, detach func(*exec.Cmd)) (*Status, error) {
	if st := Running(); st != nil {
		if st.Version == engine.Version {
			return st, nil
		}
		port = st.Port
		if err := Stop(context.Background()); err != nil {
			return nil, err
		}
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logPath, err := homeFile("serve.log")
	if err != nil {
		return nil, err
	}
	log, err := os.Create(logPath)
	if err != nil {
		return nil, err
	}
	defer log.Close()
	cmd := exec.Command(self, "serve", "--port", strconv.Itoa(port))
	detach(cmd)
	cmd.Dir, cmd.Stdout, cmd.Stderr = filepath.Dir(logPath), log, log
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	go func() { cmd.Wait(); close(ended) }()
	for {
		if st := Running(); st != nil && st.Pid == cmd.Process.Pid {
			return st, nil
		}
		select {
		case <-ended:
			if st := Running(); st != nil {
				return st, nil // someone else was faster
			}
			said, _ := os.ReadFile(logPath)
			return nil, fmt.Errorf("the server did not start: %s", clean(string(said)))
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Listen answers paired machines and machines that want to pair until ctx ends
// or Stop is called.
func Listen(ctx context.Context, port int, log func(string)) error {
	self, err := Self()
	if err != nil {
		return err
	}
	path, err := homeFile("serve.json")
	if err != nil {
		return err
	}
	// Running holds this lock for an instant when it looks.
	lctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	lock, err := replica.WaitLock(lctx, path+".lock")
	if err != nil {
		return errors.New("a server is already running; stop it with: syn serve --stop")
	}
	defer lock.Unlock()
	raw, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("%w\nIs another program using port %d? Choose another one with --port", err, port)
	}
	defer raw.Close()
	port = raw.Addr().(*net.TCPAddr).Port
	os.Remove(path + ".stop")
	data, _ := json.Marshal(Status{port, os.Getpid(), engine.Version})
	if err := disk.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	defer os.Remove(path)

	ctx, cancel = context.WithCancel(ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(300 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				raw.Close()
				return
			case <-t.C:
				if _, err := os.Stat(path + ".stop"); err == nil {
					cancel()
				}
			}
		}
	}()
	go answerSearches(ctx, port, self)

	var wg sync.WaitGroup
	defer wg.Wait()
	strangers := make(chan struct{}, 32) // connections that have not proved who they are
	for {
		conn, err := raw.Accept()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			time.Sleep(100 * time.Millisecond) // out of file descriptors, probably
			continue
		}
		select {
		case strangers <- struct{}{}:
		default:
			conn.Close()
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer conn.Close()
			tc, who := self.meet(ctx, conn, false)
			<-strangers
			if tc != nil {
				log(fmt.Sprintf("%s connected from %s", who.Name, conn.RemoteAddr()))
				engine.Serve(ctx, tc, engine.ServeOptions{Resolve: allowed(who.Device)})
			}
		}()
	}
}

// meet finds out who is calling. Machines that want to pair and strangers are
// dealt with here; for a paired machine it returns the connection.
func (self *Identity) meet(ctx context.Context, conn net.Conn, door bool) (*tls.Conn, Grant) {
	tc := tls.Server(conn, self.config(nil, protoSync, protoPair))
	if handshake(ctx, tc) != nil {
		return nil, Grant{}
	}
	if tc.ConnectionState().NegotiatedProtocol == protoPair {
		self.welcome(tc, door)
		return nil, Grant{}
	}
	grants := grantsOf(idOf(tc.ConnectionState().PeerCertificates[0]))
	if len(grants) == 0 {
		refuse(tc)
		return nil, Grant{}
	}
	return tc, grants[0]
}

func handshake(ctx context.Context, tc *tls.Conn) error {
	tc.SetDeadline(time.Now().Add(15 * time.Second))
	defer tc.SetDeadline(time.Time{})
	return tc.HandshakeContext(ctx)
}

// Needed reports whether some paired machine needs a server to be running. Those
// that come through a door do not.
func Needed() bool {
	all, _ := Grants()
	return slices.ContainsFunc(all, func(g Grant) bool { return g.Door == "" })
}

func grantsOf(peer string) []Grant {
	all, _ := Grants()
	var out []Grant
	for _, g := range all {
		if g.Device == peer {
			out = append(out, g)
		}
	}
	return out
}

// allowed limits a paired machine to the folders it was given.
func allowed(peer string) func(string) (string, bool, error) {
	return func(path string) (string, bool, error) {
		for _, g := range grantsOf(peer) {
			if g.Folder == path {
				return g.Folder, g.Run, nil
			}
		}
		return "", false, errLockedOut(engine.MachineName())
	}
}

// errLockedOut is for the machine that wants to come in.
func errLockedOut(where string) error {
	return fmt.Errorf("this machine may not sync with %s any more. To pair again, run there, in the folder: syn pair", where)
}

// refuse turns away a machine that is not paired, without reading anything it
// sends.
func refuse(conn net.Conn) {
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	c := wire.New(conn)
	c.Greet()
	c.Send(wire.Response, wire.Reply{Code: "refused", Error: errLockedOut(engine.MachineName()).Error()})
	time.Sleep(200 * time.Millisecond) // closing at once could discard the message
}

func dialTLS(ctx context.Context, addr string, config *tls.Config) (*tls.Conn, error) {
	if _, _, err := net.SplitHostPort(addr); err != nil {
		addr = net.JoinHostPort(addr, strconv.Itoa(DefaultPort))
	}
	d := &tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second}, Config: config}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	return conn.(*tls.Conn), nil
}

// ErrStranger means a machine answered with a different key than the one we
// paired with.
var ErrStranger = errors.New("another machine answered at this address")

// Dial connects to a paired machine. If it is not where it was last time, it is
// searched for on the local network, and the link is updated.
func Dial(ctx context.Context, link *replica.Link) (net.Conn, error) {
	self, err := Self()
	if err != nil {
		return nil, err
	}
	return self.dial(ctx, link)
}

func (self *Identity) dial(ctx context.Context, link *replica.Link) (net.Conn, error) {
	config := self.config(mustBe(link.Device), protoSync)
	connect := func(ctx context.Context, place string) (*tls.Conn, error) { return dialTLS(ctx, place, config) }
	door := strings.HasPrefix(link.Target, "ssh://")
	if door {
		hostKey, _ := hex.DecodeString(link.HostKey)
		connect = func(ctx context.Context, place string) (*tls.Conn, error) {
			return passDoor(ctx, place, self.cert.PrivateKey.(ed25519.PrivateKey), hostKey, config)
		}
	}
	var conn *tls.Conn
	var why error
	closed := false
	each(ctx, append([]string{link.Target}, link.Also...), time.Second, connect, func(place string, c *tls.Conn, err error) bool {
		if err != nil {
			closed = closed || errors.Is(err, errClosed)
			if place == link.Target {
				why = dialError(err)
			}
			return false
		}
		conn = c
		moved(link, place)
		return true
	})
	switch {
	case conn != nil:
		return conn, nil
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case closed:
		return nil, errLockedOut(link.Name)
	case door:
		return nil, fmt.Errorf("cannot reach %s at %s: %w\nIf it has moved to another address, connect the two again: syn unlink here, syn pair there", link.Name, link.Target, why)
	}
	for _, f := range Search(ctx, "", link.Device) {
		if conn, err := dialTLS(ctx, f.Addr, config); err == nil {
			moved(link, f.Addr)
			return conn, nil
		}
	}
	return nil, fmt.Errorf("cannot reach %s at %s: %w\nIs that machine on, and is \"syn serve\" running there?", link.Name, link.Target, why)
}

// moved notes that a paired machine is somewhere else than last time. The other
// places are still worth a try, because laptops come back.
func moved(link *replica.Link, place string) {
	also := slices.DeleteFunc(append([]string{link.Target}, link.Also...), func(p string) bool { return p == place })
	link.Target, link.Also = place, also[:min(len(also), 4)]
}
