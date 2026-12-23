package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
	"github.com/TheSorry404/synonym/internal/transport"
)

const helpLink = `
  syn link root@example.com:~/blog           over ssh
  syn link ssh://root@example.com:2222/srv/blog
  syn link --via "docker exec -i box" /app   through any command that can start a shell
  syn link E:\backup\blog                    another folder on this machine

Nothing has to be installed on a server first: synonym copies itself to
~/.synonym/bin there. If "ssh root@example.com" works, so does this.

This only makes the connection and shows what the first sync would do. If the
folder on the other side does not exist, it is created.`

func (a *app) link(args []string) error {
	var via string
	rest, err := a.options(args, map[string]any{"--via": &via})
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageError("say where the other folder is, for example: syn link root@example.com:~/blog")
	}
	link, err := transport.Parse(rest[0])
	if via != "" {
		link, err = transport.Via(via, rest[0])
	}
	if err != nil {
		return err
	}
	r, err := a.unlinked(a.dir)
	if err != nil {
		return err
	}
	if link.Kind == "folder" {
		if st, err := os.Stat(link.Path); err != nil {
			parent, err := os.Stat(filepath.Dir(link.Path))
			if err != nil || !parent.IsDir() || !strings.ContainsAny(rest[0], `/\`) {
				return fmt.Errorf("there is no folder %s. For a server, write it like this: syn link user@host:folder", rest[0])
			}
		} else if !st.IsDir() {
			return fmt.Errorf("%s is not a folder", rest[0])
		}
		if inside(link.Path, r.Root) || inside(r.Root, link.Path) {
			return errors.New("one of the two folders is inside the other")
		}
		if link.Name == filepath.Base(r.Root) {
			link.Name = filepath.Join(filepath.Base(filepath.Dir(link.Path)), link.Name)
		}
	}
	r.Link = link
	return a.introduce(r)
}

func inside(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// unlinked opens a folder that is about to be connected.
func (a *app) unlinked(dir string) (*replica.Replica, error) {
	r, err := replica.Create(dir)
	if err != nil {
		return nil, err
	}
	return r, connected(r)
}

type connectedError struct{ *replica.Link }

func (e connectedError) Error() string {
	return fmt.Sprintf("this folder is already connected to %s. To sync, run syn. To connect it anew or to something else, run syn unlink first", e.Link)
}

func connected(r *replica.Replica) error {
	if r.Link != nil {
		return connectedError{r.Link}
	}
	return nil
}

// introduce connects for the first time, saves the link, and shows what the
// first sync would do.
func (a *app) introduce(r *replica.Replica) error {
	s, err := a.connect(r, true)
	if err != nil {
		return err
	}
	defer s.Close()
	r.Link.Path = s.There.Root
	c, err := s.Compare(a.ctx, nil)
	if err != nil {
		return err
	}
	if err := a.keep(s); err != nil {
		return err
	}
	a.preview(s, c)
	a.say("\nRun syn to sync.")
	return nil
}

// keep saves the link of a session.
func (a *app) keep(s *engine.Session) error {
	if err := s.Here.SaveConfig(); err != nil {
		return err
	}
	a.done()
	where := s.Here.Link.String()
	if s.There.Created {
		where += " (new)"
	}
	a.say("Connected %s to %s.", s.Here.Root, where)
	return nil
}

// preview says what the first sync will do.
func (a *app) preview(s *engine.Session, c *engine.Comparison) {
	other := s.Here.Link.Name
	total := func(list []string) string { return strings.Join(list, ", ") }
	var parts []string
	add := func(n int, bytes int64, verb string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s (%s)", verb, plural(n, "file"), size(bytes)))
		}
	}
	add(len(c.Plan.ToTheirs), bytesIn(c.Plan.ToTheirs), "send")
	add(len(c.Plan.ToOurs), bytesIn(c.Plan.ToOurs), "receive")
	if len(parts) > 0 {
		a.say("The first sync will %s and delete nothing.", total(parts))
	} else if len(c.Plan.Conflicts) == 0 {
		a.say("Both sides are already the same.")
	}
	if n := len(c.Plan.Conflicts); n > 0 {
		a.say("%s on both sides but not the same. They stay as they are until you choose; syn tells you how.", map[bool]string{true: "1 file exists", false: fmt.Sprintf("%d files exist", n)}[n == 1])
	}
	if list := leftOuts(c.Here, c.There, other); len(list) > 0 {
		a.say("Not synced: %s that look secret, are databases or are very large; syn status lists them.", plural(len(list), "file"))
	}
	if !s.There.NoTasks {
		if _, ok := c.Here.Files[tasks.FileName]; ok {
			a.say("After each sync, %s will run what your %s says.", other, tasks.FileName)
		} else if found := tasks.Suggest(s.Here.Root); found.Text != "" {
			a.say("To build or start this project on %s after each sync: syn init", other)
		}
	}
}

func bytesIn(changes []merge.Change) (n int64) {
	for _, c := range changes {
		if c.New != nil {
			n += c.New.Size
		}
	}
	return n
}

const helpUnlink = `
Ends syncing between this folder and the other one. All files stay where they
are, on both sides. The history stays too, so connecting the two again later
continues where they left off.

Options:
  --forget    also delete the history of this folder on this machine`

func (a *app) unlink(args []string) error {
	var forget bool
	rest, err := a.options(args, map[string]any{"--forget": &forget})
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError("unlink works on the folder you are in")
	}
	r, err := a.folder()
	if err != nil {
		return err
	}
	gone, err := device.Revoke(r.Root)
	if err != nil {
		return err
	}
	for _, g := range gone {
		a.say("%s can no longer sync %s.", name(g.Name), r.Root)
	}
	if slices.ContainsFunc(gone, func(g device.Grant) bool { return g.Door != "" }) {
		if err := device.UpdateDoors(); err != nil {
			return fmt.Errorf("could not take the key out of ~/.ssh/authorized_keys; it opens nothing any more: %w", err)
		}
	}
	if r.Link == nil && len(gone) == 0 && !forget {
		return errNotConnected
	}
	if r.Link != nil {
		a.say("Disconnected %s from %s. No files were touched.", r.Root, r.Link)
		if r.Link.Kind == "device" {
			a.say("%s would still let this machine in. To change that, run syn unlink there, too.", r.Link.Name)
		}
		r.Link = nil
		if err := r.SaveConfig(); err != nil {
			return err
		}
	}
	if forget {
		if !a.yes && !a.confirm("Delete the history of this folder, including old versions of files?") {
			a.say("The history was kept.")
			return nil
		}
		if up, err := tasks.Stop(a.ctx, filepath.Join(r.Dir, "tasks"), ""); err != nil {
			return err
		} else if len(up) > 0 {
			a.say("Stopped %s.", strings.Join(up, ", "))
		}
		if err := r.Forget(); err != nil {
			return err
		}
		a.say("Deleted the history.")
	}
	return nil
}

func (a *app) list(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	all, err := replica.List()
	if err != nil {
		return err
	}
	grants, err := device.Grants()
	if err != nil {
		return err
	}
	shown := 0
	for _, c := range all {
		if c.Link != nil {
			a.say("%s <-> %s", c.Root, c.Link)
			shown++
		}
	}
	for _, g := range grants {
		note := ""
		if g.Run {
			note = ", may run " + tasks.FileName
		}
		a.say("%s <-- %s (paired %s%s)", g.Folder, name(g.Name), g.Since.Local().Format("2006-01-02"), note)
		shown++
	}
	if shown == 0 {
		a.say("No folders are connected yet. See: syn help")
	}
	return nil
}

const helpServe = `
Answers machines that joined with a code and do not come in through the ssh
server. syn pair starts it by itself and leaves it running if it is needed, so
you only need this to stop it or to keep it in view.

  syn serve           in this window, until Ctrl-C
  syn serve -d        in the background
  syn serve --stop    stop the one in the background

It listens on TCP port 7420, and on UDP 7420 so that others can find it on the
local network. Only machines that joined get anywhere, and only to the folder
they joined. syn unlink in a folder locks them out again.`

func (a *app) serve(args []string) error {
	port := device.DefaultPort
	var background, stop, stdio, door bool
	rest, err := a.options(args, map[string]any{"--port": &port, "-d": &background, "--stop": &stop, "--stdio": &stdio, "--door": &door})
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError(fmt.Sprintf("did not expect %q", rest[0]))
	}
	switch {
	case stdio && door:
		keepPipe()
		return device.AnswerDoor(a.ctx, &sshd{}, leave)
	case stdio:
		transport.Tidy()
		return serveStdio(a.ctx)
	case stop:
		if device.Running() == nil {
			a.say("No server is running.")
			return nil
		}
		if err := device.Stop(a.ctx); err != nil {
			return err
		}
		a.say("Stopped the server.")
		return nil
	case background:
		st, err := device.StartInBackground(port, tasks.Detach)
		if err != nil {
			return err
		}
		a.say("The server is running on port %d.", st.Port)
		return nil
	}
	a.tell("Listening on port %d. Stop with Ctrl-C.", port)
	err = device.Listen(a.ctx, port, func(s string) { a.tell("%s  %s", time.Now().Format("15:04:05"), s) })
	if err == nil && a.ctx.Err() == nil {
		a.tell("Stopped by syn serve --stop, or by a newer synonym that takes over.")
	}
	return err
}

type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return errors.Join(os.Stdout.Close(), os.Stdin.Close()) }

// keepPipe is for programs that talk to another machine through their output.
// Without it, writing to a closed connection would end the program on the spot and
// leave a running task behind. It does not ignore the signal, because programs we
// start would inherit that.
func keepPipe() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }

// serveStdio answers the machine at the other end of an ssh session.
func serveStdio(ctx context.Context) error {
	keepPipe()
	return engine.Serve(ctx, stdio{}, engine.ServeOptions{Claim: device.Claim, Gone: leave})
}

// leave is for when the other machine has gone silent. We may be stuck writing to
// it. Give a running task time to stop, then end in any case; the locks go with
// the process.
func leave() { time.AfterFunc(15*time.Second, func() { os.Exit(1) }) }

// sshd is the same as a network connection. This process exists for nothing else,
// so it just ends when a deadline passes.
type sshd struct {
	stdio
	timer *time.Timer
}

func (c *sshd) SetDeadline(t time.Time) error {
	if c.timer != nil {
		c.timer.Stop()
	}
	if !t.IsZero() {
		c.timer = time.AfterFunc(time.Until(t), func() { os.Exit(1) })
	}
	return nil
}

func (c *sshd) SetReadDeadline(time.Time) error  { return nil }
func (c *sshd) SetWriteDeadline(time.Time) error { return nil }
func (c *sshd) LocalAddr() net.Addr              { return addr("ssh") }

// RemoteAddr is where the other machine logged in from.
func (c *sshd) RemoteAddr() net.Addr {
	if f := strings.Fields(os.Getenv("SSH_CONNECTION")); len(f) == 4 {
		return addr(net.JoinHostPort(f[0], f[1]))
	}
	return addr("ssh")
}

type addr string

func (addr) Network() string  { return "ssh" }
func (a addr) String() string { return string(a) }

const helpResume = `
Starts the services from syn.yml that were running when this machine went down,
and the server for paired machines if there are any. To do that at every boot on
Linux, add this line with "crontab -e":

  @reboot ~/.synonym/bin/syn resume`

func (a *app) resume(args []string) error {
	if err := a.none(args); err != nil {
		return err
	}
	all, err := replica.List()
	if err != nil {
		return err
	}
	var problems error
	n := 0
	for _, c := range all {
		r, err := replica.Open(c.Root)
		if err != nil {
			continue // the folder is gone
		}
		started, err := tasks.Resume(filepath.Join(r.Dir, "tasks"))
		problems = errors.Join(problems, err)
		for _, t := range started {
			a.say("Started %s in %s.", t, r.Root)
			n++
		}
	}
	if device.Needed() && device.Running() == nil {
		st, err := device.StartInBackground(device.DefaultPort, tasks.Detach)
		if err != nil {
			problems = errors.Join(problems, err)
		} else {
			a.say("Listening for paired machines on port %d.", st.Port)
			n++
		}
	}
	if n == 0 && problems == nil {
		a.say("Nothing had to be started.")
	}
	return problems
}
