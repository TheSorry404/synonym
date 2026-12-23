package ignore

import (
	"bytes"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDecisions(t *testing.T) {
	m := New([]DirRules{
		{Dir: "", Git: "*.log\n/dist\nsecret-ish/\n", Syn: "!keep.log\n!.env.production\n!data/app.db\nnotes/\n"},
		{Dir: "sub", Git: "!debug.log\n"},
	})
	for _, c := range []struct {
		path string
		dir  bool
		want Decision
	}{
		{"index.html", false, Normal},
		{"a.log", false, Ignore},
		{"keep.log", false, Include},
		{"sub/debug.log", false, Normal},
		{"sub/other.log", false, Ignore},
		{"dist", true, Ignore},
		{"sub/dist", true, Normal},
		{"notes", true, Ignore},
		{"notes", false, Normal},
		{"node_modules", true, Ignore},
		{"sub/node_modules", true, Ignore},
		{".git", true, Ignore},
		{".git", false, Ignore}, // a worktree has a .git file
		{".env", false, Secret},
		{"sub/.env.local", false, Secret},
		{".env.example", false, Normal},
		{".env.production", false, Include},
		{"server.key", false, Secret},
		{"id_ed25519", false, Secret},
		{"id_ed25519.pub", false, Normal},
		{"data/app.db", false, Include},
		{"data/other.db", false, Database},
		{"x.sqlite3", false, Database},
		{"x.sqlite3-wal", false, Ignore},
		{"travel-journal", true, Normal},
		{"Thumbs.db", false, Ignore},
	} {
		if got := m.Check(c.path, c.dir); got != c.want {
			t.Errorf("Check(%q, dir=%v) = %v, want %v", c.path, c.dir, got, c.want)
		}
	}
	for path, want := range map[string]bool{
		"node_modules/a/b.js": true,
		"src/a.js":            false,
		"dist/app.js":         true,
		"src/.env":            true,
	} {
		if got := m.Excluded(path); got != want {
			t.Errorf("Excluded(%q) = %v, want %v", path, got, want)
		}
	}
}

func TestIncludeLines(t *testing.T) {
	rules := DirRules{Git: "/build/\n"}
	for _, path := range []string{".env", "build/out/app.bin", "node_modules/x/y.js", "we[ir]d*.db"} {
		m := New([]DirRules{rules})
		if !m.Excluded(path) {
			t.Fatalf("%s should start out excluded", path)
		}
		withSyn := rules
		withSyn.Syn = strings.Join(m.IncludeLines(path), "\n")
		m = New([]DirRules{withSyn})
		if m.Excluded(path) {
			t.Errorf("%s is still excluded with\n%s", path, withSyn.Syn)
		}
		if sibling := filepath.ToSlash(filepath.Join(filepath.Dir(path), "sibling.txt")); strings.Contains(path, "/") && !m.Excluded(sibling) {
			t.Errorf("including %s also let %s through", path, sibling)
		}
	}
}

func TestSniff(t *testing.T) {
	if Sniff([]byte("SQLite format 3\x00rest")) != Database {
		t.Error("SQLite header not recognized")
	}
	if Sniff([]byte("-----BEGIN OPENSSH PRIVATE KEY-----\nabc")) != Secret {
		t.Error("private key not recognized")
	}
	if Sniff([]byte("-----BEGIN CERTIFICATE-----\nabc")) != Normal {
		t.Error("a certificate is not a secret")
	}
}

// TestAgainstGit compares the matcher with git itself on random rules and paths.
func TestAgainstGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	saved := builtin
	builtin = nil
	defer func() { builtin = saved }()

	rng := rand.New(rand.NewSource(1))
	pick := func(from ...string) string { return from[rng.Intn(len(from))] }
	component := func() string {
		return pick("a", "b", "ab", "abc", "foo", "foo.txt", "a.txt", "b.c", "x y", "[a]", "-", "A", "d")
	}
	path := func() string {
		parts := make([]string, 1+rng.Intn(4))
		for i := range parts {
			parts[i] = component()
		}
		return strings.Join(parts, "/")
	}
	patternPart := func() string {
		return pick("a", "b", "ab", "abc", "foo", "foo.txt", "*.txt", "*", "**", "a*", "*b", "?", "?b", "[ab]", "[!a]", "[^a]b",
			"[a-c]*", "f*o", `\a`, "[[:alpha:]]", "x y", `\[a\]`, "a**b", "*.*", "[]a]", "[a-]", "A")
	}
	line := func() string {
		parts := make([]string, 1+rng.Intn(3))
		for i := range parts {
			parts[i] = patternPart()
		}
		s := strings.Join(parts, "/")
		if rng.Intn(4) == 0 {
			s = "/" + s
		}
		if rng.Intn(4) == 0 {
			s += "/"
		}
		if rng.Intn(4) == 0 {
			s = "!" + s
		}
		if rng.Intn(12) == 0 {
			s += "  "
		}
		return s
	}
	lines := func() string {
		out := make([]string, 1+rng.Intn(5))
		for i := range out {
			out[i] = line()
		}
		return strings.Join(out, "\n") + "\n"
	}

	rounds := 60
	if testing.Short() {
		rounds = 15
	}
	repo := t.TempDir()
	git := func(stdin string, args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "core.ignorecase=false", "-c", "core.excludesFile="}, args...)...)
		cmd.Dir = repo
		cmd.Stdin = strings.NewReader(stdin)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		if err := cmd.Run(); err != nil && cmd.ProcessState.ExitCode() != 1 {
			t.Fatalf("git %v: %v\n%s", args, err, errOut.String())
		}
		return out.String()
	}
	git("", "init", "-q")
	compared := 0
	for round := 0; round < rounds; round++ {
		rules := []DirRules{{Dir: "", Git: lines()}}
		if rng.Intn(2) == 0 {
			// "d" has no uppercase twin among the components, so this also
			// holds on file systems that ignore case.
			rules = append(rules, DirRules{Dir: "d", Git: lines()})
		}
		os.RemoveAll(filepath.Join(repo, "d"))
		for _, r := range rules {
			dir := filepath.Join(repo, filepath.FromSlash(r.Dir))
			os.MkdirAll(dir, 0o755)
			if err := os.WriteFile(filepath.Join(dir, GitFile), []byte(r.Git), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		// Only ask about paths below at least one folder: git looks at the disk
		// to decide whether a top-level name is a folder.
		var paths []string
		seen := map[string]bool{}
		for len(paths) < 60 {
			p := path()
			if !strings.Contains(p, "/") || seen[p] {
				continue
			}
			seen[p] = true
			paths = append(paths, p)
		}
		got := map[string]bool{}
		for _, p := range strings.Split(git(strings.Join(paths, "\x00")+"\x00", "check-ignore", "--no-index", "--stdin", "-z"), "\x00") {
			got[p] = true
		}
		m := New(rules)
		for _, p := range paths {
			compared++
			if m.Excluded(p) != got[p] {
				t.Errorf("round %d: %q: ours %v, git %v\nroot rules:\n%s\nall: %q", round, p, m.Excluded(p), got[p], rules[0].Git, rules)
			}
		}
		if t.Failed() {
			return
		}
	}
	t.Logf("compared %d decisions with git", compared)
}
