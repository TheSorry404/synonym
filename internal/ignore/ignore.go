// Package ignore decides which paths take part in syncing.
//
// Rules come from four places. The first one with an opinion wins:
//
//  1. .synignore files, the deepest folder first
//  2. built-in protection for secrets and databases
//  3. .gitignore files, the deepest folder first
//  4. a built-in list of generated folders and editor leftovers
//
// Within one file the last matching line wins, as in git.
package ignore

import (
	"strings"
)

// Names of the files that hold rules.
const (
	GitFile = ".gitignore"
	SynFile = ".synignore"
)

// Decision is the outcome for one path.
type Decision int

const (
	Normal   Decision = iota // sync it
	Include                  // sync it even if it is protected or large
	Ignore                   // leave it alone and don't mention it
	Secret                   // leave it alone: the name suggests credentials
	Database                 // leave it alone: a database file
)

// DirRules holds the text of the ignore files in one folder.
type DirRules struct {
	Dir string `json:"dir"` // slash-separated, empty for the root
	Git string `json:"git,omitempty"`
	Syn string `json:"syn,omitempty"`
}

type parsed struct{ git, syn []pattern }

// Matcher answers questions about one folder tree.
type Matcher struct{ dirs map[string]parsed }

// New builds a matcher from the ignore files found in a tree.
func New(rules []DirRules) *Matcher {
	m := &Matcher{dirs: map[string]parsed{}}
	for _, r := range rules {
		m.Add(r)
	}
	return m
}

// Add registers the ignore files of one folder.
func (m *Matcher) Add(r DirRules) {
	m.dirs[r.Dir] = parsed{parse(r.Git), parse(r.Syn)}
}

// last returns the verdict of the last matching pattern: found and whether it
// was a negated ("!") one.
func last(ps []pattern, path []string, isDir bool) (found, negated bool) {
	for i := len(ps) - 1; i >= 0; i-- {
		if ps[i].match(path, isDir) {
			return true, ps[i].negate
		}
	}
	return false, false
}

// Check decides about path itself. It assumes the folders above are not ignored.
func (m *Matcher) Check(path string, isDir bool) Decision {
	parts := strings.Split(path, "/")
	search := func(pick func(parsed) []pattern) (bool, bool) {
		for depth := len(parts) - 1; depth >= 0; depth-- {
			r, ok := m.dirs[strings.Join(parts[:depth], "/")]
			if !ok {
				continue
			}
			if found, negated := last(pick(r), parts[depth:], isDir); found {
				return true, negated
			}
		}
		return false, false
	}
	if found, negated := search(func(r parsed) []pattern { return r.syn }); found {
		if negated {
			return Include
		}
		return Ignore
	}
	name := parts[len(parts)-1]
	if !isDir {
		if d := protected(name); d != Normal {
			return d
		}
	}
	if found, negated := search(func(r parsed) []pattern { return r.git }); found {
		if negated {
			return Normal
		}
		return Ignore
	}
	if found, _ := last(builtin, parts, isDir); found {
		return Ignore
	}
	return Normal
}

// Excluded reports whether the rules keep the file at path out of syncing, by
// itself or because of a folder above it.
func (m *Matcher) Excluded(path string) bool {
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && m.Check(path[:i], true) == Ignore {
			return true
		}
	}
	d := m.Check(path, false)
	return d == Ignore || d == Secret || d == Database
}

// IncludeLines returns the .synignore lines that make path sync again. Folders
// above it that are ignored have to be reopened one level at a time, because a
// rule cannot reach inside an ignored folder.
func (m *Matcher) IncludeLines(path string) []string {
	var lines []string
	reopening := false
	for i := 0; i < len(path); i++ {
		if path[i] != '/' {
			continue
		}
		if reopening = reopening || m.Check(path[:i], true) == Ignore; reopening {
			dir := escape(path[:i])
			lines = append(lines, "!/"+dir+"/", "/"+dir+"/*")
		}
	}
	return append(lines, "!/"+escape(path))
}

func escape(path string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`, "[", `\[`).Replace(path)
}

var builtin = parse(`
.git
.hg/
.svn/
.jj/
node_modules/
bower_components/
.venv/
venv/
__pycache__/
*.py[co]
.pytest_cache/
.mypy_cache/
.ruff_cache/
.tox/
.ipynb_checkpoints/
.gradle/
.next/
.nuxt/
.svelte-kit/
.turbo/
.parcel-cache/
.cache/
.terraform/
.idea/
.vs/
.DS_Store
._*
Thumbs.db
desktop.ini
~$*
*~
*.sw[op]
*.db-wal
*.db-shm
*.db-journal
*.sqlite-wal
*.sqlite-shm
*.sqlite-journal
*.sqlite3-wal
*.sqlite3-shm
*.sqlite3-journal
.syn-tmp-*
`)

var (
	secretNames = parse(`
.env
.env.*
!.env.example
!.env.sample
!.env.template
!.env.dist
!.env.defaults
*.pem
*.key
*.p12
*.pfx
*.jks
*.keystore
*.kdbx
id_rsa
id_dsa
id_ecdsa
id_ed25519
.netrc
.pgpass
credentials.json
secrets.json
secrets.toml
secrets.yaml
secrets.yml
`)
	databaseNames = parse(`
*.db
*.db3
*.sqlite
*.sqlite3
`)
)

func protected(name string) Decision {
	path := []string{name}
	if found, negated := last(secretNames, path, false); found && !negated {
		return Secret
	}
	if found, _ := last(databaseNames, path, false); found && name != "Thumbs.db" {
		return Database
	}
	return Normal
}

// Sniff looks at the first bytes of a file for content that needs the same
// protection as a telling name.
func Sniff(head []byte) Decision {
	if len(head) > 200 {
		head = head[:200]
	}
	s := string(head)
	if strings.HasPrefix(s, "SQLite format 3\x00") {
		return Database
	}
	if line, _, _ := strings.Cut(s, "\n"); strings.HasPrefix(line, "-----BEGIN ") && strings.Contains(line, "PRIVATE KEY") {
		return Secret
	}
	return Normal
}

// Patterns is a list of gitignore-style patterns used to select paths.
type Patterns []pattern

// ParsePatterns reads one pattern per string.
func ParsePatterns(lines []string) Patterns {
	return parse(strings.Join(lines, "\n"))
}

// Match reports whether the patterns select the file at path, by itself or
// through a folder above it.
func (ps Patterns) Match(path string) bool {
	parts := strings.Split(path, "/")
	for i := len(parts); i > 0; i-- {
		if found, negated := last(ps, parts[:i], i < len(parts)); found {
			return !negated
		}
	}
	return false
}
