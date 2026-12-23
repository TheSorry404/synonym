package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

// sshd is an ssh server that treats authorized_keys the way OpenSSH does. With it,
// pairing can be tried on any system and without touching a real account.
type sshd struct {
	t       *testing.T
	dir     string // has authorized_keys
	port    string
	env     []string
	host    ssh.PublicKey
	refused int
}

func newSSHD(t *testing.T) *sshd {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("there is no sh here")
	}
	_, key, _ := ed25519.GenerateKey(rand.Reader)
	signer, err := ssh.NewSignerFromSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	d := &sshd{t: t, dir: filepath.Join(t.TempDir(), "ssh dir"), host: signer.PublicKey()}
	_, d.port, _ = net.SplitHostPort(ln.Addr().String())
	config := &ssh.ServerConfig{PublicKeyCallback: d.check}
	config.AddHostKey(signer)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go d.serve(conn, config)
		}
	}()
	return d
}

func (d *sshd) keys() string {
	data, _ := os.ReadFile(filepath.Join(d.dir, "authorized_keys"))
	return string(data)
}

func (d *sshd) check(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
	rest := []byte(d.keys())
	for len(rest) > 0 {
		k, _, options, more, err := ssh.ParseAuthorizedKey(rest)
		if err != nil {
			break
		}
		rest = more
		if !bytes.Equal(k.Marshal(), key.Marshal()) {
			continue
		}
		p := &ssh.Permissions{Extensions: map[string]string{}}
		for _, o := range options {
			name, value, _ := strings.Cut(o, "=")
			p.Extensions[name] = strings.ReplaceAll(strings.TrimSuffix(strings.TrimPrefix(value, `"`), `"`), `\"`, `"`)
		}
		return p, nil
	}
	return nil, errors.New("unknown key")
}

func (d *sshd) serve(raw net.Conn, config *ssh.ServerConfig) {
	defer raw.Close()
	conn, channels, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	go ssh.DiscardRequests(requests)
	for c := range channels {
		if c.ChannelType() != "session" {
			c.Reject(ssh.Prohibited, "not here")
			continue
		}
		ch, requests, err := c.Accept()
		if err != nil {
			return
		}
		for r := range requests {
			r.Reply(r.Type == "exec", nil)
			if r.Type != "exec" {
				continue
			}
			// Real login scripts like to talk, too.
			cmd := exec.Command("sh", "-c", "echo Welcome to this server; "+conn.Permissions.Extensions["command"])
			cmd.Env = append(os.Environ(), d.env...)
			cmd.Env = append(cmd.Env, "SYN_TEST_MAIN=1", "SSH_CONNECTION=203.0.113.7 5555 127.0.0.1 "+d.port)
			cmd.Stdout, cmd.Stderr = ch, ch.Stderr()
			in, _ := cmd.StdinPipe()
			go func() {
				io.Copy(in, ch)
				in.Close()
			}()
			cmd.Run()
			ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
			ch.Close()
		}
	}
}

// server makes a machine whose ssh server is d.
func (d *sshd) server(name string) *machine {
	m := newMachine(d.t, name)
	m.env = append(m.env, // the last value counts
		"SYNONYM_SSH_DIR="+d.dir, "SSH_CONNECTION=203.0.113.7 5555 127.0.0.1 "+d.port)
	return m
}

// pairing is a syn pair that shows a code and waits.
type pairing struct {
	output
	t           *testing.T
	cmd         *exec.Cmd
	exit        chan int
	code, short string
}

var (
	longCode  = regexp.MustCompile(`(?m)^  syn join (\w+)\r?$`)
	shortCode = regexp.MustCompile(`this is enough: syn join (?:\S+ )?(\d+-\w+-\w+)`)
)

func (m *machine) pair(args ...string) *pairing {
	m.t.Helper()
	p := &pairing{t: m.t, cmd: m.command(append([]string{"pair"}, args...)...), exit: make(chan int, 1)}
	p.cmd.Stdout, p.cmd.Stderr = p, p
	if err := p.cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	go func() {
		p.cmd.Wait()
		p.exit <- p.cmd.ProcessState.ExitCode()
	}()
	m.t.Cleanup(func() {
		p.cmd.Process.Kill()
		m.command("serve", "--stop").Run()
	})
	eventually(m.t, "syn pair waits", func() bool { return strings.Contains(p.String(), "Waiting.") || len(p.exit) > 0 })
	long, short := longCode.FindStringSubmatch(p.String()), shortCode.FindStringSubmatch(p.String())
	if long == nil || short == nil {
		m.t.Fatalf("no codes:\n%s", p)
	}
	p.code, p.short = long[1], short[1]
	return p
}

func (p *pairing) ends(want int) {
	p.t.Helper()
	eventually(p.t, "syn pair ends", func() bool { return len(p.exit) > 0 })
	if got := <-p.exit; got != want {
		p.t.Errorf("syn pair: exit code %d, want %d\n%s", got, want, p)
	}
}

// TestCode pairs with a pasted code, through the ssh server of a machine where the
// other one has no login.
func TestCode(t *testing.T) {
	t.Parallel()
	d := newSSHD(t)
	there, here := d.server("server"), newMachine(t, "laptop")
	os.MkdirAll(d.dir, 0o700)
	const before = "# keys of people\nssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me"
	os.WriteFile(filepath.Join(d.dir, "authorized_keys"), []byte(before), 0o600)
	there.write("index.html", "hello")
	there.write("css/site.css", "body {}")

	port := freePort(t)
	p := there.pair("--port", port, "--address", "127.0.0.1")
	contains(t, p.String(), "authorized_keys", "works once")
	if n := strings.Count(d.keys(), "\n"); n != 3 || !strings.HasPrefix(d.keys(), before+"\n") {
		t.Errorf("while waiting:\n%s", d.keys())
	}
	contains(t, here.syn("join", p.code), "Connected "+here.dir+" to server:"+there.dir, "+ css/site.css", "+ index.html", "0 sent, 2 received", "run syn here")
	if here.read("css/site.css") != "body {}" {
		t.Error("the files did not arrive")
	}
	p.ends(0)
	contains(t, p.String(), "laptop (203.0.113.7) can now sync "+there.dir, "opens nothing else")
	if !strings.HasPrefix(d.keys(), before+"\n") || !strings.HasSuffix(d.keys(), " laptop\n") || strings.Count(d.keys(), "\n") != 3 {
		t.Errorf("afterwards:\n%s", d.keys())
	}
	if conn, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
		conn.Close()
		t.Error("a server that nobody needs is still running")
	}
	contains(t, there.syn("resume"), "Nothing had to be started")

	// From now on, both sides stay the same.
	here.write("index.html", "changed here")
	there.write("new.txt", "new there")
	contains(t, here.syn(), "~ index.html", "+ new.txt", "1 sent, 1 received")
	if there.read("index.html") != "changed here" || here.read("new.txt") != "new there" {
		t.Error("syncing went wrong")
	}
	contains(t, there.syn("list"), "<-- laptop")

	// The code is used up, for everyone.
	late := newMachine(t, "late")
	contains(t, late.run(1, "join", p.code), "does not work any more")
	if late.syn("list") != "No folders are connected yet. See: syn help\n" {
		t.Error("something was left behind")
	}

	// syn.yml runs only if that is allowed there.
	here.write("syn.yml", "run: echo built > built.txt\n")
	contains(t, here.syn(), "does not let this machine run commands", "syn pair --allow-run")
	contains(t, here.run(1, "run"), "may not run commands on server")
	contains(t, there.syn("pair", "--allow-run"), "laptop may now also run what syn.yml says")
	if out := here.syn("run"); !strings.Contains(out, "done") || !there.has("built.txt") {
		t.Errorf("it is allowed now, but:\n%s", out)
	}

	// Locked out again.
	contains(t, there.syn("unlink"), "laptop can no longer sync")
	if d.keys() != before+"\n" {
		t.Errorf("after unlink:\n%s", d.keys())
	}
	contains(t, here.run(1), "may not sync with server any more", "syn pair")
}

// TestCodeDirect does the same where there is no ssh server, or none to use.
func TestCodeDirect(t *testing.T) {
	t.Parallel()
	d := newSSHD(t)
	for name, there := range map[string]*machine{"no server": newMachine(t, "nas"), "not wanted": d.server("nas"), "closed": d.server("nas")} {
		here := newMachine(t, "laptop")
		here.write("index.html", "hello")
		args := []string{"--port", freePort(t), "--address", "127.0.0.1"}
		switch name {
		case "not wanted":
			args = append(args, "--no-ssh-key")
		case "closed":
			if err := os.WriteFile(d.dir, nil, 0o600); err != nil { // so the folder for the keys cannot be made
				t.Fatal(err)
			}
		}
		p := there.pair(args...)
		contains(t, p.String(), "has to be open in the firewall")
		if said := strings.Contains(p.String(), "did not let the code in"); said != (name == "closed") {
			t.Errorf("%s:\n%s", name, p)
		}
		contains(t, here.syn("join", p.code), "+ index.html", "1 sent")
		if there.read("index.html") != "hello" {
			t.Errorf("%s: the file did not arrive", name)
		}
		p.ends(0)
		contains(t, p.String(), "A server keeps running in the background")
		if d.keys() != "" {
			t.Errorf("%s: keys were added:\n%s", name, d.keys())
		}
		contains(t, here.syn(), "Nothing to do")
		there.syn("unlink")
		os.Remove(d.dir)
	}
}

// TestCodeOwnLogin uses a code on a machine that can log in to the server anyway.
func TestCodeOwnLogin(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix shell")
	}
	d := newSSHD(t)
	there, here := d.server("server"), newMachine(t, "laptop")
	there.write("index.html", "hello")
	there.write("syn.yml", "run: echo built > built.txt\n")
	base := filepath.Dir(here.dir)
	here.write("../home/.ssh/known_hosts", "[127.0.0.1]:"+d.port+" "+string(ssh.MarshalAuthorizedKey(d.host)))
	// This ssh leads to the pretended server.
	here.write("../bin/ssh", `#!/bin/sh
echo "$*" >> "`+base+`/log"
[ -e "`+base+`/locked" ] && { echo 'Permission denied (publickey).' >&2; exit 255; }
while [ "$1" != -- ]; do shift; done
shift 2
`+strings.Join(shellQuote(there.env), " ")+` SSH_CONNECTION='198.51.100.4 1 2 3' "$@"
`)
	os.Chmod(filepath.Join(base, "bin", "ssh"), 0o755)
	here.env = append(here.env, "HOME="+filepath.Join(base, "home"), "PATH="+filepath.Join(base, "bin")+":"+os.Getenv("PATH"))

	port := freePort(t)
	p := there.pair("--port", port, "--address", "127.0.0.1")
	contains(t, here.syn("join", p.code), "Installing synonym on 127.0.0.1", "Connected "+here.dir+" to 127.0.0.1:"+there.dir, "+ index.html", "done")
	p.ends(0)
	contains(t, p.String(), "laptop (198.51.100.4) can now sync", "own ssh login")
	if d.keys() != "" || !there.has("built.txt") {
		t.Errorf("keys are left: %q, or syn.yml did not run", d.keys())
	}
	if out := there.syn("list"); !strings.Contains(out, "No folders are connected") {
		t.Errorf("the server remembers more than it has to:\n%s", out)
	}
	here.write("index.html", "changed")
	contains(t, here.syn(), "1 sent")
	log := strings.Split(here.read("../log"), "\n")
	if !strings.Contains(log[0], "BatchMode=yes") || strings.Contains(log[1], "BatchMode") || !strings.HasSuffix(log[0], "@127.0.0.1:"+d.port+" sh") {
		t.Errorf("ssh was started like this:\n%s", strings.Join(log, "\n"))
	}

	// The server knows that a code is not the current one, and says so.
	if out := newMachineLike(here).run(1, "join", p.code); !strings.Contains(out, "does not work any more") {
		t.Errorf("a used code:\n%s", out)
	}

	// The server is known, but the login does not work any more.
	here.syn("unlink")
	here.write("../locked", "")
	p = there.pair("--port", port, "--address", "127.0.0.1")
	if out := here.syn("join", p.code); !strings.Contains(out, "to server:"+there.dir) || strings.Contains(out, "denied") {
		t.Errorf("not through the door:\n%s", out)
	}
	p.ends(0)
	contains(t, p.String(), "opens nothing else")
}

// newMachineLike has the same ssh, but nothing of synonym.
func newMachineLike(m *machine) *machine {
	other := newMachine(m.t, "laptop")
	other.env = append(other.env, m.env[len(m.env)-2:]...)
	return other
}

func shellQuote(list []string) (out []string) {
	for _, s := range list {
		name, value, _ := strings.Cut(s, "=")
		out = append(out, name+"='"+value+"'")
	}
	return out
}

// TestCodeWithoutUse cancels, and tries codes that lead nowhere.
func TestCodeWithoutUse(t *testing.T) {
	t.Parallel()
	d := newSSHD(t)
	there, here := d.server("server"), newMachine(t, "laptop")
	port := freePort(t)
	p := there.pair("--port", port, "--address", "127.0.0.1")
	if d.keys() == "" {
		t.Error("no door was opened")
	}
	contains(t, here.run(1, "join", p.code[:len(p.code)-3]), "not complete")
	contains(t, here.run(2, "join", "hello"), "not a code")
	contains(t, there.run(1, "join", p.code), "for another machine")
	contains(t, here.run(2, "join"), "syn join <code>")
	contains(t, here.run(2, "join", p.code, "a", "b"), "did not expect")
	contains(t, here.run(1, "join", p.code, ".."), "synonym's own data")
	here.write("file", "")
	contains(t, here.run(1, "join", p.code, "file/project"), "annot write in "+here.path("file"))
	os.Remove(here.path("file"))
	if root := os.Getenv("SystemRoot"); root != "" {
		contains(t, here.run(1, "-C", root, "join", p.code), "belongs to Windows")
	}
	contains(t, there.run(1, "pair", ".."), "choose a project folder. Go there first")
	// None of this used up the code. Now it is broken in two by a terminal.
	contains(t, here.syn("join", p.code[:30], p.code[30:]), "Connected")
	p.ends(0)

	p = there.pair("--port", port, "--address", "127.0.0.1")
	if runtime.GOOS == "windows" {
		return // where nothing but a keyboard can send a Ctrl-C
	}
	p.cmd.Process.Signal(os.Interrupt)
	p.ends(1)
	contains(t, p.String(), "Cancelled")
	if strings.Count(d.keys(), "\n") != 1 || !strings.HasSuffix(d.keys(), " laptop\n") {
		t.Errorf("after cancelling:\n%s", d.keys())
	}
	contains(t, newMachine(t, "late").run(1, "join", p.code), "does not work any more")
}

// TestCodeFolder checks which folder the project goes to.
func TestCodeFolder(t *testing.T) {
	t.Parallel()
	d := newSSHD(t)
	there := d.server("blog")
	for i := range 12 {
		there.write(fmt.Sprintf("page%d.html", i), "page")
	}
	port := freePort(t)
	join := func(here *machine, code int, args ...string) string {
		t.Helper()
		p := there.pair("--port", port, "--address", "127.0.0.1")
		said := here.run(code, append([]string{"join", p.code}, args...)...)
		p.ends(0)
		return said
	}

	// Into a folder of its own, made for it.
	here := newMachine(t, "laptop")
	here.write("other project/main.go", "package main")
	here.write("notes.txt", "x")
	contains(t, join(here, 0), "has other files than blog:", "Connected "+here.path("blog"), "12 received", "run syn in "+here.path("blog"))
	if here.read("blog/page3.html") != "page" || there.has("notes.txt") || here.has("page3.html") {
		t.Error("the files are in the wrong place")
	}
	contains(t, here.syn("-C", "blog"), "Nothing to do")
	if list := here.syn("list"); strings.Count(list, "\n") != 1 {
		t.Errorf("more than one folder is connected:\n%s", list)
	}

	// The same name again. The first one is connected, so there is another.
	contains(t, join(here, 0), "Connected "+here.path("blog-2"), "12 received")

	// Another project that has a few names in common.
	here = newMachine(t, "laptop")
	for _, name := range []string{"page1.html", "page2.html", "a.js", "b.js", "c.js", "d.js", "e.js", "f.js"} {
		here.write(name, "something else")
	}
	contains(t, join(here, 0), "has other files than blog:", "Connected "+here.path("blog"))

	// Into a folder with the same files, one level down, without a question.
	here = newMachine(t, "laptop")
	here.write("other", "x")
	for i := range 6 {
		here.write(fmt.Sprintf("blog/page%d.html", i), "page")
	}
	if out := join(here, 0); !strings.Contains(out, "Connected "+here.path("blog")+" to") || strings.Contains(out, "other files") {
		t.Errorf("not into the project that is there:\n%s", out)
	}

	// Where the user says, new or not.
	here = newMachine(t, "laptop")
	here.write("notes.txt", "x")
	contains(t, join(here, 0, "deep/inside"), "Connected "+here.path("deep/inside"), "12 received")
	if here.has("page1.html") {
		t.Error("the files are not in the folder that was named")
	}
	here = newMachine(t, "laptop")
	here.write("notes.txt", "x")
	contains(t, join(here, 0, "--yes"), "Connected "+here.dir+" to", "1 sent, 12 received")
	if !there.has("notes.txt") {
		t.Error("--yes did not mix the two")
	}
	contains(t, here.run(1, "join", "7-tiger-piano"), "already connected")

	// Look first.
	here = newMachine(t, "laptop")
	contains(t, join(here, 0, "--no-sync"), "receive 13 files", "Run syn here to sync")
	if here.has("notes.txt") {
		t.Error("--no-sync synced")
	}
	contains(t, here.syn(), "13 received")

	// Files that differ are left alone, and the two are connected all the same.
	here = newMachine(t, "laptop")
	here.write("page1.html", "mine")
	contains(t, join(here, 1), "! page1.html", "12 received", "run syn here")
	if here.read("page1.html") != "mine" || there.read("page1.html") != "page" {
		t.Error("a file was overwritten")
	}

	// Two that were connected before find each other again, even if no name is
	// left that both have, and go on where they left off.
	there = d.server("small")
	there.write("old", "x")
	here = newMachine(t, "laptop")
	contains(t, join(here, 0), "1 received")
	here.syn("unlink")
	os.Remove(there.path("old"))
	there.write("from there", "x")
	here.write("from here", "x")
	contains(t, join(here, 0), "Connected "+here.dir+" to", "- old", "1 sent, 2 received")
	if here.has("old") || there.has("old") || !here.has("from there") || !there.has("from here") {
		t.Error("they did not go on where they left off")
	}
}
