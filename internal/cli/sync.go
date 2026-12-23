package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/scan"
)

const helpSync = `
Both sides are compared with what they had in common after the last sync:

  changed on one side          copied to the other
  deleted on one side          deleted on the other
  changed in different places  combined, line by line
  changed in the same place    left alone on both sides; see syn help resolve

The first sync only adds files, it never deletes any. A later sync that would
delete more than half of the files on a side asks first.

Options:
  --yes, -y   go ahead with large deletions without asking
  --no-run    do not run syn.yml afterwards`

func (a *app) sync(args []string) error {
	var noRun bool
	rest, err := a.options(args, map[string]any{"--no-run": &noRun})
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError(fmt.Sprintf("did not expect %q; syn always syncs the whole folder", rest[0]))
	}
	r, err := a.linked()
	if err != nil {
		return err
	}
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	_, err = a.syncOnce(s, nil, !noRun, false)
	return err
}

// syncOnce syncs, reports, and runs syn.yml. When quiet, a sync with nothing to
// do prints nothing.
func (a *app) syncOnce(s *engine.Session, choose func(string) merge.Choice, run, quiet bool) (*engine.Report, error) {
	start := time.Now()
	c, err := s.Compare(a.ctx, choose)
	if err != nil {
		return nil, err
	}
	rep, err := s.Sync(a.ctx, c, a.confirmDeletion(s))
	if errors.Is(err, engine.ErrDeclined) {
		a.tell("Nothing was changed. See what it would do with: syn status")
		return nil, errAttention
	}
	if err != nil {
		return nil, err
	}
	a.done()
	attention := a.report(s, rep, time.Since(start), quiet)
	if err := s.Release(); err != nil {
		return rep, err
	}
	if run && rep.HasTasks {
		ok, err := a.runAfter(s, rep)
		if err != nil {
			return rep, err
		}
		if !ok {
			return rep, errTasks
		}
	}
	if attention {
		return rep, errAttention
	}
	return rep, nil
}

func (a *app) confirmDeletion(s *engine.Session) func(engine.Deletion) bool {
	return func(d engine.Deletion) bool {
		if a.yes {
			return true
		}
		where := "here"
		if d.There {
			where = "on " + s.Here.Link.Name
		}
		what := fmt.Sprintf("This sync deletes %d of the %d files %s.", d.Count, d.Total, where)
		if !a.asks {
			a.tell("%s If that is right, run: syn --yes", what)
			return false
		}
		return a.confirm(what + " Go ahead?")
	}
}

const shortList = 25

// report prints what a sync did and returns whether something needs attention.
func (a *app) report(s *engine.Session, rep *engine.Report, took time.Duration, quiet bool) bool {
	other := s.Here.Link.Name
	merged := map[string]bool{}
	for _, p := range rep.Combined {
		merged[p] = true
	}
	sent, received := without(rep.Sent, rep.FailedThere), without(rep.Received, rep.FailedHere)
	a.changes("To "+other, sent, merged, shortList)
	a.changes("From "+other, received, merged, shortList)
	left := leftOuts(rep.Here, rep.There, other)
	complaints := a.capture(func() {
		for _, side := range []struct {
			where  string
			failed []replica.Failure
		}{{"on " + other, rep.FailedThere}, {"here", rep.FailedHere}} {
			for _, f := range side.failed {
				if !f.Quiet {
					a.say("%s could not change %s %s: %s", a.red("!"), name(f.Path), side.where, f.Why)
				}
			}
		}
		a.conflicts(rep.Conflicts, other)
		a.held(rep.Held)
		for _, l := range left {
			if l.problem {
				a.say("%s %s was not synced %s: %s", a.yellow("!"), name(l.path), l.where, l.why)
			}
		}
	})
	if !quiet || complaints != a.complained {
		a.done()
		fmt.Fprint(a.out, complaints)
	}
	a.complained = complaints
	a.skippedNote(s.Here, left)
	switch {
	case len(sent)+len(received) > 0:
		a.say("Synced with %s: %d sent, %d received, %s.", other, len(sent), len(received), seconds(took.Seconds()))
	case quiet:
	case len(rep.Conflicts)+len(rep.Held)+loud(rep.FailedHere)+loud(rep.FailedThere) > 0:
		a.say("Everything else is the same on both sides.")
	default:
		a.say("Nothing to do: both sides are the same.")
	}
	return len(rep.Conflicts)+loud(rep.FailedHere)+loud(rep.FailedThere) > 0
}

func loud(list []replica.Failure) int {
	n := 0
	for _, f := range list {
		if !f.Quiet {
			n++
		}
	}
	return n
}

func without(list []merge.Change, failed []replica.Failure) []merge.Change {
	bad := map[string]bool{}
	for _, f := range failed {
		bad[f.Path] = true
	}
	var out []merge.Change
	for _, c := range list {
		if !bad[c.Path] {
			out = append(out, c)
		}
	}
	return out
}

func (a *app) changes(title string, list []merge.Change, merged map[string]bool, limit int) {
	if len(list) == 0 {
		return
	}
	a.say("%s:", a.bold(title))
	for i, c := range list {
		if i == limit && len(list) > limit+3 {
			a.say("  ... and %d more", len(list)-limit)
			break
		}
		path := name(c.Path)
		if e := c.New; e == nil && c.Old.Mode == object.Dir || e != nil && e.Mode == object.Dir {
			path += "/"
		}
		switch {
		case c.New == nil:
			a.say("  %s %s", a.red("-"), path)
		case c.Old == nil:
			a.say("  %s %s", a.green("+"), path)
		case merged[c.Path]:
			a.say("  %s %s %s", a.yellow("~"), path, a.dim("(both changes combined)"))
		case c.Old.Hash == c.New.Hash:
			a.say("  %s %s %s", a.yellow("~"), path, a.dim("(permissions)"))
		default:
			a.say("  %s %s", a.yellow("~"), path)
		}
	}
}

func (a *app) conflicts(list []merge.Conflict, other string) {
	if len(list) == 0 {
		return
	}
	a.say("%s", a.bold("Changed on both sides, so left alone:"))
	for i, c := range list {
		if i == shortList && len(list) > shortList+3 {
			a.say("  ... and %d more", len(list)-i)
			break
		}
		note := ""
		describe := func(e *object.Entry) string {
			if e == nil {
				return "deleted"
			}
			return size(e.Size)
		}
		if c.Folder {
			note = "a file on one side, a folder on the other"
		} else {
			note = fmt.Sprintf("%s here, %s on %s", describe(c.Ours), describe(c.Theirs), other)
		}
		a.say("  %s %s %s", a.red("!"), name(c.Path), a.dim("("+note+")"))
	}
	first := name(list[0].Path)
	a.say("  Compare:        syn diff %s", first)
	a.say("  Keep yours:     syn resolve %s --mine", first)
	a.say("  Keep theirs:    syn resolve %s --theirs", first)
	if len(list) > 1 {
		a.say("  All at once:    syn resolve --all --mine")
	}
}

func (a *app) held(list []merge.Held) {
	for i, h := range list {
		if i == shortList && len(list) > shortList+3 {
			a.say("  ... and %d more like that", len(list)-i)
			break
		}
		a.say("%s %s was left alone: %s", a.yellow("!"), name(h.Path), h.Why)
	}
}

type leftOut struct {
	path, why string
	where     string // empty if on both sides
	problem   bool
}

// leftOuts lists what is not synced on either side and worth mentioning.
func leftOuts(here, there merge.Side, other string) []leftOut {
	why := func(k scan.Skipped) (string, bool) {
		switch k.Reason {
		case scan.Large:
			return size(k.Size) + ", over the limit of " + size(scan.DefaultMaxSize), false
		case scan.Secret:
			return "looks secret", false
		case scan.Database:
			return "database", false
		case scan.Special:
			return "not a regular file", false
		case scan.Unreadable:
			return "cannot be read", true
		case scan.Busy:
			return "kept changing", true
		case scan.BadName:
			return "its name is not valid text", true
		}
		return "", false
	}
	byPath := map[string]*leftOut{}
	add := func(list []scan.Skipped, where string) {
		for _, k := range list {
			text, problem := why(k)
			if text == "" {
				continue
			}
			path := k.Path
			if k.Dir {
				path += "/"
			}
			if old := byPath[path]; old != nil {
				old.where = ""
				old.problem = old.problem || problem
				continue
			}
			byPath[path] = &leftOut{path, text, where, problem}
		}
	}
	add(here.Skipped, "here")
	add(there.Skipped, "on "+other)
	out := make([]leftOut, 0, len(byPath))
	for _, l := range byPath {
		out = append(out, *l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out
}

// skippedNote mentions files that are not synced, but only when the list is not
// the same as last time.
func (a *app) skippedNote(r *replica.Replica, list []leftOut) {
	var key, short strings.Builder
	n := 0
	for _, l := range list {
		if l.problem {
			continue
		}
		fmt.Fprintf(&key, "%s\n", l.path)
		if n++; n <= 5 {
			if n > 1 {
				short.WriteString(", ")
			}
			fmt.Fprintf(&short, "%s (%s)", name(l.path), l.why)
		}
	}
	path := filepath.Join(r.Dir, "left-out")
	if old, _ := os.ReadFile(path); string(old) == key.String() {
		return
	}
	disk.WriteFile(path, []byte(key.String()), 0o600)
	if n > 5 {
		fmt.Fprintf(&short, " and %d more", n-5)
	}
	if n > 0 {
		a.say("Not synced: %s.\n  To sync one of them anyway: syn include <file>", short.String())
	}
}

func (a *app) status(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	r, err := a.linked()
	if err != nil {
		return err
	}
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	c, err := s.Compare(a.ctx, nil)
	if err != nil {
		return err
	}
	a.done()
	other := r.Link.Name
	a.say("%s <-> %s", r.Root, r.Link)
	merged := map[string]bool{}
	for _, p := range c.Plan.Combined {
		merged[p] = true
	}
	a.changes("To send", c.Plan.ToTheirs, merged, 1000)
	a.changes("To receive", c.Plan.ToOurs, merged, 1000)
	a.conflicts(c.Plan.Conflicts, other)
	a.held(c.Plan.Held)
	if c.Plan.Empty() && len(c.Plan.Conflicts) == 0 {
		a.say("Both sides are the same.")
	}
	if list := leftOuts(c.Here, c.There, other); len(list) > 0 {
		a.say("%s", a.bold("Not synced:"))
		for _, l := range list {
			where := ""
			if l.where != "" {
				where = ", only " + l.where
			}
			a.say("  %s %s", name(l.path), a.dim("("+l.why+where+")"))
		}
		a.say("  To sync one of them anyway: syn include <file>")
	}
	return nil
}

// selector returns a test for paths named on the command line, folders
// included, and one that reports arguments that matched nothing.
func (a *app) selector(r *replica.Replica, args []string) (match func(string) bool, unused func() []string, err error) {
	type pick struct {
		typed, path string
		used        bool
	}
	var picks []*pick
	for _, arg := range args {
		p, err := a.inFolder(r, arg)
		if err != nil {
			return nil, nil, err
		}
		picks = append(picks, &pick{typed: arg, path: p})
	}
	match = func(path string) bool {
		ok := false
		for _, p := range picks {
			if p.path == "." || path == p.path || strings.HasPrefix(path, p.path+"/") {
				p.used, ok = true, true
			}
		}
		return ok
	}
	unused = func() []string {
		var out []string
		for _, p := range picks {
			if !p.used {
				out = append(out, p.typed)
			}
		}
		return out
	}
	return match, unused, nil
}

func (a *app) diff(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	r, err := a.linked()
	if err != nil {
		return err
	}
	match, unused, err := a.selector(r, rest)
	if err != nil {
		return err
	}
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	c, err := s.Compare(a.ctx, nil)
	if err != nil {
		return err
	}
	other := r.Link.Name
	shown := 0
	show := func(path, what, minus, plus string, from, to *object.Entry) error {
		if len(rest) > 0 && !match(path) {
			return nil
		}
		shown++
		isDir := func(e *object.Entry) bool { return e != nil && e.Mode == object.Dir }
		x, y, err := s.Contents(noDir(from), noDir(to), path)
		if err != nil {
			return err
		}
		a.say("%s", a.bold(fmt.Sprintf("%s: %s  (- %s, + %s)", name(path), what, minus, plus)))
		switch {
		case isDir(from) || isDir(to):
			a.say("  an empty folder on one side")
		case !merge.IsText(x) || !merge.IsText(y):
			a.say("  not text: %s and %s", size(int64(len(x))), size(int64(len(y))))
		default:
			nameA, nameB := "a/"+path, "b/"+path
			if from == nil {
				nameA = "/dev/null"
			}
			if to == nil {
				nameB = "/dev/null"
			}
			for _, line := range strings.SplitAfter(merge.Unified(nameA, nameB, x, y), "\n") {
				line = strings.TrimSuffix(line, "\n")
				switch {
				case line == "":
				case line[0] == '+':
					a.say("%s", a.green(line))
				case line[0] == '-':
					a.say("%s", a.red(line))
				case line[0] == '@':
					a.say("%s", a.cyan(line))
				default:
					a.say("%s", line)
				}
			}
		}
		return nil
	}
	for _, x := range c.Plan.Conflicts {
		if x.Folder {
			if len(rest) == 0 || match(x.Path) {
				shown++
				a.say("%s", a.bold(name(x.Path)+": a file on one side, a folder on the other"))
			}
			continue
		}
		if err := show(x.Path, "changed on both sides", other, "here", x.Theirs, x.Ours); err != nil {
			return err
		}
	}
	for _, x := range c.Plan.ToTheirs {
		if err := show(x.Path, "to send", other, "here", x.Old, x.New); err != nil {
			return err
		}
	}
	for _, x := range c.Plan.ToOurs {
		if err := show(x.Path, "to receive", "here", other, x.Old, x.New); err != nil {
			return err
		}
	}
	a.done()
	if names := unused(); len(names) > 0 {
		a.say("No differences in %s.", strings.Join(names, ", "))
	} else if shown == 0 {
		a.say("Both sides are the same.")
	}
	return nil
}

func noDir(e *object.Entry) *object.Entry {
	if e != nil && e.Mode == object.Dir {
		return nil
	}
	return e
}

const helpResolve = `
When a file was changed in the same place on both sides, synonym leaves both
versions where they are until you choose:

  syn diff config.json               look at the differences
  syn resolve config.json --mine     your version replaces the other one
  syn resolve config.json --theirs   the other version replaces yours
  syn resolve --all --mine           the same for every such file

To combine them by hand, edit your file until it is right and then keep yours.
Everything else is synced as usual at the same time. The version that is
replaced stays in the history; syn undo brings it back.`

func (a *app) resolve(args []string) error {
	var mine, theirs, all, noRun bool
	rest, err := a.options(args, map[string]any{"--mine": &mine, "--theirs": &theirs, "--all": &all, "--no-run": &noRun})
	if err != nil {
		return err
	}
	if mine == theirs {
		return usageError("say which version to keep: --mine or --theirs")
	}
	if all == (len(rest) > 0) {
		return usageError("name the files to settle, or use --all")
	}
	r, err := a.linked()
	if err != nil {
		return err
	}
	match, unused, err := a.selector(r, rest)
	if err != nil {
		return err
	}
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	choice := merge.Ours
	if theirs {
		choice = merge.Theirs
	}
	_, err = a.syncOnce(s, func(path string) merge.Choice {
		if all || match(path) {
			return choice
		}
		return merge.Undecided
	}, !noRun, false)
	if err == nil || errors.Is(err, errAttention) {
		for _, n := range unused() {
			a.say("%s was not changed on both sides, so there was nothing to choose.", n)
		}
	}
	return err
}

const helpWatch = `
Looks for changes here every second and syncs as soon as they settle. Changes on
the other side usually arrive within ten seconds. If something in syn.yml fails,
it waits for your next change instead of trying the same again. Stop it with
Ctrl-C.`

func (a *app) watch(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	r, err := a.linked()
	if err != nil {
		return err
	}
	for wait := 5 * time.Second; ; wait = min(2*wait, time.Minute) {
		start := time.Now()
		err := a.watchOnce(r)
		if a.ctx.Err() != nil {
			a.done()
			return nil
		}
		if errors.Is(err, errAttention) {
			return err
		}
		if time.Since(start) > 5*time.Minute {
			wait = 5 * time.Second
		}
		a.tell("%s\nTrying again in %s.", a.explain(err), wait)
		select {
		case <-a.ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
}

func (a *app) watchOnce(r *replica.Replica) error {
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	var (
		last, seen object.Hash // the folder after the last sync, and a moment ago
		full       time.Time   // when to ask the other side for changes
		stuck      = a.stuck
	)
	sync := func(quiet bool) error {
		start := time.Now()
		rep, err := a.syncOnce(s, nil, true, quiet)
		last, seen = r.Tree, r.Tree
		full = time.Now().Add(max(10*time.Second, 30*time.Since(start)))
		a.stuck = object.Hash{}
		if errors.Is(err, errTasks) {
			// Trying again would only fail again, or worse, bring back the
			// version that was just rolled back.
			a.stuck = r.Tree
			a.tell("%s", a.dim("Waiting for you to change something here."))
		}
		if rep != nil && errors.Is(err, errAttention) {
			return nil // it was reported; the rest keeps syncing
		}
		return err
	}
	if err := a.look(r); err != nil {
		return err
	}
	if last, seen = r.Tree, r.Tree; r.Tree != stuck {
		if err := sync(false); err != nil {
			return err
		}
	}
	a.tell("%s", a.dim("Watching for changes. Stop with Ctrl-C."))
	pause := time.Second
	for {
		select {
		case <-a.ctx.Done():
			return a.ctx.Err()
		case <-time.After(pause):
		}
		start := time.Now()
		if err := a.look(r); err != nil {
			return err
		}
		pause = max(time.Second, 5*time.Since(start))
		settled := r.Tree == seen
		seen = r.Tree
		if r.Tree == last && (r.Tree == a.stuck || time.Now().Before(full)) || r.Tree != last && !settled {
			continue
		}
		if err := sync(true); err != nil {
			return err
		}
	}
}

// look scans the folder here.
func (a *app) look(r *replica.Replica) error {
	if err := r.Lock(a.ctx); err != nil {
		return err
	}
	defer r.Unlock()
	return r.Scan(nil, nil)
}

func (a *app) log(args []string) error {
	n := 20
	rest, err := a.options(args, map[string]any{"-n": &n})
	if err != nil {
		return err
	}
	r, err := a.folder()
	if err != nil {
		return err
	}
	events, err := r.History()
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		e, err := pick(events, rest[0])
		if err != nil {
			return err
		}
		return a.logOne(r, e)
	}
	if len(events) == 0 {
		a.say("Nothing has happened yet.")
		return nil
	}
	undone := map[string]bool{}
	for _, e := range events {
		undone[e.Undoes] = true
	}
	for i := len(events) - 1; i >= max(0, len(events)-n); i-- {
		e := events[i]
		text := title(e)
		if undone[e.ID] {
			text += a.dim(" (taken back)")
		}
		a.say("%s  %s  %s", a.yellow(e.ID[:6]), e.Time.Local().Format("2006-01-02 15:04"), text)
	}
	return nil
}

func title(e replica.Event) string {
	counts := func(out, in string) string {
		var parts []string
		if e.Out > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", e.Out, out))
		}
		if e.In > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", e.In, in))
		}
		if len(parts) == 0 {
			return "nothing changed"
		}
		return strings.Join(parts, ", ")
	}
	switch e.Kind {
	case "sync":
		return fmt.Sprintf("synced with %s: %s", e.With, counts("sent", "received"))
	case "undo":
		if e.With == "" {
			return "took back " + short(e.Undoes)
		}
		return fmt.Sprintf("took back %s: %s", short(e.Undoes), counts("put back on "+e.With, "put back here"))
	case "restore":
		return fmt.Sprintf("restored %s from %s", plural(e.In, "file"), short(e.Note))
	}
	return e.Kind
}

func short(id string) string { return id[:min(6, len(id))] }

// pick finds an event by the beginning of its ID.
func pick(events []replica.Event, id string) (replica.Event, error) {
	var found []replica.Event
	for _, e := range events {
		if strings.HasPrefix(e.ID, strings.ToLower(id)) {
			found = append(found, e)
		}
	}
	switch len(found) {
	case 0:
		return replica.Event{}, fmt.Errorf("there is no entry %q in the history; see syn log", id)
	case 1:
		return found[0], nil
	}
	return replica.Event{}, fmt.Errorf("%q fits several entries; type more of it", id)
}

func (a *app) logOne(r *replica.Replica, e replica.Event) error {
	if err := r.Lock(a.ctx); err != nil {
		return err
	}
	defer r.Unlock()
	load := func(h object.Hash) (object.Files, error) {
		if h.IsZero() {
			return object.Files{}, nil
		}
		return r.Load(h)
	}
	var states [4]object.Files
	for i, h := range []object.Hash{e.PeerBefore, e.PeerAfter, e.Before, e.After} {
		var err error
		if states[i], err = load(h); err != nil {
			return fmt.Errorf("the details of %s are no longer kept", short(e.ID))
		}
	}
	a.say("%s  %s  %s", a.yellow(e.ID), e.Time.Local().Format("2006-01-02 15:04:05"), title(e))
	a.changes("On "+e.With, replica.Diff(states[0], states[1]), nil, 1000)
	a.changes("Here", replica.Diff(states[2], states[3]), nil, 1000)
	return nil
}

const helpUndo = `
Files that the last sync changed go back to what they were before it, here and on
the other side. Files that were edited since are left alone.

Your own edits are not lost: they are still here, and the next sync sends them
again. So undo gives you time to fix something that turned out to be broken.
Running undo again takes back the sync before that one.`

func (a *app) undo(args []string) error {
	var noRun bool
	rest, err := a.options(args, map[string]any{"--no-run": &noRun})
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError("undo always takes back the last sync; to go further back, see syn help restore")
	}
	r, err := a.folder()
	if err != nil {
		return err
	}
	events, err := r.History()
	if err != nil {
		return err
	}
	e, ok := engine.LastUndoable(events)
	if !ok {
		return errors.New("there is nothing to take back")
	}
	if e.Kind == "restore" {
		return a.undoRestore(r, e)
	}
	if r, err = a.linked(); err != nil {
		return err
	}
	s, err := a.connect(r, false)
	if err != nil {
		return err
	}
	defer s.Close()
	u, err := s.Undo(a.ctx, e, false)
	if err != nil {
		return err
	}
	a.done()
	other := r.Link.Name
	a.putBack(other, u.There, u.KeptThere, u.FailedThere)
	a.putBack("this machine", u.Here, u.KeptHere, u.FailedHere)
	a.say("Took back the sync of %s. The next syn starts again from there, so first fix what was wrong.", e.Time.Local().Format("2006-01-02 15:04"))
	if err := s.Release(); err != nil {
		return err
	}
	if !noRun && u.HasTasks && !s.There.NoTasks && len(u.There) > 0 {
		reply, err := s.Run(u.There, nil, false, false, a.printer(other))
		if err != nil {
			return err
		}
		if failed(reply.Results) {
			return errAttention
		}
	}
	return nil
}

func (a *app) putBack(where string, back, kept []string, failed []replica.Failure) {
	if len(back) > 0 {
		a.say("%s", a.bold("Put back on "+where+":"))
	}
	for i, p := range back {
		if i == shortList && len(back) > shortList+3 {
			a.say("  ... and %d more", len(back)-i)
			break
		}
		a.say("  %s", name(p))
	}
	for _, p := range kept {
		a.say("%s %s was edited on %s since then, so it was left alone", a.yellow("!"), name(p), where)
	}
	for _, f := range failed {
		if !f.Quiet {
			a.say("%s could not put back %s on %s: %s", a.red("!"), name(f.Path), where, f.Why)
		}
	}
}

func (a *app) undoRestore(r *replica.Replica, e replica.Event) error {
	if err := r.Lock(a.ctx); err != nil {
		return err
	}
	defer r.Unlock()
	if err := r.Scan(nil, nil); err != nil {
		return err
	}
	before := r.Tree
	back, kept, failed, err := r.Revert(e)
	if err != nil {
		return err
	}
	a.putBack("this machine", back, kept, failed)
	a.say("Took back the restore of %s.", e.Time.Local().Format("2006-01-02 15:04"))
	return r.Record(replica.Event{ID: replica.RandomID(), Kind: "undo", Undoes: e.ID, Before: before, After: r.Tree, In: len(back)})
}

const helpRestore = `
Takes files from the history: the state this folder had right after the sync with
that id, as listed by syn log. Without file names the whole folder goes back.

Only this machine changes. Run syn afterwards to bring the other side along, or
syn undo if you changed your mind. The history reaches back 30 days.`

func (a *app) restore(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageError("say which entry of syn log to go back to")
	}
	r, err := a.folder()
	if err != nil {
		return err
	}
	events, err := r.History()
	if err != nil {
		return err
	}
	e, err := pick(events, rest[0])
	if err != nil {
		return err
	}
	match, unused, err := a.selector(r, rest[1:])
	if err != nil {
		return err
	}
	if err := r.Lock(a.ctx); err != nil {
		return err
	}
	defer r.Unlock()
	if err := r.Scan(nil, nil); err != nil {
		return err
	}
	plan := func() (out []merge.Change, missing bool, err error) {
		then, err := r.Load(e.After)
		if err != nil {
			return nil, false, fmt.Errorf("that state is no longer kept: %w", err)
		}
		rules := engine.Ignored(r)
		for _, c := range replica.Diff(r.Files, then) {
			// What is ignored by now is none of our business.
			if len(rest) > 1 && !match(c.Path) || rules.Excluded(c.Path) {
				continue
			}
			out = append(out, c)
			missing = missing || c.New != nil && c.New.Mode != object.Dir && !r.HasContent(c.New.Hash)
		}
		return out, missing, nil
	}
	list, missing, err := plan()
	if err != nil {
		return err
	}
	if missing && r.Link != nil {
		// Large files are only kept where they were replaced.
		r.Unlock()
		s, err := a.connect(r, false)
		if err != nil {
			return fmt.Errorf("some of the old files are only kept on %s: %w", r.Link.Name, err)
		}
		defer s.Close()
		if _, err := s.Compare(a.ctx, nil); err != nil {
			return err
		}
		if list, _, err = plan(); err != nil {
			return err
		}
		if err := s.FetchFor(list); err != nil {
			return err
		}
	}
	a.done()
	if names := unused(); len(rest) > 1 && len(names) > 0 {
		a.say("Unchanged since then, or not known: %s", strings.Join(names, ", "))
	}
	if len(list) == 0 {
		a.say("Nothing to restore: everything is as it was then.")
		return nil
	}
	if len(rest) == 1 && !a.yes {
		a.changes("This changes", list, nil, shortList)
		if !a.asks {
			return errors.New("to confirm, run it again with --yes")
		}
		if !a.confirm("Go ahead?") {
			return errAttention
		}
	}
	before := r.Tree
	bad, err := r.Apply(list)
	if err != nil {
		return err
	}
	done := without(list, bad)
	a.changes("Restored", done, nil, shortList)
	a.putBack("this machine", nil, nil, bad)
	if len(done) > 0 {
		a.say("Run syn to bring the other side along, or syn undo to go back.")
	}
	return r.Record(replica.Event{ID: replica.RandomID(), Kind: "restore", Note: e.ID, Before: before, After: r.Tree, In: len(done)})
}
