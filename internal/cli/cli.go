// Package cli is the syn command.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
	"github.com/TheSorry404/synonym/internal/transport"
	"github.com/TheSorry404/synonym/internal/wire"
)

type command struct {
	name, args, short string
	long              string
	run               func(a *app, args []string) error
}

type group struct {
	title    string
	commands []command
}

type app struct {
	*ui
	ctx context.Context
	dir string
	yes bool
	// said returns what the program carrying the connection complained about.
	said func() string
	// took is how long the last sync was, without running tasks.
	took time.Duration
	// complained is what the last sync had to complain about.
	complained string
	// stuck is the state of the folder for which a task failed while watching.
	stuck object.Hash
}

// usageError is a mistake in the command line.
type usageError string

func (e usageError) Error() string { return string(e) }

// errAttention means everything there is to say has been said, but the exit code
// should tell scripts that something needs a human.
var errAttention = errors.New("needs attention")

// errTasks is the kind of errAttention where something in syn.yml failed.
var errTasks = fmt.Errorf("a task failed: %w", errAttention)

// Main runs a command line and returns the exit code: 0 if all is well, 1 if
// something failed or needs a decision, 2 if the command makes no sense.
func Main(args []string) int {
	if len(args) == 2 && args[0] == "supervise" {
		if err := tasks.Supervise(args[1]); err != nil {
			return 1
		}
		return 0
	}
	if len(args) == 1 && args[0] == "print-env" {
		tasks.PrintEnv(os.Stdout)
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	context.AfterFunc(ctx, stop) // a second Ctrl-C ends the program at once
	a := &app{ui: newUI(), ctx: ctx, dir: "."}
	err := a.main(args)
	a.done()
	var usage usageError
	switch {
	case err == nil:
		return 0
	case errors.Is(err, errAttention):
		return 1
	case ctx.Err() != nil:
		a.tell("\nInterrupted. Run syn again to finish what was started.")
		return 1
	case errors.As(err, &usage):
		a.tell("syn: %s", err)
		return 2
	}
	a.tell("%s %s", a.red("Error:"), capital(a.explain(err)))
	return 1
}

func capital(s string) string {
	if s != "" && s[0] >= 'a' && s[0] <= 'z' && !strings.HasPrefix(s, "syn") {
		return strings.ToUpper(s[:1]) + s[1:]
	}
	return s
}

func (a *app) explain(err error) string {
	if errors.Is(err, wire.ErrClosed) || errors.Is(err, engine.ErrGone) {
		msg := err.Error() + ". Nothing is damaged; run the command again to continue."
		if a.said != nil {
			if said := a.said(); said != "" {
				msg += "\n  " + strings.ReplaceAll(said, "\n", "\n  ")
			}
		}
		return msg
	}
	return err.Error()
}

func (a *app) main(args []string) error {
	for len(args) > 0 && args[0] == "-C" {
		if len(args) < 2 {
			return usageError("-C needs a folder")
		}
		a.dir, args = args[1], args[2:]
	}
	verb := "sync"
	if len(args) > 0 {
		switch {
		case args[0] == "-h" || args[0] == "--help":
			verb, args = "help", args[1:]
		case args[0] == "--version" || args[0] == "-v":
			verb, args = "version", args[1:]
		case !strings.HasPrefix(args[0], "-"):
			verb, args = args[0], args[1:]
		}
	}
	for _, g := range commands() {
		for _, c := range g.commands {
			if c.name != verb {
				continue
			}
			for _, arg := range args {
				if arg == "-h" || arg == "--help" {
					a.describe(c)
					return nil
				}
			}
			return c.run(a, args)
		}
	}
	return usageError(fmt.Sprintf("there is no command %q; see syn help", verb))
}

func commands() []group {
	return []group{
		{"Connect a folder", []command{
			{"pair", "[folder]", "show a code that lets another machine sync this folder", helpPair, (*app).pair},
			{"join", "<code> [folder]", "connect to where the code comes from, and sync", helpJoin, (*app).join},
			{"link", "<user@host:folder>", "connect to a server you reach with ssh, without a code", helpLink, (*app).link},
			{"unlink", "", "disconnect this folder; no files are touched", helpUnlink, (*app).unlink},
		}},
		{"Every day", []command{
			{"sync", "", "sync now, then run syn.yml on the other side; plain syn does the same", helpSync, (*app).sync},
			{"status", "", "show what a sync would do", "", (*app).status},
			{"diff", "[file...]", "show the differences line by line", "", (*app).diff},
			{"resolve", "<file...> --mine|--theirs", "settle files that both sides changed", helpResolve, (*app).resolve},
			{"watch", "", "keep syncing while you work", helpWatch, (*app).watch},
		}},
		{"Go back", []command{
			{"log", "[id]", "list earlier syncs, or the files of one", "", (*app).log},
			{"undo", "", "take back the last sync on both sides", helpUndo, (*app).undo},
			{"restore", "<id> [file...]", "bring files here back to how they were after a sync", helpRestore, (*app).restore},
		}},
		{"Build and run on the other side", []command{
			{"init", "", "write a syn.yml that fits this project", helpInit, (*app).init},
			{"run", "[task...]", "run tasks now", helpRun, (*app).run},
			{"ps", "", "list tasks and whether they are running", "", (*app).ps},
			{"logs", "[task] [-f] [-n lines]", "show what a task printed", "", (*app).logs},
			{"stop", "[task]", "stop a running task", "", (*app).stop},
		}},
		{"Choose what is synced", []command{
			{"ignore", "<pattern...>", "leave files alone on both sides", helpIgnore, (*app).ignore},
			{"include", "<file...>", "sync files that are normally left alone", helpInclude, (*app).include},
		}},
		{"Other", []command{
			{"list", "", "list the folders synonym knows about", "", (*app).list},
			{"serve", "[-d] [--port n] [--stop]", "answer machines that joined with a code", helpServe, (*app).serve},
			{"resume", "", "start everything again after a reboot", helpResume, (*app).resume},
			{"version", "", "print the version", "", (*app).version},
			{"help", "[command]", "explain a command", "", (*app).help},
		}},
	}
}

func (a *app) version(args []string) error {
	a.say("synonym %s", engine.Version)
	return nil
}

func (a *app) help(args []string) error {
	if len(args) > 0 {
		for _, g := range commands() {
			for _, c := range g.commands {
				if c.name == args[0] {
					a.describe(c)
					return nil
				}
			}
		}
		return usageError(fmt.Sprintf("there is no command %q", args[0]))
	}
	a.say("synonym keeps a project folder the same on two machines.\n")
	a.say("  syn pair           on one machine, shows a line with a code")
	a.say("  syn join <code>    that line, on the other machine: connects and syncs")
	a.say("  syn                there, whenever you want to sync again")
	for _, g := range commands() {
		a.say("\n%s", a.bold(g.title))
		for _, c := range g.commands {
			a.say("  %-10s %s", c.name, c.short)
		}
	}
	a.say("\nsyn help <command> tells more. Start with \"syn -C folder\" to work in another folder.")
	return nil
}

func (a *app) describe(c command) {
	a.say("%s", a.bold(strings.TrimSpace("syn "+c.name+" "+c.args)))
	a.say("%s.", capital(c.short))
	if c.long != "" {
		a.say("\n%s", strings.Trim(c.long, "\n"))
	}
}

// options reads flags, which may stand anywhere on the command line, into the
// variables given by name. It returns the other arguments.
func (a *app) options(args []string, flags map[string]any) ([]string, error) {
	var rest []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return append(rest, args[i+1:]...), nil
		}
		if len(arg) < 2 || arg[0] != '-' {
			rest = append(rest, arg)
			continue
		}
		flag, value, has := strings.Cut(arg, "=")
		if flag == "-y" || flag == "--yes" {
			a.yes = true
			continue
		}
		target, ok := flags[flag]
		if !ok {
			return nil, usageError(fmt.Sprintf("there is no option %s here", flag))
		}
		if b, ok := target.(*bool); ok && !has {
			*b = true
			continue
		}
		if !has {
			if i++; i == len(args) {
				return nil, usageError(flag + " needs a value")
			}
			value = args[i]
		}
		switch t := target.(type) {
		case *string:
			*t = value
		case *int:
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 {
				return nil, usageError(flag + " needs a number")
			}
			*t = n
		default:
			return nil, usageError(flag + " takes no value")
		}
	}
	return rest, nil
}

func (a *app) none(args []string) error {
	rest, err := a.options(args, nil)
	if err == nil && len(rest) > 0 {
		err = usageError(fmt.Sprintf("did not expect %q", rest[0]))
	}
	return err
}

// folder finds the known folder the user is in.
func (a *app) folder() (*replica.Replica, error) {
	r, err := replica.Find(a.dir)
	if errors.Is(err, replica.ErrUnknown) {
		return nil, errNotConnected
	}
	return r, err
}

var errNotConnected = errors.New(`this folder is not connected to another machine.

  syn pair                     on the other machine, shows a line to paste here
  syn link user@host:folder    connects to a server without going there first`)

// linked finds the folder the user is in and makes sure that syncs can be
// started from this side.
func (a *app) linked() (*replica.Replica, error) {
	r, err := a.folder()
	if err != nil || r.Link != nil {
		return r, err
	}
	var who []string
	grants, _ := device.Grants()
	for _, g := range grants {
		if g.Folder == r.Root {
			who = append(who, g.Name)
		}
	}
	events, _ := r.History()
	for i := len(events) - 1; i >= 0 && len(who) == 0; i-- {
		if e := events[i]; e.Kind == "sync" {
			if !e.PeerAfter.IsZero() { // started here, over a link that is gone
				break
			}
			who = append(who, e.With)
		}
	}
	if len(who) == 0 {
		return nil, errNotConnected
	}
	return nil, fmt.Errorf("syncs of this folder are started from %s; run syn there. The commands log, run, ps, logs and stop also work here", strings.Join(who, " and "))
}

// connect opens a session with the other side of a folder.
func (a *app) connect(r *replica.Replica, create bool) (*engine.Session, error) {
	link := *r.Link
	a.progress("Connecting to %s", link.Name)
	s, err := a.dial(&link, false)
	if err != nil {
		return nil, err
	}
	if err := s.Open(r, link.Path, create); err != nil {
		s.Close()
		return nil, err
	}
	if link.Target != r.Link.Target { // it has a new address
		r.Link = &link
		if err := r.SaveConfig(); err != nil {
			s.Close()
			return nil, err
		}
	}
	return s, nil
}

// dial connects to another machine. Quiet is for when it may well fail.
func (a *app) dial(link *replica.Link, quiet bool) (*engine.Session, error) {
	stream, err := transport.Dial(a.ctx, link, transport.Options{
		Say:   func(s string) { a.tell("%s", s) },
		Meter: func(sent, total int64) { a.progress("Installing: %s of %s", size(sent), size(total)) },
		Quiet: quiet,
	})
	if err != nil {
		return nil, err
	}
	if s, ok := stream.(interface{ Said() string }); ok {
		a.said = s.Said
	}
	s, err := engine.Meet(a.ctx, stream)
	if err != nil {
		return nil, err
	}
	var here, there int
	s.Meter = func(m engine.Meter) {
		switch m.Stage {
		case "scan-here":
			here = m.Files
			a.progress("Looking for changes: %d files here, %d there", here, there)
		case "scan-there":
			there = m.Files
			a.progress("Looking for changes: %d files here, %d there", here, there)
		case "send":
			a.progress("Sending %s: %s of %s", plural(m.Files, "file"), size(m.Bytes), size(m.Total))
		case "receive":
			a.progress("Receiving %s: %s of %s", plural(m.Files, "file"), size(m.Bytes), size(m.Total))
		case "apply":
			a.progress("Putting files in place")
		}
	}
	return s, nil
}

// inFolder turns a file name typed by the user into a path in the folder.
func (a *app) inFolder(r *replica.Replica, typed string) (string, error) {
	abs := typed
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(a.dir, typed)
	}
	abs, err := filepath.Abs(abs)
	if err != nil {
		return "", err
	}
	// The folder's own path has its links resolved, so do the same here, as
	// far down as things exist.
	rest := ""
	for dir := abs; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(filepath.Dir(dir)); err == nil {
			abs = filepath.Join(real, filepath.Base(dir), rest)
			break
		}
		if filepath.Dir(dir) == dir {
			break
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
	rel, err := filepath.Rel(r.Root, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%s is not inside %s", typed, r.Root)
	}
	return filepath.ToSlash(rel), nil
}
