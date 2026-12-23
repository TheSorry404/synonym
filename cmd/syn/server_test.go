package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestServer tries everything on a real server. SYN_TEST_SERVER says how to get
// there, for example "ssh me@example.com" or "docker exec -i box". Build the
// programs for the server first: go run ./tools/build
//
// Everything the test does there stays inside one new folder in /tmp, which it
// removes in the end.
func TestServer(t *testing.T) {
	via := strings.Fields(os.Getenv("SYN_TEST_SERVER"))
	if len(via) == 0 {
		t.Skip("SYN_TEST_SERVER is not set")
	}
	sh := func(script string) string {
		t.Helper()
		cmd := exec.Command(via[0], append(append([]string(nil), via[1:]...), "sh")...)
		cmd.Stdin = strings.NewReader(script)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("on the server: %s\n%v\n%s", script, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	have := func(program string) bool {
		return sh("command -v "+program+" >/dev/null && echo yes || true") == "yes"
	}
	root := sh("mktemp -d /tmp/synonym-test-XXXXXXXX")
	if !regexp.MustCompile(`^/tmp/synonym-test-\w{8}$`).MatchString(root) {
		t.Fatalf("unexpected folder %q", root)
	}
	dir := root + "/project"
	here := newMachine(t, "laptop")
	here.env = append(here.env, "SYNONYM_REMOTE_HOME="+root+"/home")
	// processes lists what runs in our folder. The shell has the folder in its
	// input rather than its arguments, so it does not find itself.
	processes := func() string {
		return sh(`for p in /proc/[0-9]*; do
			c=$(tr '\0' ' ' < $p/cmdline 2>/dev/null)
			case "$c" in *` + root + `*) echo "$c";; esac
		done`)
	}
	t.Cleanup(func() {
		here.command("stop").Run()
		if left := processes(); left != "" {
			t.Errorf("still running on the server:\n%s", left)
		}
		sh("rm -rf " + root)
	})
	// same compares both sides, except for what this test makes synonym ignore.
	same := func(when string) {
		t.Helper()
		var mine []string
		err := filepath.WalkDir(here.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			sum := sha256.Sum256(data)
			rel, _ := filepath.Rel(here.dir, path)
			mine = append(mine, hex.EncodeToString(sum[:])+"  ./"+filepath.ToSlash(rel))
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		theirs := strings.Split(sh("cd "+dir+" && find . -type f ! -path './bin/*' ! -name port ! -name pid -exec sha256sum {} +"), "\n")
		count := map[string]int{}
		for _, l := range mine {
			count[l]++
		}
		for _, l := range theirs {
			count[l]--
		}
		for l, n := range count {
			if n != 0 {
				t.Errorf("%s: only %s: %s", when, map[int]string{1: "here", -1: "there"}[n], l)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
	}
	timed := func(what string, args ...string) string {
		t.Helper()
		start := time.Now()
		out := here.syn(args...)
		t.Logf("%-28s %.2fs", what, time.Since(start).Seconds())
		return out
	}

	here.write("index.html", "<h1>hello</h1>\n")
	here.write("中文/文件 名.txt", "你好\n")
	here.write("big.bin", strings.Repeat("0123456789abcdef", 200_000))
	if via[0] == "ssh" && len(via) == 2 {
		contains(t, timed("link and install", "link", via[1]+":"+dir), "Installing synonym", "(new)", "send 3 files")
	} else {
		contains(t, timed("link and install", "link", "--via", strings.Join(via, " "), dir), "Installing synonym", "(new)", "send 3 files")
	}
	contains(t, timed("first sync, 3 MB", "sync"), "3 sent")
	same("first sync")
	contains(t, timed("sync without changes"), "Nothing to do")

	// Changes on both sides, a conflict, and a program that must stay runnable.
	sh("cd " + dir + " && printf 'one\\ntwo\\nthree\\n' > notes.txt && printf '#!/bin/sh\\necho ran\\n' > tool.sh && chmod 755 tool.sh && echo theirs > config")
	here.write("config", "mine\n")
	here.write("index.html", "<h1>changed</h1>\n")
	contains(t, here.run(1), "+ notes.txt", "+ tool.sh", "~ index.html", "! config")
	contains(t, here.syn("diff", "config"), "-theirs", "+mine")
	here.write("notes.txt", "ONE\ntwo\nthree\n")
	sh("cd " + dir + " && printf 'one\\ntwo\\nTHREE\\n' > notes.txt")
	contains(t, here.syn("resolve", "config", "--mine"), "both changes combined")
	same("conflict settled")
	if got := here.read("notes.txt"); got != "ONE\ntwo\nTHREE\n" {
		t.Errorf("combined: %q", got)
	}
	if got := sh(dir + "/tool.sh"); got != "ran" {
		t.Errorf("tool.sh: %q", got)
	}
	here.write("tool.sh", "#!/bin/sh\necho edited\n")
	here.syn()
	if got := sh(dir + "/tool.sh"); got != "edited" {
		t.Errorf("tool.sh is no longer executable: %q", got)
	}

	// The server's own files.
	sh("cd " + dir + " && printf 'SQLite format 3\\000live data' > app.db && echo SECRET=1 > .env && mkdir -p node_modules/x && echo x > node_modules/x/index.js")
	contains(t, here.syn(), "app.db (database)", ".env (looks secret)")
	if here.has("app.db") || here.has(".env") || here.has("node_modules") {
		t.Error("files that belong to the server were copied")
	}
	sh("cd " + dir + " && rm -rf app.db .env node_modules")

	contains(t, here.syn("undo"), "Took back")
	here.syn()
	same("undo and sync again")

	// Kill syncs on the way.
	killed, full := 0, time.Duration(0)
	for round := range 9 {
		for i := range 40 {
			here.write(fmt.Sprintf("many/%d/%d", i%4, i), strings.Repeat(fmt.Sprint(round, i), 3000))
		}
		sh(fmt.Sprintf("cd %s && mkdir -p up && for i in 1 2 3 4 5 6 7 8 9; do echo %d $i > up/$i; done", dir, round))
		if round > 0 && here.killAfter(full*time.Duration(round)/9) {
			killed++
		}
		start := time.Now()
		here.syn()
		full = time.Since(start)
		same(fmt.Sprintf("round %d", round))
	}
	t.Logf("%d of 8 syncs were killed on the way", killed)

	// Build and run.
	here.write("syn.yml", "run: echo building in $(pwd)\nstart: echo up; exec sleep 100000\n")
	contains(t, timed("sync and start"), "building in "+dir, "running")
	contains(t, here.syn("logs"), "up")
	if have("cc") && have("python3") {
		here.write("answer.c", "#include <stdio.h>\nint main(void) { puts(\"42\"); }\n")
		here.write("serve.py", `import http.server, subprocess
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        self.send_response(200); self.end_headers()
        self.wfile.write(subprocess.check_output(["./bin/answer"]))
s = http.server.HTTPServer(("127.0.0.1", 0), H)
open("port", "w").write(str(s.server_port))
s.serve_forever()
`)
		here.write("syn.yml", `
rollback: true
tasks:
  build:
    run: mkdir -p bin && cc -O2 -Wall -o bin/answer answer.c
    when: "*.c"
  web:
    needs: build
    start: python3 serve.py
    check: curl -fs http://127.0.0.1:$(cat port)
`)
		here.syn("ignore", "/bin/", "/port")
		contains(t, timed("compile and start", "sync"), "$ mkdir -p bin && cc", "web  running", "stopped; it is no longer in syn.yml")
		get := func() string { return sh("curl -fs http://127.0.0.1:$(cat " + dir + "/port)") }
		if got := get(); got != "42" {
			t.Errorf("the compiled program says %q", got)
		}
		here.write("answer.c", "int main(void) { return oops; }\n")
		contains(t, here.run(1), "oops", "failed", "back on the earlier version")
		if got := get(); got != "42" {
			t.Errorf("after going back: %q", got)
		}
		here.write("answer.c", "#include <stdio.h>\nint main(void) { puts(\"43\"); }\n")
		here.syn()
		if got := get(); got != "43" {
			t.Errorf("after the fix: %q", got)
		}
		same("build and run")
	}
	contains(t, here.syn("ps"), "running")
	contains(t, here.syn("stop"), "Stopped")
	if left := processes(); left != "" {
		t.Errorf("still running after stop:\n%s", left)
	}

	// A connection that goes silent without closing, like a laptop that loses
	// its network. The server has to notice by itself.
	if runtime.GOOS == "linux" && !testing.Short() {
		here.write("syn.yml", "run: echo $$ > pid; sleep 100000\n")
		here.syn("ignore", "/pid")
		cmd := exec.Command("setsid", here.command().Args...)
		cmd.Dir, cmd.Env = here.dir, here.command().Env
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the task starts", func() bool { return sh("cat "+dir+"/pid 2>/dev/null || true") != "" })
		freeze := func(signal string) {
			if out, err := exec.Command("pkill", "-"+signal, "-s", fmt.Sprint(cmd.Process.Pid)).CombinedOutput(); err != nil {
				t.Fatalf("pkill: %v %s", err, out)
			}
		}
		freeze("STOP")
		start := time.Now()
		for processes() != "" && time.Since(start) < 90*time.Second {
			time.Sleep(time.Second)
		}
		t.Logf("%-28s %.0fs", "silence noticed after", time.Since(start).Seconds())
		if left := processes(); left != "" {
			t.Errorf("a dead connection still holds the server:\n%s", left)
		}
		freeze("KILL")
		cmd.Wait()
		here.write("syn.yml", "run: echo fine\n")
		contains(t, here.syn(), "$ echo fine")
	}
}

// TestServerPairing uses codes with the ssh server of this machine and the keys of
// whoever runs it, so it is only for machines that are thrown away afterwards.
// ssh to 127.0.0.1 has to work without a password, and bin/syn has to be there.
func TestServerPairing(t *testing.T) {
	if os.Getenv("SYN_TEST_SSHD") == "" {
		t.Skip("changes ~/.ssh/authorized_keys; SYN_TEST_SSHD is not set")
	}
	program, err := filepath.Abs("../../bin/syn")
	if err != nil {
		t.Fatal(err)
	}
	real, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(real, ".ssh", "authorized_keys")
	keys := func() string {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	before := keys()
	there := newMachine(t, "server")
	there.program = program
	there.env = append(there.env, "SYNONYM_SSH_DIR=")
	there.write("index.html", "hello")
	there.write("syn.yml", "run: echo built > built.txt\n")
	guest := func(home string) *machine {
		m := newMachine(t, "laptop")
		m.program = program
		m.env = append(m.env, "HOME="+home, "SYNONYM_REMOTE_HOME="+there.home)
		return m
	}

	// Someone without a login.
	here := guest(t.TempDir())
	p := there.pair("--address", "127.0.0.1")
	contains(t, p.String(), "authorized_keys here lets it in")
	if keys() == before {
		t.Error("there is no door")
	}
	contains(t, here.syn("join", p.code), "to server:"+there.dir, "2 received", "syn pair --allow-run")
	p.ends(0)
	contains(t, p.String(), "comes in through ssh")
	here.write("index.html", "changed")
	contains(t, here.syn(), "1 sent")
	if there.read("index.html") != "changed" || there.has("built.txt") {
		t.Error("the sync went wrong, or syn.yml ran")
	}
	there.syn("pair", "--allow-run")
	here.syn("run")
	if !there.has("built.txt") {
		t.Error("syn.yml did not run")
	}
	there.syn("unlink")
	if keys() != before {
		t.Errorf("the keys are not as before:\n%s", keys())
	}
	contains(t, here.run(1), "may not sync with server any more")

	// Someone who can log in anyway.
	here = guest(real)
	p = there.pair("--address", "127.0.0.1")
	contains(t, here.syn("join", p.code), "to 127.0.0.1:"+there.dir, "3 received")
	p.ends(0)
	contains(t, p.String(), "own ssh login")
	contains(t, here.syn("run"), "done") // without asking for permission
	if keys() != before {
		t.Errorf("the keys are not as before:\n%s", keys())
	}
}
