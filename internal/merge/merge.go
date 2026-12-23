// Package merge decides what a sync has to do.
//
// It compares both sides with the state they last agreed on. That third state
// is what tells "deleted here" from "created there". The result is a list of
// changes for each side; nothing is touched here.
package merge

import (
	"sort"
	"strings"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/scan"
	"github.com/TheSorry404/synonym/internal/store"
)

// Change replaces what one side has at a path. A nil entry means nothing there.
type Change struct {
	Path string        `json:"p"`
	Old  *object.Entry `json:"o,omitempty"`
	New  *object.Entry `json:"n,omitempty"`
}

// Conflict is a path both sides changed in ways that cannot be combined. Each
// side keeps its own version until someone chooses.
type Conflict struct {
	Path         string
	Ours, Theirs *object.Entry
	// Folder is set when one side has a file where the other has a folder.
	Folder bool
}

// Held is a path that differs but was left alone.
type Held struct {
	Path string
	Why  string
}

// Side describes one of the two folders.
type Side struct {
	Name    string // for messages, "here" or the name of the other machine
	Files   object.Files
	Skipped []scan.Skipped
	Rules   []ignore.DirRules
	Fold    bool // the file system ignores letter case
	Windows bool // file names must follow Windows' rules
}

// Choice settles a conflict.
type Choice int

const (
	Undecided Choice = iota
	Ours
	Theirs
)

// Options tunes a merge.
type Options struct {
	// Text combines two edits of the same file. If nil, files that could be
	// combined are listed in Plan.Texts instead.
	Text func(path string, base, ours, theirs object.Entry) (*object.Entry, error)
	// Choose settles conflicts. Nil leaves them all undecided.
	Choose func(path string) Choice
}

// Plan is the outcome of a merge.
type Plan struct {
	ToOurs, ToTheirs []Change
	Conflicts        []Conflict
	Held             []Held
	Combined         []string       // files whose edits were merged line by line
	Texts            []TextConflict // only without Options.Text
}

// TextConflict names the contents needed to try a line-by-line merge.
type TextConflict struct {
	Path               string
	Base, Ours, Theirs object.Entry
}

// Empty reports whether the plan changes nothing.
func (p *Plan) Empty() bool { return len(p.ToOurs) == 0 && len(p.ToTheirs) == 0 }

type side struct {
	Side
	match *ignore.Matcher
	skip  map[string]bool // paths left out by the scan; true for folders
}

func newSide(s Side) *side {
	out := &side{s, ignore.New(s.Rules), map[string]bool{}}
	for _, k := range s.Skipped {
		out.skip[k.Path] = k.Dir
	}
	return out
}

// holds reports whether this side must not be touched at path: something is
// there that was left out, or its rules exclude the path.
func (s *side) holds(path string, present bool) bool {
	if _, ok := s.skip[path]; ok {
		return true
	}
	if len(s.skip) > 0 {
		for i := 0; i < len(path); i++ {
			if path[i] == '/' && s.skip[path[:i]] {
				return true
			}
		}
	}
	return !present && s.match.Excluded(path)
}

// Merge plans a sync.
func Merge(base object.Files, ours, theirs Side, opt Options) (*Plan, error) {
	o, t := newSide(ours), newSide(theirs)
	plan := &Plan{}
	toOurs, toTheirs := map[string]Change{}, map[string]Change{}
	choose := func(path string) Choice {
		if opt.Choose == nil {
			return Undecided
		}
		return opt.Choose(path)
	}

	for _, path := range union(base, o.Files, t.Files) {
		eb, eo, et := base.Get(path), o.Files.Get(path), t.Files.Get(path)
		if object.Same(eo, et) {
			continue
		}
		if o.holds(path, eo != nil) || t.holds(path, et != nil) {
			continue // the scan already reports what it left out
		}
		sendOurs := func() { toTheirs[path] = Change{path, et, eo} }
		takeTheirs := func() { toOurs[path] = Change{path, eo, et} }
		switch {
		case object.Same(eb, et):
			sendOurs()
			continue
		case object.Same(eb, eo):
			takeTheirs()
			continue
		case eo == nil: // deleted here but edited there: keep the edit
			takeTheirs()
			continue
		case et == nil:
			sendOurs()
			continue
		}
		if m := mergeParts(eb, eo, et); m != nil {
			if *m != *eo {
				toOurs[path] = Change{path, eo, m}
			}
			if *m != *et {
				toTheirs[path] = Change{path, et, m}
			}
			continue
		}
		if c := choose(path); c == Ours {
			sendOurs()
			continue
		} else if c == Theirs {
			takeTheirs()
			continue
		}
		if eb != nil && mergeable(eb, eo, et) {
			if opt.Text == nil {
				plan.Texts = append(plan.Texts, TextConflict{path, *eb, *eo, *et})
			} else {
				m, err := opt.Text(path, *eb, *eo, *et)
				if err != nil {
					return nil, err
				}
				if m != nil {
					if *m != *eo {
						toOurs[path] = Change{path, eo, m}
					}
					if *m != *et {
						toTheirs[path] = Change{path, et, m}
					}
					plan.Combined = append(plan.Combined, path)
					continue
				}
			}
		}
		plan.Conflicts = append(plan.Conflicts, Conflict{Path: path, Ours: eo, Theirs: et})
	}

	plan.separate(o, t, toOurs, toTheirs, choose)
	plan.checkNames(o, toOurs)
	plan.checkNames(t, toTheirs)
	fillFolders(o, toOurs)
	fillFolders(t, toTheirs)
	plan.ToOurs, plan.ToTheirs = sorted(toOurs), sorted(toTheirs)
	sort.Slice(plan.Conflicts, func(i, j int) bool { return plan.Conflicts[i].Path < plan.Conflicts[j].Path })
	sort.Slice(plan.Held, func(i, j int) bool { return plan.Held[i].Path < plan.Held[j].Path })
	return plan, nil
}

func union(sets ...object.Files) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range sets {
		for p := range s {
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	sort.Strings(out)
	return out
}

func sorted(m map[string]Change) []Change {
	out := make([]Change, 0, len(m))
	for _, c := range m {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// mergeParts settles files where the two sides changed different things: one the
// content and the other the executable bit, or both the same content.
func mergeParts(b, o, t *object.Entry) *object.Entry {
	if !o.IsFile() || !t.IsFile() {
		return nil
	}
	m := *o
	switch {
	case o.Hash == t.Hash:
	case b == nil || !b.IsFile():
		return nil
	case b.Hash == o.Hash:
		m = *t
	case b.Hash != t.Hash:
		return nil
	}
	m.Mode = MergeMode(b, o, t)
	return &m
}

// MergeMode combines the executable bit of two files: whichever side changed it
// wins, and without a common state executable wins.
func MergeMode(b, o, t *object.Entry) object.Mode {
	if o.Mode == t.Mode {
		return o.Mode
	}
	if b != nil && b.Mode == object.Exec {
		return object.File
	}
	return object.Exec
}

func mergeable(es ...*object.Entry) bool {
	for _, e := range es {
		if !e.IsFile() || e.Size > store.SmallLimit {
			return false
		}
	}
	return true
}

// apply returns the paths a side has once the changes are made.
func apply(files object.Files, changes map[string]Change) map[string]bool {
	out := make(map[string]bool, len(files))
	for p := range files {
		out[p] = true
	}
	for p, c := range changes {
		if c.New == nil {
			delete(out, p)
		} else {
			out[p] = true
		}
	}
	return out
}

// separate finds places where one side would end up with a file and a folder of
// the same name, and turns each into a single conflict.
func (plan *Plan) separate(o, t *side, toOurs, toTheirs map[string]Change, choose func(string) Choice) {
	clashes := map[string]bool{}
	for _, s := range []struct {
		side    *side
		changes map[string]Change
	}{{o, toOurs}, {t, toTheirs}} {
		if len(s.changes) == 0 {
			continue
		}
		have := apply(s.side.Files, s.changes)
		for p := range have {
			for i := 0; i < len(p); i++ {
				if p[i] != '/' || !have[p[:i]] {
					continue
				}
				// An empty folder that gains files is not a clash.
				if e := entryAfter(s.side.Files, s.changes, p[:i]); e != nil && e.Mode != object.Dir {
					clashes[p[:i]] = true
				}
			}
		}
	}
	names := make([]string, 0, len(clashes))
	for p := range clashes {
		names = append(names, p)
	}
	sort.Strings(names)
	done := ""
	for _, p := range names {
		if done != "" && strings.HasPrefix(p, done+"/") {
			continue
		}
		done = p
		under := func(q string) bool { return q == p || strings.HasPrefix(q, p+"/") }
		for _, m := range []map[string]Change{toOurs, toTheirs} {
			for q := range m {
				if under(q) {
					delete(m, q)
				}
			}
		}
		kept := plan.Conflicts[:0]
		for _, c := range plan.Conflicts {
			if !under(c.Path) {
				kept = append(kept, c)
			}
		}
		plan.Conflicts = kept
		c := choose(p)
		if c == Undecided {
			plan.Conflicts = append(plan.Conflicts, Conflict{Path: p, Ours: o.Files.Get(p), Theirs: t.Files.Get(p), Folder: true})
			continue
		}
		for _, q := range union(o.Files, t.Files) {
			eo, et := o.Files.Get(q), t.Files.Get(q)
			if !under(q) || object.Same(eo, et) || o.holds(q, eo != nil) || t.holds(q, et != nil) {
				continue
			}
			if c == Ours {
				toTheirs[q] = Change{q, et, eo}
			} else {
				toOurs[q] = Change{q, eo, et}
			}
		}
	}
}

// fillFolders drops empty folders from the changes if the side has files in them
// anyway.
func fillFolders(s *side, changes map[string]Change) {
	redundant := func(p string) bool {
		c, ok := changes[p]
		return ok && c.Old == nil && c.New != nil && c.New.Mode == object.Dir
	}
	any := false
	for p := range changes {
		any = any || redundant(p)
	}
	if !any {
		return
	}
	for p := range apply(s.Files, changes) {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' && redundant(p[:i]) {
				delete(changes, p[:i])
			}
		}
	}
}

func entryAfter(files object.Files, changes map[string]Change, p string) *object.Entry {
	if c, ok := changes[p]; ok {
		return c.New
	}
	return files.Get(p)
}

// checkNames drops new paths that the side's file system cannot hold.
func (plan *Plan) checkNames(s *side, changes map[string]Change) {
	hold := func(path, why string) {
		delete(changes, path)
		plan.Held = append(plan.Held, Held{path, why})
	}
	var added []string
	for p, c := range changes {
		if c.New == nil || c.Old != nil {
			continue
		}
		switch {
		case !object.ValidPath(p) || insideGit(p) && s.match.Check(p, false) != ignore.Include:
			hold(p, "refused: this name is not safe to create")
		case s.Windows && !windowsName(p):
			hold(p, "this name is not allowed on Windows ("+s.Name+")")
		default:
			added = append(added, p)
		}
	}
	if !s.Fold {
		return
	}
	// Remember how every name on the way to a remaining file is spelled.
	sort.Strings(added)
	isNew := map[string]bool{}
	for _, p := range added {
		isNew[p] = true
	}
	spelling := map[string]string{}
	learn := func(p string) (clash string) {
		for i := 0; i <= len(p); i++ {
			if i < len(p) && p[i] != '/' {
				continue
			}
			key := strings.ToLower(p[:i])
			if have, ok := spelling[key]; ok && have != p[:i] {
				return have
			}
		}
		for i := 0; i <= len(p); i++ {
			if i == len(p) || p[i] == '/' {
				spelling[strings.ToLower(p[:i])] = p[:i]
			}
		}
		return ""
	}
	for p := range apply(s.Files, changes) {
		if !isNew[p] {
			learn(p)
		}
	}
	for _, p := range added {
		if have := learn(p); have != "" {
			hold(p, "differs only in letter case from "+have+", which "+s.Name+" cannot tell apart")
		}
	}
}

// insideGit catches every spelling of .git that some file system would accept.
// Files planted there could run commands.
func insideGit(path string) bool {
	for _, c := range strings.Split(path, "/") {
		c = strings.ToLower(strings.TrimRight(c, ". "))
		if c == ".git" || c == "git~1" || strings.HasPrefix(c, ".git:") {
			return true
		}
	}
	return false
}

func windowsName(path string) bool {
	for _, c := range strings.Split(path, "/") {
		if strings.ContainsAny(c, `<>:"|?*\`) || strings.HasSuffix(c, ".") || strings.HasSuffix(c, " ") {
			return false
		}
		for i := 0; i < len(c); i++ {
			if c[i] < ' ' {
				return false
			}
		}
		stem, _, _ := strings.Cut(strings.ToUpper(c), ".")
		switch strings.TrimRight(stem, " ") {
		case "CON", "PRN", "AUX", "NUL",
			"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
			"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
			return false
		}
	}
	return true
}

// Agree computes the new common state from what each side has after a sync.
// Where they still differ, the old common state stays, so the next sync sees
// the difference again.
func Agree(base, ours, theirs object.Files) object.Files {
	out := object.Files{}
	for _, p := range union(base, ours, theirs) {
		o, t := ours.Get(p), theirs.Get(p)
		e := base.Get(p)
		if object.Same(o, t) {
			e = o
		}
		if e != nil {
			out[p] = *e
		}
	}
	// The result has to be something a folder can hold. Forgetting an entry is
	// always safe: without a common state nothing is ever deleted.
	for p := range out {
		for i := 0; i < len(p); i++ {
			if p[i] == '/' {
				delete(out, p[:i])
			}
		}
	}
	return out
}

// Common returns the entries two records of the common state share. If an
// interrupted sync left them different, only this part can be trusted.
func Common(a, b object.Files) object.Files {
	out := object.Files{}
	for p, e := range a {
		if other, ok := b[p]; ok && other == e {
			out[p] = e
		}
	}
	return out
}
