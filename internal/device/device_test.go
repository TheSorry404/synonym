package device

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/replica"
)

func init() { disk.Relaxed = true }

func TestCodes(t *testing.T) {
	if len(words) != 256 || !sort.StringsAreSorted(words) {
		t.Errorf("%d words, sorted: %v", len(words), sort.StringsAreSorted(words))
	}
	seen := map[string]bool{}
	for _, w := range words {
		if seen[w] {
			t.Errorf("%s is there twice", w)
		}
		seen[w] = true
	}
	for i := range 200 {
		c := shortCode(bytes.Repeat([]byte{byte(i)}, seedSize))
		if got, _, ok := ParseCode(c); !ok || got != c || seen[c] {
			t.Fatalf("%q does not parse, or is there twice", c)
		}
		seen[c] = true
	}
	if code, number, ok := ParseCode("  17 Tiger  PIANO "); !ok || code != "17-tiger-piano" || number != "17" {
		t.Errorf("got %q %q %v", code, number, ok)
	}
	for _, bad := range []string{"", "tiger-piano", "7-tiger", "7-tiger-piano-x", "0-a-b", "100-a-b", "7-tig3r-piano", "203.0.113.7"} {
		if _, _, ok := ParseCode(bad); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

// machine switches this process to the state of another machine.
func machine(t *testing.T, home string) {
	t.Helper()
	os.Setenv("SYNONYM_HOME", home)
	os.Setenv("SYNONYM_NAME", filepath.Base(home))
	os.Setenv("SYNONYM_SSH_DIR", home+"-ssh") // hands off the real one
}

type world struct {
	t                   *testing.T
	host, guest, folder string
	addr                string
}

// newWorld starts a server on a machine called host.
func newWorld(t *testing.T) *world {
	dir := t.TempDir()
	w := &world{t: t, host: filepath.Join(dir, "host"), guest: filepath.Join(dir, "guest"), folder: filepath.Join(dir, "project")}
	os.Mkdir(w.folder, 0o755)
	os.WriteFile(filepath.Join(w.folder, "hello.txt"), []byte("hi"), 0o644)
	w.folder, _ = filepath.EvalSymlinks(w.folder)
	old, oldName := os.Getenv("SYNONYM_HOME"), os.Getenv("SYNONYM_NAME")
	machine(t, w.host)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Listen(ctx, 0, func(string) {}) }()
	for w.addr == "" {
		select {
		case err := <-done:
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
		if st := Running(); st != nil {
			w.addr = net.JoinHostPort("127.0.0.1", strconv.Itoa(st.Port))
		}
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		os.Setenv("SYNONYM_HOME", old)
		os.Setenv("SYNONYM_NAME", oldName)
	})
	return w
}

func (w *world) offer(run bool) *Offer {
	w.t.Helper()
	o, err := NewOffer(w.folder, run, false)
	if err != nil {
		w.t.Fatal(err)
	}
	return o
}

// join pairs as the guest. The server answers with the host's state, so the
// guest's key has to be loaded before switching back.
func (w *world) join(addr, code string) (*replica.Link, error) {
	w.t.Helper()
	guest := w.identity(w.guest)
	return guest.join(context.Background(), addr, code)
}

func (w *world) identity(home string) *Identity {
	machine(w.t, home)
	defer machine(w.t, w.host)
	id, err := Self()
	if err != nil {
		w.t.Fatal(err)
	}
	return id
}

func (w *world) open(id *Identity, link *replica.Link, path string) (*engine.Session, error) {
	conn, err := id.dial(context.Background(), link)
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(w.t.TempDir(), "copy")
	os.Mkdir(dir, 0o755)
	here, err := replica.Create(dir)
	if err != nil {
		w.t.Fatal(err)
	}
	return engine.Connect(context.Background(), conn, here, path, false)
}

func TestPairing(t *testing.T) {
	w := newWorld(t)
	o := w.offer(false)
	link, err := w.join(w.addr, o.Code)
	if err != nil {
		t.Fatal(err)
	}
	if link.Path != w.folder || link.Name != "host" || link.Device != w.identity(w.host).ID {
		t.Errorf("link: %+v", link)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := o.Wait(ctx); err != nil || out.Why != "" || out.From != "127.0.0.1" {
		t.Errorf("outcome: %+v, %v", out, err)
	}

	guest := w.identity(w.guest)
	s, err := w.open(guest, link, link.Path)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.Compare(ctx, nil)
	if err != nil || len(c.Plan.ToOurs) != 1 {
		t.Fatalf("compare: %+v, %v", c, err)
	}
	if _, err := s.Sync(ctx, c, nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(s.Here.Root, "hello.txt")); string(data) != "hi" {
		t.Errorf("the file did not arrive: %q", data)
	}
	if _, err := s.Run(nil, nil, false, false, nil); err == nil || !strings.Contains(err.Error(), "--allow-run") {
		t.Errorf("tasks ran without permission: %v", err)
	}
	s.Close()

	// Only the folder that was offered can be opened.
	for _, path := range []string{filepath.Dir(w.folder), w.host, w.folder + "/..", "", "~"} {
		if s, err := w.open(guest, link, path); err == nil {
			s.Close()
			t.Errorf("could open %q", path)
		}
	}
	// A machine that never paired gets nowhere.
	if s, err := w.open(w.identity(filepath.Join(t.TempDir(), "stranger")), link, link.Path); err == nil {
		s.Close()
		t.Error("a stranger got in")
	} else if !strings.Contains(err.Error(), "may not sync with host any more") {
		t.Error(err)
	}
	// Someone else at the address is not trusted either.
	fake := *link
	fake.Device = strings.Repeat("ab", 32)
	if _, err := guest.dial(ctx, &fake); !errors.Is(err, ErrStranger) {
		t.Errorf("got %v", err)
	}
	// Taking the permission back works at once.
	if gone, err := Revoke(w.folder); err != nil || len(gone) != 1 {
		t.Errorf("revoked %v, %v", gone, err)
	}
	if s, err := w.open(guest, link, link.Path); err == nil {
		s.Close()
		t.Error("still in after being revoked")
	}
}

func TestUnreachable(t *testing.T) {
	for addr, want := range map[string]string{
		"example.com":        "TCP port 7420 through?",
		"203.0.113.7:8000":   "TCP port 8000 through?",
		"172.16.0.4":         "TCP port 7420 through?\n172.16.0.4 only works on the same network",
		"192.168.1.20:8000":  "TCP port 8000 through?\n192.168.1.20 only works on the same network",
		"[fe80::1%eth0]:800": "TCP port 800 through?",
	} {
		if got := unreachable(addr, errors.New("timeout")).Error(); !strings.Contains(got, "cannot reach "+addr+": timeout\n") || !strings.Contains(got, want) {
			t.Errorf("%s: %s", addr, got)
		}
	}
}

func TestCodeIsUsedUp(t *testing.T) {
	w := newWorld(t)
	o := w.offer(true)
	wrong := "1-acorn-acorn"
	if o.Code == wrong {
		wrong = "1-acorn-actor"
	}
	if _, err := w.join(w.addr, wrong); !errors.Is(err, ErrWrongCode) {
		t.Errorf("wrong code: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if out, err := o.Wait(ctx); err != nil || out.Why != "wrong code" {
		t.Errorf("outcome: %+v, %v", out, err)
	}
	if _, err := w.join(w.addr, o.Code); err == nil || !strings.Contains(err.Error(), "not waiting") {
		t.Errorf("the code still worked after a wrong guess: %v", err)
	}

	o = w.offer(true)
	if _, err := w.join(w.addr, o.Code); err != nil {
		t.Fatal(err)
	}
	if _, err := w.join(w.addr, o.Code); err == nil {
		t.Error("the code worked twice")
	}

	o = w.offer(true)
	o.Withdraw()
	if _, err := w.join(w.addr, o.Code); err == nil {
		t.Error("a withdrawn code worked")
	}

	o = w.offer(true)
	o.Expires = time.Now().Add(-time.Second)
	data, _ := json.Marshal(o)
	path, _ := homeFile("offer.json")
	os.WriteFile(path, data, 0o600)
	if _, err := w.join(w.addr, o.Code); err == nil {
		t.Error("an expired code worked")
	}
	if g, _ := Grants(); len(g) != 1 || !g[0].Run {
		t.Errorf("grants: %+v", g)
	}
}

// TestOneTaker lets many try to take the same offer.
func TestOneTaker(t *testing.T) {
	machine(t, filepath.Join(t.TempDir(), "host"))
	for range 8 {
		o, err := NewOffer("/x", false, false)
		if err != nil {
			t.Fatal(err)
		}
		got := make(chan *Offer)
		for range 6 {
			go func() {
				currentOffer()
				got <- takeOffer("")
			}()
		}
		n := 0
		for range 6 {
			if taken := <-got; taken != nil && taken.Code == o.Code {
				n++
			}
		}
		if n != 1 || currentOffer() != nil {
			t.Fatalf("%d got the offer, and this is left: %v", n, currentOffer())
		}
	}
}

// TestLongCode uses long codes at several addresses, without ssh.
func TestLongCode(t *testing.T) {
	w := newWorld(t)
	_, number, _ := net.SplitHostPort(w.addr)
	port, _ := strconv.Atoi(number)
	guest := w.identity(w.guest)
	ctx := context.Background()
	invite := func(o *Offer) *Invite {
		return &Invite{Seed: o.Seed, Addrs: []string{"localhost", "127.0.0.1"}, Port: port}
	}

	// The two addresses lead to the same machine, and the code works only once.
	for range 5 {
		o := w.offer(false)
		link, err := guest.accept(ctx, invite(o))
		if err != nil {
			t.Fatal(err)
		}
		all := append([]string{link.Target}, link.Also...)
		sort.Strings(all)
		if want := []string{"127.0.0.1:" + number, "localhost:" + number}; !slices.Equal(all, want) || link.HostKey != "" {
			t.Errorf("link: %+v", link)
		}
	}

	// A code that is not the newest one does not harm the newest one.
	old, current := invite(w.offer(false)), w.offer(false)
	if _, err := guest.accept(ctx, old); !errors.Is(err, ErrUsed) {
		t.Errorf("an old code: %v", err)
	}
	link, err := guest.accept(ctx, invite(current))
	if err != nil {
		t.Fatalf("the new code: %v", err)
	}

	// The machine has moved to another place that is known.
	link.Target, link.Also = "127.0.0.1:1", []string{"localhost:1", w.addr}
	conn, err := guest.dial(ctx, link)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()
	if link.Target != w.addr || !slices.Equal(link.Also, []string{"127.0.0.1:1", "localhost:1"}) {
		t.Errorf("the link has become %+v", link)
	}

	// Nobody there.
	in := invite(w.offer(false))
	in.Port = 1
	_, err = guest.accept(ctx, in)
	if err == nil || !strings.Contains(err.Error(), "  127.0.0.1  port 1: ") || !strings.Contains(err.Error(), "TCP port 1 has to be open") {
		t.Errorf("a wrong port: %v", err)
	}
	// It is this machine itself.
	if _, err := w.identity(w.host).accept(ctx, invite(w.offer(false))); err == nil || !strings.Contains(err.Error(), "of this machine itself") {
		t.Errorf("its own code: %v", err)
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := guest.accept(canceled, invite(w.offer(false))); !errors.Is(err, context.Canceled) {
		t.Errorf("after Ctrl-C: %v", err)
	}
}

// TestManInTheMiddle puts a machine between the two that passes everything on.
// It has to use its own key on both sides, and that must break the pairing even
// though both people type the right code.
func TestManInTheMiddle(t *testing.T) {
	w := newWorld(t)
	o := w.offer(true)
	mallory := w.identity(filepath.Join(t.TempDir(), "mallory"))
	ln, err := tls.Listen("tcp", "127.0.0.1:0", mallory.config(nil, protoPair))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var seen bytes.Buffer
	go func() {
		victim, err := ln.Accept()
		if err != nil {
			return
		}
		defer victim.Close()
		if victim.(*tls.Conn).Handshake() != nil {
			return
		}
		onward, err := dialTLS(context.Background(), w.addr, mallory.config(nil, protoPair))
		if err != nil {
			return
		}
		defer onward.Close()
		go func() {
			io.Copy(onward, io.TeeReader(victim, &seen))
			onward.Close()
		}()
		io.Copy(victim, onward)
	}()
	if _, err := w.join(ln.Addr().String(), o.Code); !errors.Is(err, ErrWrongCode) {
		t.Errorf("pairing through a third machine: %v", err)
	}
	if g, _ := Grants(); len(g) != 0 {
		t.Errorf("someone was let in: %+v", g)
	}
	if !strings.Contains(seen.String(), "pake") {
		t.Error("the test did not see the exchange")
	}
}

// TestExchangeKeepsSecrets checks that the first message does not contain the
// password or the private number.
func TestExchangeKeepsSecrets(t *testing.T) {
	p, err := exchange("7-tiger-piano", 0, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	var sent map[string]any
	if err := json.Unmarshal(p.Bytes(), &sent); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"Pw", "Aα", "Zᵤ", "Zᵥ", "K", "Vpwᵤ", "Vpwᵥ", "Upwᵤ", "Upwᵥ", "Aαᵤ", "Aαᵥ"} {
		if v := sent[secret]; v != nil && v != "" {
			t.Errorf("%s is sent: %v", secret, v)
		}
	}
	if sent["Xᵤ"] == nil {
		t.Errorf("nothing useful is sent: %v", sent)
	}
}

func TestGarbage(t *testing.T) {
	w := newWorld(t)
	for _, msg := range []string{"", "GET / HTTP/1.1\r\n\r\n", strings.Repeat("\xff", 5000)} {
		conn, err := net.Dial("tcp", w.addr)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(conn, msg)
		conn.Close()
	}
	id := w.identity(w.guest)
	for _, msg := range []string{"null", `{"pake":"bnVsbA=="}`, `{"pake":"e30="}`, `{"name":"\u001b[31m","pake":""}`, "[" + strings.Repeat("[", 60_000)} {
		o := w.offer(false)
		conn, err := dialTLS(context.Background(), w.addr, id.config(nil, protoPair))
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(conn, msg)
		conn.CloseWrite()
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		io.Copy(io.Discard, conn)
		conn.Close()
		o.Withdraw()
	}
	// The server is still fine.
	if _, err := w.join(w.addr, w.offer(false).Code); err != nil {
		t.Error(err)
	}
}

func TestSearch(t *testing.T) {
	machine(t, filepath.Join(t.TempDir(), "host"))
	self, err := Self()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	probe, err := net.ListenPacket("udp4", ":"+strconv.Itoa(DefaultPort))
	if err != nil {
		t.Skip("the port is in use:", err)
	}
	probe.Close()
	go answerSearches(ctx, DefaultPort, self)
	time.Sleep(100 * time.Millisecond)
	o, err := NewOffer("/x", false, false)
	if err != nil {
		t.Fatal(err)
	}
	_, number, _ := ParseCode(o.Code)
	if got := Search(ctx, number, ""); len(got) == 0 || got[0].Name != "host" {
		t.Errorf("by number: %+v", got)
	}
	if got := Search(ctx, "", self.ID); len(got) == 0 {
		t.Error("not found by device")
	}
	o.Withdraw()
	if got := Search(ctx, number, ""); len(got) != 0 {
		t.Errorf("an offer that is gone was found: %+v", got)
	}
}
