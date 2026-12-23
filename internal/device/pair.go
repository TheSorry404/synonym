package device

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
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
	Code    string    `json:"code"`
	Folder  string    `json:"folder"`
	Run     bool      `json:"run"`
	Expires time.Time `json:"expires"`
}

// Outcome says how an offer ended.
type Outcome struct {
	Code string `json:"code"`
	Name string `json:"name,omitempty"` // the machine that joined
	From string `json:"from,omitempty"` // its address
	Why  string `json:"why,omitempty"`  // why it failed
}

// NewOffer makes a folder available under a fresh code.
func NewOffer(folder string, run bool) (*Offer, error) {
	path, err := homeFile("offer.json")
	if err != nil {
		return nil, err
	}
	o := &Offer{Code: newCode(), Folder: folder, Run: run, Expires: time.Now().Add(CodeLife)}
	data, err := json.Marshal(o)
	if err != nil {
		return nil, err
	}
	return o, disk.WriteFile(path, data, 0o600)
}

// Withdraw ends the offer if nobody has used it.
func (o *Offer) Withdraw() {
	if cur := currentOffer(); cur != nil && cur.Code == o.Code {
		takeOffer(o.Code)
	}
}

// Wait blocks until someone tried the code or it expired.
func (o *Offer) Wait(ctx context.Context) (*Outcome, error) {
	path, err := homeFile("offer-result.json")
	if err != nil {
		return nil, err
	}
	for {
		var out Outcome
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &out) == nil && out.Code == o.Code {
			os.Remove(path)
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

// takeOffer removes the offer. Only one caller can succeed, so two attempts at
// the same moment do not get two guesses.
func takeOffer(code string) *Offer {
	path, err := homeFile("offer.json")
	if err != nil {
		return nil
	}
	taken := path + "." + replica.RandomID()
	if os.Rename(path, taken) != nil {
		return nil
	}
	defer os.Remove(taken)
	var o Offer
	data, err := os.ReadFile(taken)
	if err != nil || json.Unmarshal(data, &o) != nil || time.Now().After(o.Expires) || code != "" && o.Code != code {
		return nil
	}
	return &o
}

func (o *Offer) finish(out Outcome) {
	out.Code = o.Code
	if path, err := homeFile("offer-result.json"); err == nil {
		data, _ := json.Marshal(out)
		disk.WriteFile(path, data, 0o600)
	}
}

type hello struct {
	Name string `json:"name"`
	Pake []byte `json:"pake"`
}

type answer struct {
	Error   string `json:"error,omitempty"`
	Pake    []byte `json:"pake,omitempty"`
	Confirm []byte `json:"confirm,omitempty"`
}

type accept struct {
	Confirm []byte `json:"confirm"`
}

type welcome struct {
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

// welcomeJoiner is the waiting side of a pairing.
func welcomeJoiner(conn *tls.Conn, self *Identity) {
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, out := json.NewDecoder(io.LimitReader(conn, 64<<10)), json.NewEncoder(conn)
	var hi hello
	if in.Decode(&hi) != nil {
		return
	}
	// From here on the code is used up, whatever happens.
	o := takeOffer("")
	if o == nil {
		out.Encode(answer{Error: "this machine is not waiting for anyone. Codes work once and for ten minutes; run \"syn pair\" there for a new one"})
		return
	}
	from, _, _ := net.SplitHostPort(conn.RemoteAddr().String())
	res := Outcome{Name: clean(hi.Name), From: from, Why: "the connection was lost"}
	defer func() { o.finish(res) }()

	peer := idOf(conn.ConnectionState().PeerCertificates[0])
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
	if err := addGrant(Grant{Device: peer, Name: res.Name, Folder: o.Folder, Run: o.Run, Since: time.Now().UTC()}); err != nil {
		res.Why = err.Error()
		return
	}
	if out.Encode(welcome{Name: engine.MachineName(), Path: o.Folder, Run: o.Run}) == nil {
		res.Why = ""
	}
}

// Join uses a code shown by the machine at addr. The link it returns leads to
// the folder offered there.
func Join(ctx context.Context, addr, code string) (*replica.Link, error) {
	self, err := Self()
	if err != nil {
		return nil, err
	}
	return self.join(ctx, addr, code)
}

func (self *Identity) join(ctx context.Context, addr, code string) (*replica.Link, error) {
	conn, err := dialTLS(ctx, addr, self.config(nil, protoPair))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, unreachable(addr, err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	in, out := json.NewDecoder(io.LimitReader(conn, 64<<10)), json.NewEncoder(conn)

	host := idOf(conn.ConnectionState().PeerCertificates[0])
	p, err := exchange(code, 0, self.ID, host)
	if err != nil {
		return nil, err
	}
	if err := out.Encode(hello{engine.MachineName(), p.Bytes()}); err != nil {
		return nil, err
	}
	var ans answer
	if err := in.Decode(&ans); err != nil {
		return nil, fmt.Errorf("the other side hung up: %w", err)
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
	var w welcome
	if err := in.Decode(&w); err != nil {
		return nil, fmt.Errorf("the other side hung up: %w", err)
	}
	return &replica.Link{Kind: "device", Target: addr, Device: host, Name: clean(w.Name), Path: w.Path}, nil
}

// unreachable adds what is usually the matter when nobody answers.
func unreachable(addr string, err error) error {
	host, port, bad := net.SplitHostPort(addr)
	if bad != nil {
		host, port = addr, strconv.Itoa(DefaultPort)
	}
	hint := fmt.Sprintf("Is \"syn pair\" still waiting there, and does its firewall let TCP port %s through?", port)
	if Private(host) {
		hint += fmt.Sprintf("\n%s only works on the same network. From anywhere else, use the public name or address of that machine.", host)
	}
	return fmt.Errorf("cannot reach %s: %w\n%s\nIf you can log in there with ssh, you need neither a code nor an open port: syn help link", addr, err, hint)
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
