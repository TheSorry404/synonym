package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
)

// runner is where tasks run: on the other side of a link, or right here when
// this is the server.
type runner interface {
	Run(changed, only []string, all, force bool, emit func(tasks.Event)) (*engine.RunReply, error)
	Tasks() ([]tasks.Info, error)
	StopTasks(name string) ([]string, error)
	Logs(name string, lines int, follow bool, w io.Writer) error
}

type local struct {
	ctx context.Context
	r   *replica.Replica
}

func (l local) state() string { return filepath.Join(l.r.Dir, "tasks") }

func (l local) Run(changed, only []string, all, force bool, emit func(tasks.Event)) (*engine.RunReply, error) {
	cfg, err := tasks.Load(l.r.Root)
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, fmt.Errorf("there is no %s in %s", tasks.FileName, l.r.Root)
	}
	results, err := tasks.Run(l.ctx, cfg, tasks.Options{Root: l.r.Root, State: l.state(), Changed: changed, Only: only, All: all, Force: force, Emit: emit})
	return &engine.RunReply{Results: results}, err
}

func (l local) Tasks() ([]tasks.Info, error) { return tasks.List(l.state()), nil }

func (l local) StopTasks(name string) ([]string, error) { return tasks.Stop(l.ctx, l.state(), name) }

func (l local) Logs(name string, lines int, follow bool, w io.Writer) error {
	return tasks.Logs(l.ctx, l.state(), name, lines, follow, w)
}

// runner finds out where this folder's tasks run.
func (a *app) runner() (where string, on runner, done func(), err error) {
	r, err := a.folder()
	if err != nil {
		return "", nil, nil, err
	}
	if r.Link == nil {
		return engine.MachineName(), local{a.ctx, r}, func() {}, nil
	}
	if r.Link.Kind == "folder" {
		return "", nil, nil, fmt.Errorf("%s is not run for folders on the same machine", tasks.FileName)
	}
	s, err := a.connect(r, false)
	if err != nil {
		return "", nil, nil, err
	}
	a.done()
	return r.Link.Name, s, func() { s.Close() }, nil
}

func failed(results []tasks.Result) bool {
	for _, r := range results {
		if r.Status == "failed" {
			return true
		}
	}
	return false
}

// printer shows what tasks are doing. A project with only one task does not need
// to be told its name on every line.
func (a *app) printer(where string) func(tasks.Event) {
	started := false
	return func(e tasks.Event) {
		if !started {
			started = true
			a.say("%s", a.bold("Running "+tasks.FileName+" on "+where))
		}
		label := ""
		if e.Task != tasks.DefaultTask {
			label = a.cyan(e.Task) + "  "
		}
		took := ""
		if e.Took >= 0.1 {
			took = " after " + seconds(e.Took)
		}
		switch e.Kind {
		case "step":
			a.say("  %s$ %s", label, strings.ReplaceAll(strings.TrimSpace(e.Text), "\n", "\n    "))
		case "line":
			a.say("  %s%s", label, a.dim(e.Text))
		case "ok":
			a.say("  %s%s%s", label, a.green("done"), took)
		case "up":
			a.say("  %s%s%s", label, a.green("running"), took)
		case "failed":
			a.say("  %s%s%s: %s", label, a.red("failed"), took, e.Text)
		case "skipped":
			a.say("  %s%s: %s", label, a.yellow("skipped"), e.Text)
		default:
			a.say("  %s%s", label, a.yellow(e.Text))
		}
	}
}

// runAfter runs syn.yml after a sync and reports whether all went well.
func (a *app) runAfter(s *engine.Session, rep *engine.Report) (bool, error) {
	where := s.Here.Link.Name
	if s.There.NoTasks {
		if s.Here.Link.Kind == "device" {
			a.tell("%s was not run, because %s does not let this machine run commands. To allow it, run there, in that folder: syn pair --allow-run", tasks.FileName, where)
		}
		return true, nil
	}
	reply, err := s.Run(rep.ChangedThere(), nil, false, false, a.printer(where))
	if err != nil {
		return false, err
	}
	if !failed(reply.Results) {
		a.made(reply.Made, rep.There.Files, where)
		return true, nil
	}
	if !reply.Rollback {
		return false, nil
	}
	events, err := s.Here.History()
	if err != nil {
		return false, err
	}
	e, ok := engine.LastUndoable(events)
	if !ok || e.ID != rep.ID || !rep.HadTasks || len(rep.Sent) == 0 {
		a.say("There is no earlier version to go back to.")
		return false, nil
	}
	a.say("%s", a.bold("Going back to the version from before this sync"))
	u, err := s.Undo(a.ctx, e, true)
	if err != nil {
		return false, fmt.Errorf("could not go back: %w", err)
	}
	if err := s.Release(); err != nil {
		return false, err
	}
	a.putBack(where, nil, u.KeptThere, u.FailedThere)
	reply, err = s.Run(u.There, nil, false, false, a.printer(where))
	if err != nil {
		return false, err
	}
	if failed(reply.Results) {
		a.say("%s", a.red("The earlier version does not start either."))
	} else {
		a.say("%s is back on the earlier version. Your changes are still here; fix them and run syn again.", where)
	}
	return false, nil
}

// made points out files that tasks created inside the folder. They would come
// over with the next sync, which is rarely what people want for build output.
func (a *app) made(paths []string, before object.Files, where string) {
	var out []string
	for _, p := range engine.Extra(paths, before) {
		if _, known := before[p]; !known {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return
	}
	more := ""
	if len(out) > 5 {
		more = fmt.Sprintf(" and %d more", len(out)-5)
		out = out[:5]
	}
	shown := make([]string, len(out))
	for i, p := range out {
		shown[i] = name(p)
	}
	a.say("New on %s: %s%s. The next sync copies this here; to keep it there: syn ignore %s", where, strings.Join(shown, ", "), more, "/"+shown[0])
}

const helpInit = `
Looks at the project and writes a syn.yml with commands to build and start it.
They run on the other side, after every sync that changed something. In its
simplest form the file is one line:

  start: npm start

"run" is for commands that finish, "start" for one that keeps running. It is
restarted when files change or when it crashes. docs/syn.yml.md in the
repository describes everything else: several tasks, conditions, health checks
and going back to the last version that worked.`

const header = `# Runs on the other side after every sync that changed something.
# "run" is for commands that finish, "start" for one that keeps running.
# More: https://github.com/TheSorry404/synonym/blob/main/docs/syn.yml.md
`

const blank = `# run: make            # build, install, test: anything that finishes
# start: ./server      # keeps running, restarted when files change
`

func (a *app) init(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	root, err := filepath.Abs(a.dir)
	if err != nil {
		return err
	}
	if r, err := replica.Find(a.dir); err == nil {
		root = r.Root
	}
	path := filepath.Join(root, tasks.FileName)
	if _, err := os.Stat(path); err == nil {
		return fmt.Errorf("%s already exists", path)
	}
	s := tasks.Suggest(root)
	text := s.Text
	if text == "" {
		text = blank
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err = f.WriteString(header + text); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	switch {
	case s.Text != "":
		a.say("Found %s, so this goes into %s:\n\n%s", s.Found, tasks.FileName, indent(s.Text))
		if len(s.Ignore) > 0 {
			if added, err := addRules(root, s.Ignore); err != nil {
				return err
			} else if len(added) > 0 {
				a.say("Build output stays on the other side: added %s to .synignore.", strings.Join(added, ", "))
			}
		}
		a.say("Change it as you like. It takes effect with the next syn.")
	case s.Found != "":
		a.say("Found %s, which needs no build. Wrote an empty %s for you to fill in.", s.Found, tasks.FileName)
	default:
		a.say("Could not tell how to build this project. Wrote an empty %s for you to fill in.", tasks.FileName)
	}
	return nil
}

func indent(s string) string {
	return "    " + strings.ReplaceAll(strings.TrimRight(s, "\n"), "\n", "\n    ") + "\n"
}

const helpRun = `
Runs what syn.yml says without syncing first:

  syn run            everything, whether or not something changed
  syn run deploy     one task, also one that is marked "manual"

On a server this works too, in the folder there.`

func (a *app) run(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	where, on, done, err := a.runner()
	if err != nil {
		return err
	}
	defer done()
	reply, err := on.Run(nil, rest, len(rest) == 0, true, a.printer(where))
	if err != nil {
		return err
	}
	if len(reply.Results) == 0 {
		a.say("There is nothing to run. Does the folder on %s have a %s? See: syn help init", where, tasks.FileName)
	}
	if failed(reply.Results) {
		return errAttention
	}
	return nil
}

func (a *app) ps(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	where, on, done, err := a.runner()
	if err != nil {
		return err
	}
	defer done()
	list, err := on.Tasks()
	if err != nil {
		return err
	}
	if len(list) == 0 {
		a.say("Nothing has run on %s yet.", where)
		return nil
	}
	for _, t := range list {
		// Pad before painting, or the escape sequences count as width.
		status := fmt.Sprintf("%-10s", t.Status)
		switch t.Status {
		case "running", "ok":
			status = a.green(status)
		case "failed", "restarting", "down":
			status = a.red(status)
		}
		detail := ""
		if t.Pid > 0 {
			detail = fmt.Sprintf("pid %d", t.Pid)
		}
		if t.Restarts > 0 {
			detail += ", restarted " + map[bool]string{true: "once", false: fmt.Sprintf("%d times", t.Restarts)}[t.Restarts == 1]
		}
		if t.Status != "running" && t.Detail != "" {
			detail = t.Detail
		}
		a.say("%-14s %s %s  %s", t.Name, status, t.Since.Local().Format("2006-01-02 15:04"), strings.TrimPrefix(detail, ", "))
	}
	return nil
}

func (a *app) logs(args []string) error {
	lines, follow := 100, false
	rest, err := a.options(args, map[string]any{"-n": &lines, "-f": &follow})
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return usageError("name one task")
	}
	_, on, done, err := a.runner()
	if err != nil {
		return err
	}
	defer done()
	task := ""
	if len(rest) == 1 {
		task = rest[0]
	}
	err = on.Logs(task, lines, follow, a.out)
	if follow && a.ctx.Err() != nil {
		return nil // Ctrl-C is how following ends
	}
	return err
}

func (a *app) stop(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	if len(rest) > 1 {
		return usageError("name one task, or none to stop all")
	}
	where, on, done, err := a.runner()
	if err != nil {
		return err
	}
	defer done()
	task := ""
	if len(rest) == 1 {
		task = rest[0]
	}
	stopped, err := on.StopTasks(task)
	if err != nil {
		return err
	}
	if len(stopped) == 0 {
		return errors.New("nothing like that is running on " + where)
	}
	a.say("Stopped %s on %s. The next sync that changes something starts it again.", strings.Join(stopped, ", "), where)
	return nil
}
