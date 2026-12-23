package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/engine"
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
	if r.Link != nil {
		return nil, fmt.Errorf("this folder is already connected to %s; disconnect it first with: syn unlink", r.Link)
	}
	return r, nil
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
	if err := r.SaveConfig(); err != nil {
		return err
	}
	a.done()
	other := r.Link.Name
	where := r.Link.String()
	if s.There.Created {
		where += " (new)"
	}
	a.say("Connected %s to %s.", r.Root, where)
	total := func(list []string) string { return strings.Join(list, ", ") }
	var parts []string
	add := func(n int, bytes int64, verb string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%s %s (%s)", verb, plural(n, "file"), size(bytes)))
		}
	}
	var out, in int64
	for _, ch := range c.Plan.ToTheirs {
		if ch.New != nil {
			out += ch.New.Size
		}
	}
	for _, ch := range c.Plan.ToOurs {
		if ch.New != nil {
			in += ch.New.Size
		}
	}
	add(len(c.Plan.ToTheirs), out, "send")
	add(len(c.Plan.ToOurs), in, "receive")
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
		} else if found := tasks.Suggest(r.Root); found.Text != "" {
			a.say("To build or start this project on %s after each sync: syn init", other)
		}
	}
	a.say("\nRun syn to sync.")
	return nil
}

const helpPair = `
For machines without ssh, such as a PC on the same network. A server that you
reach with ssh does not need this; see syn help link.

Run this on the machine that is always on, in the folder to sync, and type the
code it shows on the other one:

  syn join 7-tiger-piano                  on the same network
  syn join example.com 7-tiger-piano      from anywhere else, with the public name
                                          or address of the machine

It listens on TCP port 7420. To be reached from anywhere else, its firewall has to
let that port through.

A code works once and for ten minutes. After a wrong guess it is void. From then
on the two machines recognize each other by their keys, and everything between
them is encrypted.

This starts a small server in the background, which answers the other machine.
See syn help serve.

Options:
  --allow-run    the other machine may run the commands in syn.yml here
  --port <n>     listen on another port than 7420`

func (a *app) pair(args []string) error {
	port, run := device.DefaultPort, false
	rest, err := a.options(args, map[string]any{"--allow-run": &run, "--port": &port})
	if err != nil {
		return err
	}
	dir := a.dir
	if len(rest) == 1 {
		dir = rest[0]
	} else if len(rest) > 1 {
		return usageError("name one folder at most")
	}
	r, err := replica.Create(dir)
	if err != nil {
		return err
	}
	st, err := device.StartInBackground(port, tasks.Detach)
	if err != nil {
		return err
	}
	o, err := device.NewOffer(r.Root, run)
	if err != nil {
		return err
	}
	at := device.Address()
	local := device.Private(at)
	if st.Port != device.DefaultPort {
		at = net.JoinHostPort(at, strconv.Itoa(st.Port))
		a.say("On the other machine, in the folder to sync, run:\n\n    %s\n", a.bold("syn join "+at+" "+o.Code))
	} else {
		a.say("On the other machine, in the folder to sync, run:\n\n    %s\n", a.bold("syn join "+o.Code))
		a.say("If it does not find this machine, add the address: syn join %s %s", at, o.Code)
	}
	if local {
		a.say("That address only works on the same network. From anywhere else, type the public name or address of this machine instead, and open TCP port %d in its firewall.", st.Port)
	}
	if os.Getenv("SSH_CONNECTION") != "" && runtime.GOOS != "windows" {
		a.say("\nYou are logged in here with ssh, so you can do without a code and an open port. On your computer, in the folder to sync, run this with the address you use for ssh:\n\n    %s\n", a.bold("syn link "+cmp.Or(os.Getenv("USER"), "user")+"@<address>:"+r.Root))
	}
	if run {
		a.say("It will be able to run commands here through %s.", tasks.FileName)
	}
	a.say("Waiting for ten minutes at most. Ctrl-C cancels.")
	out, err := o.Wait(a.ctx)
	if err != nil {
		o.Withdraw()
		a.tell("\nCancelled. The code no longer works.")
		return errAttention
	}
	if out.Why != "" {
		if out.From != "" {
			return fmt.Errorf("%s (%s) did not get in: %s. The code no longer works; run syn pair again for a new one", out.Name, out.From, out.Why)
		}
		return errors.New(out.Why)
	}
	a.say("\n%s (%s) can now sync %s.", a.bold(name(out.Name)), out.From, r.Root)
	a.say("A server keeps running in the background for it. After a reboot, start it again with: syn resume")
	return nil
}

const helpJoin = `
Use this with the code that syn pair shows on the other machine:

  syn join 7-tiger-piano                 finds the machine on your network
  syn join 192.168.1.20 7-tiger-piano    goes straight to an address`

func (a *app) join(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	addr, code, number := "", "", ""
	switch len(rest) {
	case 1:
		code = rest[0]
	case 2:
		addr, code = rest[0], rest[1]
	default:
		return usageError("type the code that syn pair shows: syn join 7-tiger-piano")
	}
	code, number, ok := device.ParseCode(code)
	if !ok {
		return usageError(fmt.Sprintf("%q is not a code. Codes look like this: 7-tiger-piano", rest[len(rest)-1]))
	}
	r, err := a.unlinked(a.dir)
	if err != nil {
		return err
	}
	if addr == "" {
		a.progress("Looking for the other machine")
		found := device.Search(a.ctx, number, "")
		if a.ctx.Err() != nil {
			return a.ctx.Err()
		}
		switch len(found) {
		case 0:
			return fmt.Errorf("no machine on this network is waiting with a code that starts with %s.\nIf it is somewhere else, or a firewall is in the way, add its public name or address: syn join <address> %s", number, code)
		case 1:
			addr = found[0].Addr
		default:
			// The same machine can answer from several addresses.
			names := map[string]bool{}
			var list []string
			for _, f := range found {
				names[f.Name] = true
				list = append(list, fmt.Sprintf("  %s at %s", name(f.Name), f.Addr))
			}
			if len(names) > 1 {
				return fmt.Errorf("several machines are waiting with that number:\n%s\nAdd the right address: syn join <address> %s", strings.Join(list, "\n"), code)
			}
			addr = found[0].Addr
		}
	}
	link, err := device.Join(a.ctx, addr, code)
	if err != nil {
		return err
	}
	r.Link = link
	if err := r.SaveConfig(); err != nil {
		return err
	}
	return a.introduce(r)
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
	if r.Link == nil && len(gone) == 0 && !forget {
		return errNotConnected
	}
	if r.Link != nil {
		a.say("Disconnected %s from %s. No files were touched.", r.Root, r.Link)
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
		a.say("No folders are connected yet. See: syn help link")
	}
	return nil
}

const helpServe = `
Answers machines that joined with a code. syn pair starts it by itself, so you
only need this to stop it or to keep it in view.

  syn serve           in this window, until Ctrl-C
  syn serve -d        in the background
  syn serve --stop    stop the one in the background

It listens on TCP port 7420, and on UDP 7420 so that others can find it on the
local network. Only machines that joined get anywhere, and only to the folder
they joined. syn unlink in a folder locks them out again.`

func (a *app) serve(args []string) error {
	port := device.DefaultPort
	var background, stop, stdio bool
	rest, err := a.options(args, map[string]any{"--port": &port, "-d": &background, "--stop": &stop, "--stdio": &stdio})
	if err != nil {
		return err
	}
	if len(rest) > 0 {
		return usageError(fmt.Sprintf("did not expect %q", rest[0]))
	}
	switch {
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
	return device.Listen(a.ctx, port, func(s string) { a.tell("%s  %s", time.Now().Format("15:04:05"), s) })
}

type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return errors.Join(os.Stdout.Close(), os.Stdin.Close()) }

// serveStdio answers the machine at the other end of an ssh session.
func serveStdio(ctx context.Context) error {
	// Without this, writing to a closed connection would end the program on
	// the spot and leave a running task behind. Notify rather than Ignore,
	// because programs we start would inherit the latter.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	return engine.Serve(ctx, stdio{}, engine.ServeOptions{Gone: func() {
		// Serve may be stuck writing. Give a running task time to stop, then
		// leave in any case; the locks go with the process.
		time.AfterFunc(15*time.Second, func() { os.Exit(1) })
	}})
}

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
	if grants, err := device.Grants(); err == nil && len(grants) > 0 && device.Running() == nil {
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
