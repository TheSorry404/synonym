package device

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/wire"
)

// Most servers can be reached on one port only, the one of ssh. A door makes use
// of it: a line in ~/.ssh/authorized_keys lets a key log in, but only to talk to
// "syn serve --stdio --door", which does what the server on port 7420 does. So a
// door leads to synonym past the firewall, and nowhere else. Who comes through
// still has to have the code, or be paired, to get anything.
//
// While a code waits to be used, there is a door for a key that comes from the
// code. A machine that pairs through it gets a door for its own key instead.

// Where a door leads to is not up to who comes through it.
const doorArgs = " serve --stdio --door"

var doorLine = regexp.MustCompile(`^restrict,command="(?:[^"\\]|\\.)*` + doorArgs + `" ssh-ed25519 [A-Za-z0-9+/=]+ (synonym-[0-9a-f]{12})( |\r?\n|$)`)

// rekey returns the contents of an authorized_keys file with our lines replaced
// by new ones. Everything else stays as it is, byte for byte.
func rekey(file []byte, tag string, lines []string) []byte {
	var out []byte
	for line := range bytes.Lines(file) {
		if m := doorLine.FindSubmatch(line); m == nil || string(m[1]) != tag {
			out = append(out, line...)
		}
	}
	if len(lines) > 0 && len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	for _, l := range lines {
		// A key that is still there is in a line that someone changed by hand,
		// for example to allow one address only.
		if key := strings.Fields(l[strings.LastIndex(l, `" ssh-ed25519 `)+2:])[1]; !bytes.Contains(out, []byte(key)) {
			out = append(out, l+"\n"...)
		}
	}
	return out
}

// login is the account that ssh leads to.
func login() (*user.User, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		u.Username = u.Username[strings.LastIndexByte(u.Username, '\\')+1:]
	}
	if !userForm.MatchString(u.Username) || u.HomeDir == "" {
		return nil, fmt.Errorf("the account name %q is not one that can go into a code", u.Username)
	}
	return u, nil
}

// sshDir is where the ssh server looks for keys. It goes by the account and not
// by $HOME, which sudo sometimes leaves as it was.
func sshDir(u *user.User) string {
	if dir := os.Getenv("SYNONYM_SSH_DIR"); dir != "" { // for tests
		return dir
	}
	return filepath.Join(u.HomeDir, ".ssh")
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9_./@%+=:,-]+$`)

// quote protects an argument from any shell.
func quote(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// doorCommand is what the ssh server runs behind a door.
func doorCommand(u *user.User) (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", err
	}
	// A copy that was installed over ssh is deleted some time after the next
	// one came; this name stays.
	if dir, name := filepath.Split(self); strings.HasPrefix(name, "syn-") {
		if _, err := os.Stat(filepath.Join(dir, "syn")); err == nil && filepath.Base(dir) == "bin" {
			self = filepath.Join(dir, "syn")
		}
	}
	command := quote(self) + doorArgs
	home, err := replica.Home()
	if err != nil {
		return "", err
	}
	var env []string
	if home != filepath.Join(u.HomeDir, ".synonym") {
		env = append(env, "SYNONYM_HOME="+quote(home))
	}
	for _, name := range []string{"SYNONYM_NAME", "SYNONYM_SSH_DIR"} {
		if v := os.Getenv(name); v != "" {
			env = append(env, name+"="+quote(v))
		}
	}
	if len(env) > 0 {
		command = "env " + strings.Join(env, " ") + " " + command
	}
	return command, nil
}

var notInName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// UpdateDoors makes the doors match who may come in: machines that paired through
// one, and whoever has the code that is waiting right now.
func UpdateDoors() error {
	self, err := Self()
	if err != nil {
		return err
	}
	return self.updateDoors()
}

func (self *Identity) updateDoors() error {
	u, err := login()
	if err != nil {
		return err
	}
	state, err := homeFile("doors")
	if err != nil {
		return err
	}
	return alone(state, func() error { return self.writeDoors(u) })
}

func (self *Identity) writeDoors(u *user.User) error {
	command, err := doorCommand(u)
	if err != nil {
		return err
	}
	tag := "synonym-" + self.ID[:12]
	var lines []string
	add := func(key, who string) {
		line := fmt.Sprintf(`restrict,command="%s" ssh-ed25519 %s %s`, strings.ReplaceAll(command, `"`, `\"`), key, tag)
		if who = strings.Trim(notInName.ReplaceAllString(who, "-"), "-"); who != "" {
			line += " " + who
		}
		if !slices.Contains(lines, line) {
			lines = append(lines, line)
		}
	}
	grants, err := Grants()
	if err != nil {
		return err
	}
	for _, g := range grants {
		if g.Door != "" {
			add(g.Door, g.Name)
		}
	}
	if o := currentOffer(); o != nil && o.Door {
		add(doorKey(o.key().Public().(ed25519.PublicKey)), "waiting for a code")
	}

	dir := sshDir(u)
	path := filepath.Join(dir, "authorized_keys")
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // people keep this file in all sorts of places
	}
	old, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	keys := rekey(old, tag, lines)
	if bytes.Equal(old, keys) {
		return nil
	}
	if made := os.MkdirAll(dir, 0o700); made != nil {
		return made
	}
	if err != nil { // it does not exist yet
		return disk.WriteFile(path, keys, 0o600)
	}
	return disk.Rewrite(path, keys)
}

func doorKey(pub ed25519.PublicKey) string {
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(string(ssh.MarshalAuthorizedKey(key)), "ssh-ed25519 "))
}

// sshServers guesses where the ssh server of this machine listens.
func sshServers() []string {
	var out []string
	add := func(host, port string) {
		if at := net.JoinHostPort(host, port); port != "" && !slices.Contains(out, at) {
			out = append(out, at)
		}
	}
	if f := strings.Fields(os.Getenv("SSH_CONNECTION")); len(f) == 4 {
		add(f[2], f[3]) // where the person at the keyboard came in
	}
	if os.Getenv("SYNONYM_SSH_DIR") != "" {
		return out // tests have a server of their own, or none
	}
	files, _ := filepath.Glob("/etc/ssh/sshd_config.d/*.conf")
	for _, path := range append(files, "/etc/ssh/sshd_config") {
		data, _ := os.ReadFile(path)
		for line := range strings.Lines(string(data)) {
			if f := strings.Fields(line); len(f) == 2 && strings.EqualFold(f[0], "port") {
				add("127.0.0.1", f[1])
			}
		}
	}
	add("127.0.0.1", strconv.Itoa(sshPort))
	return out
}

// answersAsSSH reports whether an ssh server listens there.
func answersAsSSH(ctx context.Context, addr string) bool {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(3 * time.Second))
	banner := make([]byte, 4)
	_, err = io.ReadFull(conn, banner)
	return err == nil && string(banner) == "SSH-"
}

// SSHServer returns the address of the ssh server on this machine, or "" if there
// is none that others could use.
func SSHServer(ctx context.Context) string {
	if runtime.GOOS == "windows" && os.Getenv("SYNONYM_SSH_DIR") == "" {
		return "" // there would be no Unix shell at the other end
	}
	for _, at := range sshServers() {
		if answersAsSSH(ctx, at) {
			return at
		}
	}
	return ""
}

// TrySSH opens the door for an offer, if it should have one, and knocks at it. The
// result says how others can use the ssh server at that address. If the door does
// not open, the error says why, and the rest of the result is still good.
func (o *Offer) TrySSH(ctx context.Context, at string) (*SSH, error) {
	u, err := login()
	if err != nil {
		return nil, err
	}
	self, err := Self()
	if err != nil {
		return nil, err
	}
	_, port, _ := net.SplitHostPort(at)
	out := &SSH{User: u.Username}
	if out.Port, err = strconv.Atoi(port); err != nil {
		return nil, err
	}
	opened := self.updateDoors()
	conn, host, err := knock(ctx, at, out.User, o.key(), nil)
	if err == nil {
		tc := tls.Client(conn, self.config(mustBe(self.ID), protoPair))
		err = handshake(ctx, tc)
		tc.Close()
	}
	if host == nil { // nobody else will get further than this
		return nil, err
	}
	sum := sha256.Sum256(host.Marshal())
	out.Host = sum[:hostSize:hostSize]
	if !o.Door {
		return out, nil
	}
	if opened != nil {
		return out, opened
	}
	out.Door = err == nil
	return out, err
}

// key logs in through the door that belongs to the code.
func (o *Offer) key() ed25519.PrivateKey {
	return ed25519.NewKeyFromSeed(derive(o.Seed, "door"))
}

var (
	errClosed = errors.New("the ssh server does not accept the key")
	errSilent = errors.New("no answer")
	errOther  = errors.New("another ssh server answers there")
)

// knock logs in to an ssh server with a key that opens a door there. It returns
// the connection to the synonym behind it and the host key of the server. If
// expected is the beginning of the host key's hash, a refusal by another server is
// told apart from one by the right server.
func knock(ctx context.Context, addr, user string, key ed25519.PrivateKey, expected []byte) (_ net.Conn, host ssh.PublicKey, err error) {
	signer, err := ssh.NewSignerFromSigner(key)
	if err != nil {
		return nil, nil, err
	}
	d := net.Dialer{Timeout: 5 * time.Second}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, nil, dialError(err)
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer func() {
		if !stop() && err == nil {
			err = ctx.Err()
		}
		if err != nil {
			raw.Close()
		}
	}()
	raw.SetDeadline(time.Now().Add(20 * time.Second))
	// This connection is only the way to the door. Who is behind it is settled by
	// the TLS connection inside, as it is on port 7420.
	config := sshConfig(func(k ssh.PublicKey) error {
		host = k
		return nil
	})
	config.User, config.Auth = user, []ssh.AuthMethod{ssh.PublicKeys(signer)}
	c, channels, requests, err := ssh.NewClientConn(raw, addr, config)
	if err != nil {
		if strings.Contains(err.Error(), "unable to authenticate") {
			err = errClosed
			if !startsLike(host, expected) {
				err = errOther
			}
		}
		return nil, host, err
	}
	client := ssh.NewClient(c, channels, requests)
	session, err := client.NewSession()
	if err != nil {
		return nil, host, err
	}
	conn := &doorConn{Conn: raw, client: client, session: session}
	session.Stderr = &conn.said
	if conn.in, err = session.StdinPipe(); err != nil {
		return nil, host, err
	}
	out, err := session.StdoutPipe()
	if err != nil {
		return nil, host, err
	}
	conn.out = bufio.NewReaderSize(out, 32<<10)
	// The server runs what belongs to the door, whatever is asked for here.
	if err := session.Start("synonym"); err != nil {
		return nil, host, err
	}
	if err := wire.SkipToGreeting(conn.out); err != nil {
		session.Wait() // so that all it said has arrived
		if said := conn.said.String(); said != "" {
			err = errors.New(said)
		}
		return nil, host, err
	}
	raw.SetDeadline(time.Time{})
	return conn, host, nil
}

func sshConfig(see func(host ssh.PublicKey) error) *ssh.ClientConfig {
	// The same kind of host key every time, whatever else the server has.
	algorithms := slices.DeleteFunc(ssh.SupportedAlgorithms().HostKeys, func(a string) bool { return a == ssh.KeyAlgoED25519 })
	return &ssh.ClientConfig{
		ClientVersion:     "SSH-2.0-synonym",
		HostKeyAlgorithms: append([]string{ssh.KeyAlgoED25519}, algorithms...),
		HostKeyCallback:   func(_ string, _ net.Addr, k ssh.PublicKey) error { return see(k) },
	}
}

// startsLike compares a host key with the beginning of a hash, as it is in codes.
func startsLike(host ssh.PublicKey, hash []byte) bool {
	sum := sha256.Sum256(host.Marshal())
	return bytes.HasPrefix(sum[:], hash)
}

// Leads reports whether the ssh server in the code is the one that answers at addr.
// It goes by the host key and does not log in.
func (s *SSH) Leads(ctx context.Context, addr string) bool {
	d := net.Dialer{}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	same := false
	ssh.NewClientConn(conn, addr, sshConfig(func(k ssh.PublicKey) error {
		same = startsLike(k, s.Host)
		return errors.New("that is all")
	}))
	return same
}

// dialError leaves out what the caller says anyway.
func dialError(err error) error {
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errSilent
	}
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return op.Err
	}
	return err
}

// doorConn is a connection through a door. Deadlines apply to the connection
// below, which carries nothing else.
type doorConn struct {
	net.Conn
	client  *ssh.Client
	session *ssh.Session
	in      io.WriteCloser
	out     *bufio.Reader
	said    said
}

func (c *doorConn) Read(p []byte) (int, error)  { return c.out.Read(p) }
func (c *doorConn) Write(p []byte) (int, error) { return c.in.Write(p) }

func (c *doorConn) Close() error {
	c.session.Close()
	return c.client.Close()
}

// said keeps the beginning of the error output of the program behind a door.
type said struct {
	mu  sync.Mutex
	buf []byte
}

func (s *said) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf = append(s.buf, p[:min(len(p), 1<<10-len(s.buf))]...)
	return len(p), nil
}

func (s *said) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.TrimSpace(clean(string(s.buf)))
}

// AnswerDoor deals with one machine that came through a door. The connection is
// the input and output of this process.
func AnswerDoor(ctx context.Context, conn net.Conn, gone func()) error {
	// On a Mac, programs started by the ssh server cannot see all folders.
	// Better say so while the code is being made than when it is used.
	o := currentOffer()
	if o != nil {
		if _, err := os.ReadDir(o.Folder); err != nil {
			return fmt.Errorf("ssh does not give access to the folder: %w", err)
		}
	}
	self, err := Self()
	if err != nil {
		return err
	}
	if o == nil {
		// If syn pair was killed, the door for its code may still be there.
		self.updateDoors()
	}
	if _, err := io.WriteString(conn, wire.Greeting); err != nil {
		return err
	}
	tc, who := self.meet(ctx, conn, true)
	if tc == nil {
		return nil
	}
	return engine.Serve(ctx, tc, engine.ServeOptions{Resolve: allowed(who.Device), Gone: gone})
}

// doorTarget writes down where a door is, the way ssh does it.
func doorTarget(user, addr string, port int) string {
	u := url.URL{Scheme: "ssh", User: url.User(user), Host: net.JoinHostPort(addr, strconv.Itoa(port))}
	if port == sshPort {
		u.Host = strings.TrimSuffix(u.Host, ":"+strconv.Itoa(sshPort))
	}
	return u.String()
}

// passDoor connects to the synonym behind a door.
func passDoor(ctx context.Context, target string, key ed25519.PrivateKey, expected []byte, config *tls.Config) (*tls.Conn, error) {
	u, err := url.Parse(target)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = strconv.Itoa(sshPort)
	}
	conn, _, err := knock(ctx, net.JoinHostPort(u.Hostname(), port), u.User.Username(), key, expected)
	if err != nil {
		return nil, err
	}
	tc := tls.Client(conn, config)
	if err := handshake(ctx, tc); err != nil {
		tc.Close()
		return nil, err
	}
	return tc, nil
}
