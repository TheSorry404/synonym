package tasks

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary doubles as the supervisor and as the programs it runs.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "supervise":
			Supervise(os.Args[2])
			return
		case "print-env":
			PrintEnv(os.Stdout)
			return
		case "helper-serve": // port, message
			fmt.Println("serving", os.Args[3])
			http.ListenAndServe("localhost:"+os.Args[2], http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/crash" {
					fmt.Println("crashing")
					os.Exit(3)
				}
				fmt.Fprint(w, os.Args[3])
			}))
			os.Exit(1)
		case "helper-sleep":
			time.Sleep(time.Minute)
			return
		}
	}
	os.Exit(m.Run())
}

func self(args ...string) string {
	exe, _ := os.Executable()
	return `"` + filepath.ToSlash(exe) + `" ` + strings.Join(args, " ")
}

func TestParse(t *testing.T) {
	c, err := Parse([]byte("start: npm start\n"))
	if err != nil || len(c.Tasks) != 1 || c.Tasks[0].Name != DefaultTask || c.Tasks[0].Start != "npm start" {
		t.Fatalf("one-liner: %+v, %v", c, err)
	}
	c, err = Parse([]byte(`
env: {A: 1, B: shared}
env-file: .env
rollback: true
tasks:
  deps:
    run: npm ci
    when: package-lock.json
  lint: npm run lint
  build:
    run:
      - npm run build
      - run: ./thumbs.sh
        when: [img/, "*.png"]
    needs: deps
  web:
    start: npm start
    check: 3000
    needs: [build, lint]
    env: {B: own}
    timeout: 90s
  migrate: {run: npm run migrate, manual: yes}
`))
	if err != nil {
		t.Fatal(err)
	}
	web, build := c.Task("web"), c.Task("build")
	if !c.Rollback || len(c.Tasks) != 5 || c.Task("lint").Steps[0].Run != "npm run lint" || !c.Task("migrate").Manual ||
		web.Check != "3000" || web.Timeout != 90*time.Second || !reflect.DeepEqual(web.Needs, []string{"build", "lint"}) ||
		!reflect.DeepEqual(web.Env, map[string]string{"A": "1", "B": "own"}) || web.EnvFile[0] != ".env" ||
		len(build.Steps) != 2 || !build.Steps[1].When.Any([]string{"img/a/b.txt"}) || build.Steps[1].When.Any([]string{"a.txt"}) {
		t.Errorf("parsed wrong: %+v", c)
	}
}

func TestParseErrors(t *testing.T) {
	for text, want := range map[string]string{
		"npm start":                       `expected "key: value"`,
		"strat: npm start":                `line 1: unknown key "strat"; did you mean "start"?`,
		"start: x\nfoo: y":                "line 2: unknown key \"foo\"; known keys are",
		"env: {A: b}":                     "nothing to do",
		"tasks:\n  a: {run: x, needs: b}": `task a needs "b", but there are only a`,
		"tasks:\n  a: {run: x, needs: b}\n  b: {run: x, needs: a}":     "in a circle: a needs b needs a",
		"tasks:\n  a: {run: x, needs: b}\n  b: {run: x, manual: true}": "only runs by hand",
		"start: x\ntasks:\n  a: y":                                     `"start" belongs inside a task`,
		"tasks:\n  a b: x":                                             "not a usable task name",
		"tasks:\n  ../x: y":                                            "not a usable task name",
		"run: x\ntimeout: soon":                                        "timeout must look like",
		"run: x\ndir: ../other":                                        "dir must be a folder inside the project",
		"run: x\nenv-file: /etc/passwd":                                "env-file must be a path inside the project",
		"run: x\ncheck: 80":                                            `check needs a "start" command`,
		"run: [x, {when: y}]":                                          `a step needs a "run" command`,
		"run: x\nrun: y":                                               "appears twice",
		"run: [":                                                       "line 1",
	} {
		if _, err := Parse([]byte(text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got error %v, want %q", text, err, want)
		}
	}
}

// project is a folder with a syn.yml whose runs are recorded.
type project struct {
	t           *testing.T
	root, state string
	mu          sync.Mutex
	events      []Event
}

func newProject(t *testing.T, yml string) *project {
	p := &project{t: t, root: t.TempDir(), state: t.TempDir()}
	p.write(FileName, yml)
	t.Cleanup(func() { Stop(context.Background(), p.state, "") })
	return p
}

func (p *project) write(name, text string) {
	p.t.Helper()
	path := filepath.Join(p.root, name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		p.t.Fatal(err)
	}
}

func (p *project) run(o Options) string {
	p.t.Helper()
	cfg, err := Load(p.root)
	if err != nil {
		p.t.Fatal(err)
	}
	p.events = nil
	o.Root, o.State = p.root, p.state
	o.CheckFor = 10 * time.Second
	o.Emit = func(e Event) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.events = append(p.events, e)
	}
	results, err := Run(context.Background(), cfg, o)
	if err != nil {
		p.t.Fatal(err)
	}
	var out []string
	for _, r := range results {
		out = append(out, r.Task+"="+r.Status)
	}
	return strings.Join(out, " ")
}

// steps lists the commands that ran, by the word after "echo".
func (p *project) steps() string {
	var out []string
	for _, e := range p.events {
		if e.Kind == "step" {
			f := strings.Fields(e.Text)
			out = append(out, f[min(1, len(f)-1)])
		}
	}
	return strings.Join(out, " ")
}

func (p *project) output() string {
	var b strings.Builder
	for _, e := range p.events {
		fmt.Fprintf(&b, "%s %s: %s\n", e.Task, e.Kind, e.Text)
	}
	return b.String()
}

func changed(paths ...string) Options { return Options{Changed: paths} }

func TestWhatIsDue(t *testing.T) {
	t.Parallel()
	p := newProject(t, `
run:
  - {run: echo deps, when: lock.json}
  - {run: echo css, when: "*.css"}
  - echo always
`)
	for i, step := range []struct {
		o           Options
		want, steps string
	}{
		{changed("a.txt"), "app=ok", "deps css always"}, // nothing has succeeded yet
		{changed("a.txt"), "app=ok", "always"},
		{changed("x/y.css"), "app=ok", "css always"},
		{changed("lock.json"), "app=ok", "deps always"},
		{changed(), "", ""},
		{Options{All: true}, "app=ok", "always"},
		{Options{Force: true}, "app=ok", "deps css always"},
		{Options{Only: []string{"app"}}, "app=ok", "always"},
	} {
		if got := p.run(step.o); got != step.want || p.steps() != step.steps {
			t.Errorf("run %d: got %q with steps %q, want %q with %q", i, got, p.steps(), step.want, step.steps)
		}
	}
}

func TestFailureIsRetried(t *testing.T) {
	t.Parallel()
	const yml = `
tasks:
  build:
    run: [echo one, %s, "echo three"]
  site:
    run: echo site
    when: site/
    needs: build
  other: echo other
  docs: {run: echo docs, needs: other}
`
	p := newProject(t, fmt.Sprintf(yml, `"exit 7"`))
	if got := p.run(changed("site/a")); got != "build=failed site=skipped other=ok docs=ok" {
		t.Errorf("got %q", got)
	}
	if out := p.output(); !strings.Contains(out, "build failed: exit 7: exited with code 7") || !strings.Contains(out, "site skipped: build did not succeed") || strings.Contains(out, "three") {
		t.Errorf("unexpected output:\n%s", out)
	}
	// The fix does not touch site/, but site has not been built yet.
	p.write(FileName, fmt.Sprintf(yml, "echo two"))
	if got := p.run(changed(FileName)); got != "build=ok site=ok other=ok docs=ok" {
		t.Errorf("after the fix: got %q", got)
	}
	if got := p.run(changed("b.txt")); got != "build=ok other=ok docs=ok" {
		t.Errorf("site ran without a reason: %q", got)
	}
}

func TestEnvironment(t *testing.T) {
	t.Parallel()
	ref := func(name string) string {
		if os.PathSeparator == '\\' {
			return "%" + name + "%"
		}
		return "$" + name
	}
	p := newProject(t, "env-file: secrets/prod.env\nenv: {MODE: live}\nrun: echo "+ref("TOKEN")+" "+ref("MODE")+" "+ref("SYN_TASK")+"\n")
	if got := p.run(changed("a")); got != "app=failed" || !strings.Contains(p.output(), "secrets/prod.env does not exist on this machine") {
		t.Errorf("missing env-file: %q\n%s", got, p.output())
	}
	p.write("secrets/prod.env", "# comment\nexport TOKEN=\"s3 cret\"\nMODE=ignored\n")
	if got := p.run(changed("a")); got != "app=ok" || !strings.Contains(p.output(), "app line: s3 cret live app") {
		t.Errorf("got %q\n%s", got, p.output())
	}
}

func TestStepTimeout(t *testing.T) {
	t.Parallel()
	p := newProject(t, "timeout: 1s\nrun: '"+self("helper-sleep")+"'\n")
	start := time.Now()
	if got := p.run(changed("a")); got != "app=failed" || !strings.Contains(p.output(), "stopped after 1s") {
		t.Errorf("got %q\n%s", got, p.output())
	}
	if time.Since(start) > 20*time.Second {
		t.Error("the hung command was not stopped")
	}
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
}

func get(port, path string) string {
	c := http.Client{Timeout: 2 * time.Second}
	res, err := c.Get("http://localhost:" + port + path)
	if err != nil {
		return "down"
	}
	defer res.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(res.Body)
	return b.String()
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for start := time.Now(); !ok(); time.Sleep(50 * time.Millisecond) {
		if time.Since(start) > 15*time.Second {
			t.Fatal("timed out waiting for: " + what)
		}
	}
}

func TestService(t *testing.T) {
	t.Parallel()
	port := freePort(t)
	yml := func(msg string) string {
		return "start: '" + self("helper-serve", port, msg) + "'\ncheck: http://localhost:" + port + "/\n"
	}
	p := newProject(t, yml("one"))
	if got := p.run(changed("a")); got != "app=ok" || get(port, "/") != "one" {
		t.Fatalf("start: %q, serving %q\n%s", got, get(port, "/"), p.output())
	}
	if out := p.output(); !strings.Contains(out, "app line: serving one") || !strings.Contains(out, "app up:") {
		t.Errorf("startup output is missing:\n%s", out)
	}

	p.write(FileName, yml("two"))
	if got := p.run(changed(FileName)); got != "app=ok" || get(port, "/") != "two" {
		t.Errorf("replace: %q, serving %q\n%s", got, get(port, "/"), p.output())
	}
	if l := List(p.state); len(l) != 1 || l[0].Status != "running" || l[0].Pid == 0 || !l[0].Service {
		t.Errorf("ps: %+v", l)
	}

	get(port, "/crash")
	eventually(t, "restart after a crash", func() bool { return get(port, "/") == "two" })
	if l := List(p.state); l[0].Restarts != 1 {
		t.Errorf("restarts not counted: %+v", l)
	}
	var logs bytes.Buffer
	if err := Logs(context.Background(), p.state, "", 10, false, &logs); err != nil || !strings.Contains(logs.String(), "crashing") || !strings.Contains(logs.String(), "exited with code 3; starting again") {
		t.Errorf("logs: %v\n%s", err, logs.String())
	}

	if stopped, err := Stop(context.Background(), p.state, ""); err != nil || len(stopped) != 1 {
		t.Errorf("stop: %v, %v", stopped, err)
	}
	if get(port, "/") != "down" || List(p.state)[0].Status != "stopped" {
		t.Errorf("still up after stop: %+v", List(p.state))
	}
	if started, err := Resume(p.state); len(started) != 0 || err != nil {
		t.Errorf("a stopped service must stay stopped, but %v started (%v)", started, err)
	}

	// Pretend the machine went down while the service was up.
	writeState(filepath.Join(p.state, "app"), ServiceState{Status: "running", Pid: 1})
	if l := List(p.state); l[0].Status != "down" {
		t.Errorf("after a reboot: %+v", l)
	}
	if started, err := Resume(p.state); len(started) != 1 || err != nil {
		t.Errorf("resume: %v, %v", started, err)
	}
	eventually(t, "resumed service", func() bool { return get(port, "/") == "two" })

	p.write(FileName, "tasks:\n  other: echo hi\n")
	p.run(changed(FileName))
	if get(port, "/") != "down" || !strings.Contains(p.output(), "no longer in syn.yml") {
		t.Errorf("removed service still runs\n%s", p.output())
	}
}

func TestServiceThatCannotStart(t *testing.T) {
	t.Parallel()
	p := newProject(t, "start: echo missing module && exit 4\n")
	if got := p.run(changed("a")); got != "app=failed" {
		t.Errorf("got %q", got)
	}
	if out := p.output(); !strings.Contains(out, "app line: missing module") || !strings.Contains(out, "ended right after it started: exited with code 4") {
		t.Errorf("the reason is not shown:\n%s", out)
	}
	if alive(filepath.Join(p.state, "app")) {
		t.Error("a failed service must not keep retrying")
	}
}

func TestSuggest(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		files map[string]string
		want  string
	}{
		{map[string]string{"package.json": `{"scripts":{"start":"node server.js"}}`}, "start: npm start\n"},
		{map[string]string{"package.json": `{"scripts":{"start":"x","build":"y"},"dependencies":{"a":"1"}}`, "package-lock.json": "{}"},
			"run:\n  - run: npm ci\n    when: package-lock.json   # only when this file changed\n  - npm run build\nstart: npm start\n"},
		{map[string]string{"go.mod": "module x", "main.go": "package main"}, "run: go build -o bin/APP .\nstart: ./bin/APP\n"},
		{map[string]string{"app.py": "", "requirements.txt": "flask"}, "run:\n  - run: python3 -m venv .venv && .venv/bin/pip install -r requirements.txt\n    when: requirements.txt   # only when this file changed\nstart: .venv/bin/python -u app.py\n"},
		{map[string]string{"main.c": "int main(){}"}, "run: cc -O2 -Wall -o bin-APP *.c\n"},
		{map[string]string{"compose.yaml": "", "package.json": "{}"}, "run: docker compose up -d --build\n"},
		{map[string]string{"index.html": ""}, ""},
	} {
		dir := t.TempDir()
		for name, text := range c.files {
			os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644)
		}
		s := Suggest(dir)
		if want := strings.ReplaceAll(c.want, "APP", strings.ToLower(filepath.Base(dir))); s.Text != want {
			t.Errorf("%v: got\n%s\nwant\n%s", c.files, s.Text, want)
		}
		if s.Text != "" {
			if _, err := Parse([]byte(s.Text)); err != nil {
				t.Errorf("the suggestion does not parse: %v\n%s", err, s.Text)
			}
		}
	}
}

// TestDocs reads every syn.yml in the documentation.
func TestDocs(t *testing.T) {
	block := regexp.MustCompile("(?s)```yaml\n(.*?)```")
	for _, name := range []string{"README.md", "README.zh-CN.md", "docs/syn.yml.md"} {
		data, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		found := block.FindAllStringSubmatch(text, -1)
		if len(found) < 3 {
			t.Errorf("%s: only %d examples", name, len(found))
		}
		for _, m := range found {
			if _, err := Parse([]byte(m[1])); err != nil {
				t.Errorf("%s: %v in\n%s", name, err, m[1])
			}
		}
	}
}
