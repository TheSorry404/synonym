package main

import (
	"bufio"
	"bytes"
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
	"sync"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/cli"
)

// The test program also plays the part of syn, on both machines.
func TestMain(m *testing.M) {
	if os.Getenv("SYN_TEST_MAIN") != "" {
		os.Exit(cli.Main(os.Args[1:]))
	}
	os.Exit(m.Run())
}

// machine is a pretended computer: its own synonym home and a project folder.
type machine struct {
	t    *testing.T
	home string
	dir  string
	env  []string
}

func newMachine(t *testing.T, name string) *machine {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{t: t, home: filepath.Join(base, name+"-home"), dir: filepath.Join(base, name)}
	m.env = []string{"SYN_TEST_MAIN=1", "SYNONYM_HOME=" + m.home, "SYNONYM_NAME=" + name, "NO_COLOR=1"}
	if err := os.Mkdir(m.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return m
}

func (m *machine) command(args ...string) *exec.Cmd {
	self, err := os.Executable()
	if err != nil {
		m.t.Fatal(err)
	}
	cmd := exec.Command(self, args...)
	cmd.Dir = m.dir
	cmd.Env = append(os.Environ(), m.env...)
	return cmd
}

// run runs syn and checks its exit code.
func (m *machine) run(code int, args ...string) string {
	m.t.Helper()
	cmd := m.command(args...)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		m.t.Fatal(err)
	}
	if got := cmd.ProcessState.ExitCode(); got != code {
		m.t.Fatalf("syn %s: exit code %d, want %d\n%s", strings.Join(args, " "), got, code, out)
	}
	return string(out)
}

func (m *machine) syn(args ...string) string { m.t.Helper(); return m.run(0, args...) }

// killAfter starts a sync and kills it after a while. It reports whether the
// sync was still going on.
func (m *machine) killAfter(d time.Duration) bool {
	m.t.Helper()
	cmd := m.command()
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	time.Sleep(d)
	cmd.Process.Kill()
	return cmd.Wait() != nil
}

func (m *machine) path(name string) string { return filepath.Join(m.dir, filepath.FromSlash(name)) }

func (m *machine) write(name, text string) {
	m.t.Helper()
	if err := os.MkdirAll(filepath.Dir(m.path(name)), 0o755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(m.path(name), []byte(text), 0o644); err != nil {
		m.t.Fatal(err)
	}
}

func (m *machine) read(name string) string {
	data, err := os.ReadFile(m.path(name))
	if err != nil {
		return "(" + strings.TrimPrefix(err.Error(), "open "+m.path(name)+": ") + ")"
	}
	return string(data)
}

func (m *machine) has(name string) bool {
	_, err := os.Stat(m.path(name))
	return err == nil
}

func contains(t *testing.T, out string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(out, w) {
			t.Errorf("missing %q in:\n%s", w, out)
		}
	}
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for until := time.Now().Add(20 * time.Second); time.Now().Before(until); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return
		}
	}
	t.Fatalf("waited in vain for this: %s", what)
}

func TestEveryday(t *testing.T) {
	t.Parallel()
	here := newMachine(t, "laptop")
	there := &machine{t: t, dir: here.dir + "-copy"}

	contains(t, here.run(1), "not connected", "syn link")
	contains(t, here.run(2, "lnik"), "no command")
	contains(t, here.run(2, "resolve", "x"), "--mine or --theirs")
	contains(t, here.run(1, "link", "example.invalid"), "user@host:folder")
	contains(t, here.run(1, "link", "./inside"), "inside the other")

	here.write("index.html", "one\ntwo\nthree\nfour\nfive\n")
	here.write("css/site.css", "body {}")
	here.write(".env", "KEY=1")
	contains(t, here.syn("link", there.dir), "(new)", "send 2 files", "delete nothing", "Not synced: 1 file")
	if there.has("index.html") {
		t.Error("link already copied files")
	}
	contains(t, here.syn(), "+ css/site.css", "+ index.html", "2 sent, 0 received", ".env (looks secret)")
	if there.read("css/site.css") != "body {}" || there.has(".env") {
		t.Error("the first sync went wrong")
	}
	if out := here.syn(); !strings.Contains(out, "Nothing to do") || strings.Contains(out, ".env") {
		t.Errorf("second sync: %s", out)
	}

	// Changes in different places are combined, others are left to choose.
	here.write("index.html", "ONE\ntwo\nthree\nfour\nfive\n")
	there.write("index.html", "one\ntwo\nthree\nfour\nFIVE\n")
	here.write("config", "mine")
	there.write("config", "theirs")
	contains(t, here.syn("status"), "~ index.html (both changes combined)", "! config")
	contains(t, here.run(1), "both changes combined", "Changed on both sides", "syn resolve config --mine")
	if got := there.read("index.html"); got != "ONE\ntwo\nthree\nfour\nFIVE\n" || here.read("index.html") != got {
		t.Errorf("combined: %q", got)
	}
	contains(t, here.syn("diff", "config"), "-theirs", "+mine")
	if here.read("config") != "mine" || there.read("config") != "theirs" {
		t.Error("a conflict was touched")
	}
	contains(t, here.syn("resolve", "config", "--theirs"), "From", "~ config")
	if here.read("config") != "theirs" {
		t.Error("resolve did not take their version")
	}
	contains(t, here.syn("resolve", "index.html", "--mine"), "nothing to choose")

	// Undo, and go on from there.
	here.write("index.html", "broken")
	here.syn()
	contains(t, here.syn("log"), "synced with laptop-copy: 1 sent")
	contains(t, here.syn("undo"), "Put back on laptop-copy", "index.html")
	if !strings.HasPrefix(there.read("index.html"), "ONE") || here.read("index.html") != "broken" {
		t.Error("undo went wrong")
	}
	contains(t, here.syn("log"), "(taken back)", "took back")
	here.syn()
	if there.read("index.html") != "broken" {
		t.Error("the sync after an undo did not send the file again")
	}

	// Get an old version back from the history.
	log := strings.Split(strings.TrimSpace(here.syn("log")), "\n")
	first := strings.Fields(log[len(log)-1])[0]
	contains(t, here.syn("log", first), "On laptop-copy", "+ index.html")
	contains(t, here.syn("restore", first, "index.html"), "Restored", "~ index.html")
	if here.read("index.html") != "one\ntwo\nthree\nfour\nfive\n" {
		t.Errorf("restored: %q", here.read("index.html"))
	}
	contains(t, here.run(1, "restore", first), "- config", "--yes")
	here.syn("restore", first, "--yes")
	if here.has("config") {
		t.Error("restoring everything left a newer file")
	}
	contains(t, here.syn("undo"), "restore")
	if here.read("config") != "theirs" {
		t.Error("undoing a restore failed")
	}
	here.syn()

	// Rules.
	contains(t, here.syn("include", ".env"), ".synignore")
	here.write("app.log", "x")
	here.write("sub/deep/data.txt", "x")
	here.syn("ignore", "*.log", "sub/deep")
	here.syn()
	if there.read(".env") != "KEY=1" || there.has("app.log") || there.has("sub/deep/data.txt") {
		t.Errorf("rules: %q\n%s", there.read(".env"), here.read(".synignore"))
	}

	// Deleting almost everything needs a yes.
	for i := range 10 {
		here.write(fmt.Sprintf("many/%d", i), "x")
	}
	here.syn()
	os.RemoveAll(here.path("many"))
	contains(t, here.run(1), "deletes 10 of the", "syn --yes")
	if !there.has("many/3") {
		t.Error("files were deleted without asking")
	}
	here.syn("--yes")
	if there.has("many/3") {
		t.Error("the files are still there")
	}

	contains(t, here.syn("list"), there.dir)
	contains(t, here.syn("-C", here.path("css"), "status"), "the same")
	contains(t, here.run(1, "link", there.dir), "already connected")
	here.syn("unlink")
	contains(t, here.run(1), "not connected")
}

// output collects what a command prints while it is still running.
type output struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// watch starts syn watch. The channel delivers the exit code if it ends before
// the test does. Otherwise it gets a Ctrl-C then.
func (m *machine) watch() (*output, <-chan int) {
	m.t.Helper()
	cmd, out := m.command("watch"), &output{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		m.t.Fatal(err)
	}
	ended, code := make(chan struct{}), make(chan int, 1)
	go func() {
		cmd.Wait()
		code <- cmd.ProcessState.ExitCode()
		close(ended)
	}()
	m.t.Cleanup(func() {
		select {
		case <-ended:
			return
		default:
		}
		if runtime.GOOS == "windows" {
			cmd.Process.Kill() // there is no other way to end it from here
			<-ended
			return
		}
		cmd.Process.Signal(os.Interrupt)
		<-ended
		if got := cmd.ProcessState.ExitCode(); got != 0 {
			m.t.Errorf("Ctrl-C while watching: exit code %d\n%s", got, out)
		}
	})
	return out, code
}

func TestWatch(t *testing.T) {
	t.Parallel()
	here := newMachine(t, "laptop")
	there := &machine{t: t, dir: here.dir + "-copy"}
	here.write("a", "1")
	here.syn("link", there.dir)
	out, code := here.watch()
	eventually(t, "the first sync", func() bool { return there.read("a") == "1" })
	eventually(t, "it says that it is watching", func() bool { return strings.Contains(out.String(), "Watching") })
	here.write("a", "2")
	eventually(t, "a change here", func() bool { return there.read("a") == "2" })
	there.write("b", "from there")
	eventually(t, "a change there", func() bool { return here.read("b") == "from there" })

	// A conflict is mentioned once and does not hold up the rest.
	here.write("c", "mine")
	there.write("c", "theirs")
	eventually(t, "the conflict is reported", func() bool { return strings.Contains(out.String(), "! c") })
	for i := range 3 {
		here.write("a", fmt.Sprint("more ", i))
		eventually(t, "a change after the conflict", func() bool { return there.read("a") == fmt.Sprint("more ", i) })
	}
	if n := strings.Count(out.String(), "! c"); n != 1 {
		t.Errorf("the conflict was reported %d times:\n%s", n, out)
	}
	if here.read("c") != "mine" || there.read("c") != "theirs" {
		t.Error("the conflict was touched")
	}

	// It does not delete almost everything without asking.
	for i := range 10 {
		here.write(fmt.Sprintf("many/%d", i), "x")
	}
	eventually(t, "many files", func() bool { return there.has("many/9") })
	os.RemoveAll(here.path("many"))
	select {
	case got := <-code:
		if got != 1 {
			t.Errorf("exit code %d, want 1", got)
		}
		contains(t, out.String(), "This sync deletes 10 of the", "syn --yes")
	case <-time.After(20 * time.Second):
		t.Errorf("it did not stop:\n%s", out)
	}
	if !there.has("many/3") {
		t.Error("files were deleted without asking")
	}
}

func TestInit(t *testing.T) {
	t.Parallel()
	m := newMachine(t, "laptop")
	m.write("package.json", `{"scripts":{"start":"node server.js"}}`)
	contains(t, m.syn("init"), "package.json", "start: npm start")
	contains(t, m.read("syn.yml"), "start: npm start")
	contains(t, m.run(1, "init"), "already exists")
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func TestPaired(t *testing.T) {
	t.Parallel()
	host, guest := newMachine(t, "desktop"), newMachine(t, "laptop")
	host.write("notes.txt", "from the desktop")
	host.write("syn.yml", "run: echo built > built.txt\n")
	port := freePort(t)

	pair := func(args ...string) (code string, done func() string) {
		t.Helper()
		cmd := host.command(append([]string{"pair", "--port", port}, args...)...)
		out, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var errs bytes.Buffer
		cmd.Stderr = &errs
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		lines := bufio.NewReader(out)
		form := regexp.MustCompile(`syn join (\S+) (\d+-\w+-\w+)`)
		for {
			line, err := lines.ReadString('\n')
			if m := form.FindStringSubmatch(line); m != nil {
				code = m[2]
				break
			}
			if err != nil {
				cmd.Wait()
				t.Fatalf("no code: %s", errs.String())
			}
		}
		return code, func() string {
			rest, _ := io.ReadAll(lines)
			cmd.Wait()
			return string(rest) + errs.String()
		}
	}
	host.env = append(host.env, "SSH_CONNECTION=203.0.113.9 50000 10.0.0.4 22", "USER=me")
	code, done := pair()
	defer host.syn("serve", "--stop")
	contains(t, guest.run(1, "join", "127.0.0.1:"+port, "1-zebra-zebra"), "wrong", "void")
	out := done()
	contains(t, out, "did not get in: wrong code")
	if hint := "syn link me@<address>:" + host.dir + "\n"; strings.Contains(out, hint) != (runtime.GOOS != "windows") {
		t.Errorf("the shorter way for someone who is logged in with ssh:\n%s", out)
	}
	contains(t, guest.run(1, "join", "127.0.0.1:"+port, code), "not waiting")

	code, done = pair()
	contains(t, guest.syn("join", "127.0.0.1:"+port, code), "Connected", "desktop", "receive 2 files")
	contains(t, done(), "laptop (127.0.0.1) can now sync")
	contains(t, guest.syn(), "+ notes.txt", "does not allow")
	if guest.read("notes.txt") != "from the desktop" || host.has("built.txt") {
		t.Error("the sync went wrong")
	}
	contains(t, host.run(1), "started from laptop")
	contains(t, host.syn("list"), "<-- laptop")

	// Pairing again can add the permission to run tasks.
	guest.syn("unlink")
	code, done = pair("--allow-run")
	guest.syn("join", "127.0.0.1:"+port, code)
	done()
	guest.write("notes.txt", "from the laptop")
	contains(t, guest.syn(), "$ echo built > built.txt", "done")
	if !strings.Contains(host.read("built.txt"), "built") || host.read("notes.txt") != "from the laptop" {
		t.Error("the task did not run")
	}

	contains(t, host.syn("unlink"), "laptop can no longer sync")
	contains(t, guest.run(1), "pair again")
}

// unix returns a machine whose other side is reached through a shell, the way
// it works with ssh.
func unix(t *testing.T) (here, there *machine) {
	if runtime.GOOS == "windows" {
		t.Skip("needs a Unix shell")
	}
	here, there = newMachine(t, "laptop"), newMachine(t, "server")
	here.env = append(here.env, "SYNONYM_REMOTE_HOME="+there.home)
	t.Cleanup(func() {
		if there.has("syn.yml") {
			there.command("stop").Run()
		}
	})
	return here, there
}

func TestThroughShell(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	// A login script that talks too much.
	here.write("../noisy", "#!/bin/sh\necho 'Welcome to this server!'\necho 'Last login: today' >&2\nprintf 'no newline'\nexec \"$@\"\n")
	noisy := filepath.Join(filepath.Dir(here.dir), "noisy")
	os.Chmod(noisy, 0o755)
	here.write("hello.txt", "hi")
	contains(t, here.syn("link", "--via", noisy, there.dir), "Installing synonym on noisy", "send 1 file")
	if out := here.syn(); strings.Contains(out, "Installing") || there.read("hello.txt") != "hi" {
		t.Errorf("sync: %s", out)
	}
	if _, err := os.Stat(filepath.Join(there.home, "bin", "syn")); err != nil {
		t.Error(err)
	}
	// The installed program works on its own.
	contains(t, there.run(1), "started from laptop")
	contains(t, there.syn("log"), "synced with laptop: 1 received")

	contains(t, newMachine(t, "x").run(1, "link", "--via", "false", there.dir), "ould not start synonym on false")
	contains(t, newMachine(t, "x").run(1, "link", "--via", "no-such-program", there.dir), "not installed")
}

func TestTasks(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	here.write("syn.yml", `
rollback: true
tasks:
  build:
    run:
      - test ! -f broken
      - cp version bin-version
  web:
    needs: build
    start: echo "serving $(cat bin-version)"; exec sleep 1000
    when: version
  slow:
    manual: true
    run: echo by hand
`)
	here.write("version", "1")
	here.syn("ignore", "/bin-version")
	here.syn("link", "--via", "env", there.dir)
	contains(t, here.syn(), "$ cp version bin-version", "web  running")
	if out := here.syn("ps"); !regexp.MustCompile(`web +running .*pid \d+`).MatchString(out) {
		t.Errorf("ps: %s", out)
	}
	contains(t, here.syn("logs", "web"), "serving 1")
	if out := here.syn(); strings.Contains(out, "Running") {
		t.Errorf("ran again without a change: %s", out)
	}
	here.write("version", "2")
	here.syn()
	contains(t, here.syn("logs", "web"), "serving 2")

	// A version that does not build goes back by itself.
	here.write("version", "3")
	here.write("broken", "")
	out := here.run(1)
	contains(t, out, "failed", "web  skipped", "Going back", "back on the earlier version")
	if there.read("version") != "2" || there.has("broken") || here.read("version") != "3" {
		t.Errorf("after going back: there %q, here %q", there.read("version"), here.read("version"))
	}
	contains(t, here.syn("logs", "web", "-n", "1"), "serving 2")
	os.Remove(here.path("broken"))
	here.syn()
	contains(t, here.syn("logs", "web", "-n", "1"), "serving 3")

	contains(t, here.syn("run", "slow"), "by hand")
	contains(t, there.syn("ps"), "web")
	contains(t, here.syn("stop"), "Stopped web")
	contains(t, here.run(1, "stop"), "othing like that")
	contains(t, here.syn("ps"), "stopped")
	contains(t, here.syn("run", "web"), "running")

	// Following a log ends with the connection.
	follow := here.command("logs", "web", "-f")
	pipe, _ := follow.StdoutPipe()
	if err := follow.Start(); err != nil {
		t.Fatal(err)
	}
	if line, _ := bufio.NewReader(pipe).ReadString('\n'); !strings.Contains(line, "synonym") && !strings.Contains(line, "serving") {
		t.Errorf("following: %q", line)
	}
	follow.Process.Signal(os.Interrupt)
	if err := follow.Wait(); err != nil {
		t.Error("Ctrl-C while following a log:", err)
	}
}

// TestWatchTasks checks that a version that does not build is sent only once.
func TestWatchTasks(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	here.write("syn.yml", "rollback: true\nrun: echo ran >> ../runs; sleep 2; grep -q good version\n")
	here.write("version", "good 1")
	here.syn("link", "--via", "env", there.dir)
	out, _ := here.watch()
	runs := func() int { return strings.Count(there.read("../runs"), "ran") }
	eventually(t, "the first run", func() bool { return runs() == 1 })
	there.write("note", "from there")
	eventually(t, "a change there", func() bool { return here.read("note") == "from there" })
	here.write("version", "bad")
	eventually(t, "going back", func() bool { return strings.Contains(out.String(), "back on the earlier version") })
	if got := there.read("version"); got != "good 1" {
		t.Errorf("after going back: %q", got)
	}
	time.Sleep(12 * time.Second) // long enough for it to look for changes there
	if n := runs(); n != 3 {     // good, bad, and good again
		t.Errorf("ran %d times, want 3:\n%s", n, out)
	}
	here.write("version", "good 2")
	eventually(t, "the fixed version", func() bool { return there.read("version") == "good 2" && runs() == 4 })
}

// TestResume pulls the plug on a machine with a running service.
func TestResume(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	here.write("syn.yml", "start: echo up; exec sleep 1000\n")
	here.syn("link", "--via", "env", there.dir)
	contains(t, here.syn(), "running")
	contains(t, there.syn("resume"), "Nothing had to be started")
	pid := regexp.MustCompile(`pid (\d+)`).FindStringSubmatch(here.syn("ps"))
	if pid == nil {
		t.Fatal("no process id")
	}
	// The supervisor has the folder of its task in its arguments.
	if out, err := exec.Command("pkill", "-KILL", "-f", "supervise "+there.home).CombinedOutput(); err != nil {
		t.Fatalf("pkill: %v %s", err, out)
	}
	exec.Command("kill", "-KILL", pid[1]).Run()
	eventually(t, "both are gone", func() bool { return strings.Contains(here.syn("ps"), " down ") })
	contains(t, there.syn("resume"), "Started app in "+there.dir)
	contains(t, here.syn("ps"), "running")

	// The next sync starts it as well, even if nothing changed.
	exec.Command("pkill", "-KILL", "-f", "supervise "+there.home).Run()
	eventually(t, "the supervisor is gone", func() bool { return strings.Contains(here.syn("ps"), " down ") })
	contains(t, here.syn(), "running")
}

// TestKilled ends syncs the hard way, again and again, and checks that running
// it once more always gets both sides to the same state.
func TestKilled(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	for i := range 200 {
		here.write(fmt.Sprintf("d%d/f%d", i%7, i), strings.Repeat(fmt.Sprint(i), 5000))
	}
	here.syn("link", "--via", "env", there.dir)
	killed, full := 0, time.Duration(0)
	for round := range 12 {
		for i := range 60 {
			here.write(fmt.Sprintf("d%d/f%d", i%7, i), strings.Repeat(fmt.Sprint(round, i), 4000))
			there.write(fmt.Sprintf("up%d/f%d", i%5, i), strings.Repeat(fmt.Sprint(round, -i), 4000))
		}
		if round > 0 && here.killAfter(full*time.Duration(round)/12) {
			killed++
		}
		start := time.Now()
		here.syn()
		full = time.Since(start) // the first one takes longer, so keep measuring
		if out, err := exec.Command("diff", "-r", here.dir, there.dir).CombinedOutput(); err != nil {
			t.Fatalf("round %d: %s", round, out)
		}
	}
	t.Logf("%d of 11 syncs were killed on the way", killed)
	if killed == 0 {
		t.Error("no sync was interrupted, so this tested nothing")
	}
}

// TestDisconnected kills the client while a task runs and checks that nothing
// keeps running on the other side.
func TestDisconnected(t *testing.T) {
	t.Parallel()
	here, there := unix(t)
	here.write("syn.yml", "run: echo $$ > pid; sleep 1000\n")
	here.syn("link", "--via", "env", there.dir)
	cmd := here.command()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the task starts", func() bool { return strings.TrimSpace(there.read("pid")) != "" && there.has("pid") })
	pid := strings.TrimSpace(there.read("pid"))
	cmd.Process.Kill()
	cmd.Wait()
	eventually(t, "the task ends", func() bool { return exec.Command("kill", "-0", pid).Run() != nil })
	// The folder is free again, and the task is due because it never finished.
	there.write("syn.yml", "run: echo finished\n")
	contains(t, here.syn(), "$ echo finished", "done")
}
