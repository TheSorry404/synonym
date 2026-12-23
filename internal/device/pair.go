package device

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/schollz/pake/v3"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/replica"
)

// CodeLife is how long a pairing code can be used.
const CodeLife = 10 * time.Minute

// Offer is a folder waiting for another machine to join. It is a file, so the
// command that shows the code and the server that answers can be different
// processes.
type Offer struct {
	Seed    []byte    `json:"seed"`
	Code    string    `json:"code"` // the short one
	Folder  string    `json:"folder"`
	Run     bool      `json:"run"`
	Door    bool      `json:"door,omitempty"` // the long code can log in with ssh
	Expires time.Time `json:"expires"`
}

// Outcome says how an offer ended.
type Outcome struct {
	Code string `json:"code"`
	Name string `json:"name,omitempty"` // the machine that joined
	From string `json:"from,omitempty"` // its address
	Via  string `json:"via,omitempty"`  // how it came in: ViaDoor, ViaLogin or directly
	Why  string `json:"why,omitempty"`  // why it failed
}

// Ways to come in other than over TCP.
const (
	ViaDoor  = "door"
	ViaLogin = "login"
)

// NewOffer makes a folder available under a fresh code.
func NewOffer(folder string, run, door bool) (*Offer, error) {
	path, err := homeFile("offer.json")
	if err != nil {
		return nil, err
	}
	seed := make([]byte, seedSize)
	rand.Read(seed)
	o := &Offer{Seed: seed, Code: shortCode(seed), Folder: folder, Run: run, Door: door, Expires: time.Now().Add(CodeLife)}
	data, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	return o, alone(path, func() error { return disk.WriteFile(path, data, 0o600) })
}

// ID names the offer without giving anything away to a machine that does not know
// the code.
func (o *Offer) ID() string { return ClaimID(o.Seed) }

// MadeHere reports whether a long code is waiting to be used on this machine.
func MadeHere(in *Invite) bool {
	o := currentOffer()
	return o != nil && o.ID() == ClaimID(in.Seed)
}

// Withdraw ends the offer if nobody has used it.
func (o *Offer) Withdraw() { takeOffer(o.ID()) }

// Wait blocks until someone tried the code or it expired.
func (o *Offer) Wait(ctx context.Context) (*Outcome, error) {
	path, err := homeFile("offer-result.json")
	if err != nil {
		return nil, err
	}
	for {
		var out Outcome
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &out) == nil && out.Code == o.Code {
			disk.Remove(path)
			return &out, nil
		}
		if time.Now().After(o.Expires) {
			o.Withdraw()
			return &Outcome{Code: o.Code, Why: "the code expired"}, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func currentOffer() *Offer {
	path, err := homeFile("offer.json")
	if err != nil {
		return nil
	}
	var o Offer
	data, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(data, &o) != nil || time.Now().After(o.Expires) {
		return nil
	}
	return &o
}

// takeOffer removes the offer with this ID, or any if it is "", and returns it.
// Only one caller can get it, so two attempts at the same moment do not get two
// guesses.
func takeOffer(id string) (o *Offer) {
	path, err := homeFile("offer.json")
	if err != nil {
		return nil
	}
	alone(path, func() error {
		if cur := currentOffer(); cur != nil && (id == "" || cur.ID() == id) && disk.Remove(path) == nil {
			o = cur
		}
		return nil
	})
	return o
}

func (o *Offer) finish(out Outcome) {
	out.Code = o.Code
	if path, err := homeFile("offer-result.json"); err == nil {
		data, _ := json.Marshal(out)
		disk.WriteFile(path, data, 0o600)
	}
}

type hello struct {
	Name  string `json:"name"`
	Pake  []byte `json:"pake"`
	Offer string `json:"offer,omitempty"` // which one is meant; short codes do not tell
}

type answer struct {
	Error   string `json:"error,omitempty"`
	Gone    bool   `json:"gone,omitempty"` // no such offer, so the code was not tried
	Pake    []byte `json:"pake,omitempty"`
	Confirm []byte `json:"confirm,omitempty"`
}

type accept struct {
	Confirm []byte `json:"confirm"`
}

type welcomed struct {
	Name string `json:"name"`
	Path string `json:"path"`
	Run  bool   `json:"run"`
}

// exchange starts a password-authenticated key exchange. Both device keys, as
// each side sees them in the TLS handshake, go into the result: with someone in
// the middle the two sides would see different keys and never agree.
func exchange(code string, role int, joiner, host string) (*pake.Pake, error) {
	secret := sha256.Sum256([]byte("synonym pairing code " + code))
	return pake.InitCurveWithIdentities(secret[:], role, "p256", []byte(joiner), []byte(host))
}

func proof(key []byte, who string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("synonym pairing " + who))
	return m.Sum(nil)
}

// ErrWrongCode means the two sides did not have the same code.
var ErrWrongCode = errors.New("the code is wrong. It is now void; run \"syn pair\" there again for a new one")

// welcome is the waiting side of a pairing. A machine that came through a door gets
// one of its own.
func (self *Identity) welcome(conn *tls.Conn, door bool) {
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, out := json.NewDecoder(io.LimitReader(conn, 64<<10)), json.NewEncoder(conn)
	var hi hello
	if in.Decode(&hi) != nil {
		return
	}
	// From here on the code is used up, whatever happens.
	o := takeOffer(hi.Offer)
	if o == nil {
		out.Encode(answer{Gone: true, Error: "this machine is not waiting for anyone. Codes work once and for ten minutes; run \"syn pair\" there for a new one"})
		return
	}
	from, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	res := Outcome{Name: clean(hi.Name), From: from, Why: "the connection was lost"}
	if door {
		res.Via = ViaDoor
	}
	defer func() { o.finish(res) }()

	cert := conn.ConnectionState().PeerCertificates[0]
	peer := idOf(cert)
	p, err := exchange(o.Code, 1, peer, self.ID)
	if err == nil {
		err = p.Update(hi.Pake)
	}
	var key []byte
	if err == nil {
		key, err = p.SessionKey()
	}
	if err != nil {
		res.Why = "a damaged pairing attempt"
		out.Encode(answer{Error: "damaged pairing attempt"})
		return
	}
	if out.Encode(answer{Pake: p.Bytes(), Confirm: proof(key, "host")}) != nil {
		return
	}
	var ok accept
	if in.Decode(&ok) != nil || !hmac.Equal(ok.Confirm, proof(key, "joiner")) {
		res.Why = "wrong code"
		return
	}
	g := Grant{Device: peer, Name: res.Name, Folder: o.Folder, Run: o.Run, Since: time.Now().UTC()}
	if key, ok := cert.PublicKey.(ed25519.PublicKey); ok && door {
		g.Door = doorKey(key)
	}
	err = addGrant(g)
	// The code is used up, and this machine may have had another door before.
	if shut := self.updateDoors(); err == nil && door {
		err = shut
	}
	if err != nil {
		res.Why = err.Error()
		return
	}
	if out.Encode(welcomed{Name: engine.MachineName(), Path: o.Folder, Run: o.Run}) == nil {
		res.Why = ""
	}
}

// ClaimID names an offer without giving anything away to a machine that does not
// know it, and ClaimProof is what only the machine that made the offer can answer.
func ClaimID(seed []byte) string    { return hex.EncodeToString(derive(seed, "claim")) }
func ClaimProof(seed []byte) []byte { return derive(seed, "claim proof") }

// Claim uses an offer on behalf of a machine that has logged in here with ssh. It
// can do anything here already, so all it needs to know is the folder.
func Claim(id, name string) (folder string, proof []byte, err error) {
	o := takeOffer(id)
	if o == nil || id == "" {
		return "", nil, ErrUsed
	}
	UpdateDoors()
	from, _, _ := strings.Cut(os.Getenv("SSH_CONNECTION"), " ")
	o.finish(Outcome{Name: clean(name), From: from, Via: ViaLogin})
	return o.Folder, ClaimProof(o.Seed), nil
}

// Join uses a short code shown by the machine at addr. The link it returns leads
// to the folder offered there.
func Join(ctx context.Context, addr, code string) (*replica.Link, error) {
	self, err := Self()
	if err != nil {
		return nil, err
	}
	link, err := self.join(ctx, addr, code)
	var out *outOfReach
	if errors.As(err, &out) {
		return nil, unreachable(addr, out.error)
	}
	return link, err
}

// outOfReach means that there was not even a connection.
type outOfReach struct{ error }

func (self *Identity) join(ctx context.Context, addr, code string) (*replica.Link, error) {
	conn, err := dialTLS(ctx, addr, self.config(nil, protoPair))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &outOfReach{dialError(err)}
	}
	return self.pair(ctx, conn, addr, code, "")
}

// pair is the joining side of a pairing. It closes the connection.
func (self *Identity) pair(ctx context.Context, conn *tls.Conn, target, code, id string) (*replica.Link, error) {
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, out := json.NewDecoder(io.LimitReader(conn, 64<<10)), json.NewEncoder(conn)

	host := idOf(conn.ConnectionState().PeerCertificates[0])
	if host == self.ID {
		return nil, &outOfReach{errors.New("this is the address of this machine itself")}
	}
	p, err := exchange(code, 0, self.ID, host)
	if err != nil {
		return nil, err
	}
	if err := out.Encode(hello{engine.MachineName(), p.Bytes(), id}); err != nil {
		return nil, err
	}
	var ans answer
	if err := in.Decode(&ans); err != nil {
		return nil, fmt.Errorf("the other side hung up: %w", err)
	}
	if ans.Gone && id != "" {
		return nil, ErrUsed
	}
	if ans.Error != "" {
		return nil, errors.New(clean(ans.Error))
	}
	if err := p.Update(ans.Pake); err != nil {
		return nil, err
	}
	key, err := p.SessionKey()
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(ans.Confirm, proof(key, "host")) {
		return nil, ErrWrongCode
	}
	if err := out.Encode(accept{proof(key, "joiner")}); err != nil {
		return nil, err
	}
	var w welcomed
	if err := in.Decode(&w); err != nil {
		return nil, fmt.Errorf("the other side hung up: %w", err)
	}
	return &replica.Link{Kind: "device", Target: target, Device: host, Name: clean(w.Name), Path: w.Path}, nil
}

// ErrUsed means that the machine that made a code does not accept it any more.
var ErrUsed = errors.New("this code does not work any more. A code works once and for ten minutes. For a new one, run syn pair there again")

// Accept uses a long code. It looks for the machine that made it at all addresses,
// first through its ssh server, because that needs no other open port and nothing
// that keeps running there, and then directly.
func Accept(ctx context.Context, in *Invite) (*replica.Link, error) {
	self, err := Self()
	if err != nil {
		return nil, err
	}
	return self.accept(ctx, in)
}

func (self *Identity) accept(ctx context.Context, in *Invite) (*replica.Link, error) {
	config := self.config(nil, protoPair)
	var through map[string]error
	if in.SSH != nil && in.SSH.Door {
		key := ed25519.NewKeyFromSeed(derive(in.Seed, "door"))
		places := map[string]string{}
		for _, addr := range in.Addrs {
			places[addr] = doorTarget(in.SSH.User, addr, in.SSH.Port)
		}
		link, failed := self.use(ctx, in, places, func(ctx context.Context, place string) (*tls.Conn, error) {
			return passDoor(ctx, place, key, in.SSH.Host, config)
		})
		if link != nil {
			link.HostKey = hex.EncodeToString(in.SSH.Host)
			return link, nil
		}
		through = failed
	}
	var direct map[string]error
	if !used(through) {
		places := map[string]string{}
		for _, addr := range in.Addrs {
			places[addr] = net.JoinHostPort(addr, strconv.Itoa(in.Port))
		}
		link, failed := self.use(ctx, in, places, func(ctx context.Context, place string) (*tls.Conn, error) {
			return dialTLS(ctx, place, config)
		})
		if link != nil {
			return link, nil
		}
		direct = failed
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, in.noWay(through, direct)
}

// used reports whether the machine that made a code has said that it is no longer
// good.
func used(failed map[string]error) bool {
	for _, err := range failed {
		if errors.Is(err, ErrUsed) {
			return true
		}
	}
	return false
}

// use connects to a machine at all of its addresses and uses the code on the first
// connection. Only if that fails, it goes on with the next one: several addresses
// often lead to the same machine, and that takes a code only once.
func (self *Identity) use(ctx context.Context, in *Invite, places map[string]string, connect func(context.Context, string) (*tls.Conn, error)) (link *replica.Link, failed map[string]error) {
	failed = map[string]error{}
	addr := map[string]string{}
	var all []string
	for _, a := range in.Addrs {
		if addr[places[a]] == "" {
			addr[places[a]] = a
			all = append(all, places[a])
		}
	}
	each(ctx, all, 0, connect, func(place string, conn *tls.Conn, err error) bool {
		switch {
		case err == nil:
			link, err = self.pair(ctx, conn, place, shortCode(in.Seed), ClaimID(in.Seed))
		case errors.Is(err, errClosed):
			err = ErrUsed // the door was open when the code was made
		default:
			err = &outOfReach{dialError(err)}
		}
		failed[addr[place]] = err
		return err == nil
	})
	if link != nil {
		link.Also = slices.DeleteFunc(all, func(place string) bool { return place == link.Target })
	}
	return link, failed
}

// each connects to several places at once and passes on what becomes of that, one
// by one, until take returns true. The places after the first one have to wait for
// a moment or until the first one has failed.
func each(ctx context.Context, places []string, wait time.Duration, connect func(context.Context, string) (*tls.Conn, error), take func(string, *tls.Conn, error) bool) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type result struct {
		place string
		conn  *tls.Conn
		err   error
	}
	results := make(chan result, len(places))
	early := make(chan struct{})
	for i, place := range places {
		go func() {
			if i > 0 && wait > 0 {
				select {
				case <-time.After(wait):
				case <-early:
				case <-ctx.Done():
				}
			}
			conn, err := connect(ctx, place)
			if i == 0 {
				close(early)
			}
			results <- result{place, conn, err}
		}()
	}
	done := false
	for range places {
		r := <-results
		if !done {
			if done = take(r.place, r.conn, r.err); done {
				cancel()
			}
		} else if r.err == nil {
			r.conn.Close()
		}
	}
}

// noWay explains why a long code did not lead anywhere.
func (in *Invite) noWay(through, direct map[string]error) error {
	if used(through) || used(direct) {
		return ErrUsed
	}
	var lines []string
	for _, addr := range in.Addrs {
		line := "  " + addr
		for _, way := range []struct {
			name string
			err  error
		}{{"ssh", through[addr]}, {fmt.Sprintf("port %d", in.Port), direct[addr]}} {
			var out *outOfReach
			if way.err != nil && !errors.As(way.err, &out) {
				return way.err // synonym itself answered
			}
			if way.err != nil {
				line += fmt.Sprintf("  %s: %v", way.name, way.err)
			}
		}
		lines = append(lines, line)
	}
	msg := "cannot get to the machine that made this code:\n" + strings.Join(lines, "\n") + "\n"
	switch {
	case through != nil:
		msg += fmt.Sprintf("From here, neither its ssh server nor TCP port %d can be reached. Let one of them through its firewall, which cloud providers call a security group.", in.Port)
	case in.SSH != nil:
		msg += fmt.Sprintf("Its ssh server does not let this machine in, and TCP port %d is closed. To open that, change its firewall, which cloud providers call a security group.", in.Port)
	default:
		msg += fmt.Sprintf("It has no ssh server, so TCP port %d has to be open in its firewall, which cloud providers call a security group.", in.Port)
	}
	return errors.New(msg + "\nIf that machine is behind a router and can reach this one, do it the other way round: syn pair here, syn join there.")
}

// unreachable adds what is usually the matter when nobody answers.
func unreachable(addr string, err error) error {
	host, port, bad := net.SplitHostPort(addr)
	if bad != nil {
		host, port = addr, strconv.Itoa(DefaultPort)
	}
	hint := fmt.Sprintf("Is \"syn pair\" still waiting there, and does its firewall let TCP port %s through?", port)
	if Private(host) {
		hint += fmt.Sprintf("\n%s only works on the same network. From anywhere else, use the long code that syn pair shows.", host)
	}
	return fmt.Errorf("cannot reach %s: %w\n%s", addr, err, hint)
}

// clean keeps a name from another machine from playing tricks on a terminal.
func clean(s string) string {
	out := []rune{}
	for _, c := range s {
		if c >= ' ' && c != 0x7f && (c < 0x80 || c > 0x9f) && len(out) < 300 {
			out = append(out, c)
		}
	}
	return string(out)
}
