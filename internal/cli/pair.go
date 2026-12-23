package cli

import (
	"cmp"
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/TheSorry404/synonym/internal/device"
	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/merge"
	"github.com/TheSorry404/synonym/internal/object"
	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/tasks"
	"github.com/TheSorry404/synonym/internal/transport"
	"github.com/TheSorry404/synonym/internal/wire"
)

const helpPair = `
Run this on the machine that is always on, such as a server, in the folder to
sync. It shows a line to paste on the other machine. The code in it says where
this machine is and lets the other one in, so nothing has to be typed or set up
there. It works once and for ten minutes.

The two machines then talk through the ssh server of this one, if it has one. The
other machine uses its own ssh login if it has one, and otherwise a key that syn
pair adds to ~/.ssh/authorized_keys here. That key can sync this folder and
nothing else. syn unlink takes it out again.

Without an ssh server, the other machine has to reach TCP port 7420 of this one.
On the same network it usually can. See syn help serve.

Options:
  --allow-run        a machine without an ssh login of its own may run the
                     commands in syn.yml here, too. If one is paired already,
                     this allows it to do so from now on
  --address <name>   where the other machine finds this one, if synonym cannot
                     find that out: a name or address. If a router passes on
                     another port to the ssh server here, add it: example.com:2222
  --port <n>         listen on another port than 7420
  --no-ssh-key       leave ~/.ssh/authorized_keys alone`

func (a *app) pair(args []string) error {
	port, run, noKey, address := device.DefaultPort, false, false, ""
	rest, err := a.options(args, map[string]any{"--allow-run": &run, "--port": &port, "--address": &address, "--no-ssh-key": &noKey})
	if err != nil {
		return err
	}
	dir := a.dir
	if len(rest) == 1 {
		dir = a.within(rest[0])
		if os.Mkdir(dir, 0o755) == nil {
			a.say("Made the folder %s.", dir)
		}
	} else if len(rest) > 1 {
		return usageError("name one folder at most")
	}
	outside, outsidePort, err := parseAddress(address)
	if err != nil {
		return err
	}
	r, err := replica.Create(dir)
	if errors.Is(err, replica.ErrTooMuch) {
		return fmt.Errorf("%w. Go there first, or name it, even if it does not exist yet: syn pair blog", err)
	}
	if err != nil {
		return err
	}
	if run {
		now, err := device.AllowRun(r.Root)
		if err != nil {
			return err
		}
		for _, g := range now {
			a.say("%s may now also run what %s says in %s.", a.bold(name(g.Name)), tasks.FileName, r.Root)
		}
		if len(now) > 0 {
			a.say("For a code for another machine, run this again.")
			return nil
		}
	}

	a.progress("Finding out how other machines can reach this one")
	server := device.SSHServer(a.ctx)
	o, err := device.NewOffer(r.Root, run, server != "" && !noKey)
	if err != nil {
		return err
	}
	in := &device.Invite{Seed: o.Seed, Port: port}
	started := false
	defer func() {
		o.Withdraw()
		device.UpdateDoors()
		if started && !device.Needed() {
			device.Stop(context.Background())
		}
	}()
	var shut error
	var wg sync.WaitGroup
	wg.Go(func() { in.Addrs = a.locate(outside, outsidePort) })
	if server != "" {
		wg.Go(func() { in.SSH, shut = o.TrySSH(a.ctx, server) })
	}
	started = device.Running() == nil
	st, err := device.StartInBackground(port, tasks.Detach)
	wg.Wait()
	open := in.SSH != nil && in.SSH.Door
	if err != nil && !open {
		return err
	}
	if st != nil {
		in.Port = st.Port
	}
	if outsidePort != 0 && in.SSH != nil {
		in.SSH.Port = outsidePort
	} else if outsidePort != 0 {
		in.Port = outsidePort
	}
	a.done()
	if a.ctx.Err() != nil {
		return a.ctx.Err()
	}

	a.say("On the other machine, go to the folder for this project and paste this line:\n\n  %s\n", a.bold("syn join "+in.String()))
	if open {
		a.say("It connects the two and syncs. The code works once, within ten minutes. Until then, a line in ~/.ssh/authorized_keys here lets it in, and only to sync this folder.")
	} else {
		login := ""
		if in.SSH != nil {
			login = "can log in here with ssh, or if it "
		}
		a.say("It connects the two and syncs, if the other machine %scan reach TCP port %d of this one. On the same network it usually can. From anywhere else, that port has to be open in the firewall here, which cloud providers call a security group. The code works once, within ten minutes.", login, in.Port)
		if shut != nil {
			a.say("%s The ssh server here could do without an open port, but did not let the code in: %v", a.yellow("!"), shut)
		}
	}
	if outside == "" && !slices.ContainsFunc(in.Addrs, public) {
		a.say("%s The public address of this machine could not be found out, so the code only works on the same network. To add it: syn pair --address <name or address>", a.yellow("!"))
	}
	if st != nil {
		at := ""
		if st.Port != device.DefaultPort { // where nobody looks
			at = net.JoinHostPort(in.Addrs[0], strconv.Itoa(st.Port)) + " "
		}
		a.say("If you have to type it, and both are on the same network, this is enough: syn join %s%s", at, o.Code)
	}
	a.say("\nWaiting. Ctrl-C cancels.")
	out, err := o.Wait(a.ctx)
	if err != nil {
		a.tell("\nCancelled. The code no longer works.")
		return errAttention
	}
	if out.Why != "" {
		if out.From != "" {
			return fmt.Errorf("%s (%s) did not get in: %s. The code no longer works; run syn pair again for a new one", out.Name, out.From, out.Why)
		}
		return errors.New(out.Why)
	}
	who := a.bold(name(out.Name))
	if out.From != "" {
		who += " (" + out.From + ")"
	}
	a.say("\n%s can now sync %s.", who, r.Root)
	switch out.Via {
	case device.ViaLogin:
		a.say("It uses its own ssh login, so nothing has to keep running here.")
	case device.ViaDoor:
		a.say("It comes in through ssh, with a key that opens nothing else here. syn unlink locks it out again.")
	default:
		a.say("A server keeps running in the background for it. After a reboot, start it again with: syn resume")
	}
	return nil
}

// within is where a folder named on the command line is.
func (a *app) within(dir string) string {
	if filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(a.dir, dir)
}

// parseAddress reads a name or address, perhaps with a port.
func parseAddress(s string) (host string, port int, err error) {
	if s == "" {
		return "", 0, nil
	}
	host = strings.Trim(s, "[]")
	if h, p, err := net.SplitHostPort(s); err == nil {
		if port, err = strconv.Atoi(p); err != nil || port < 1 || port > 65535 {
			return "", 0, usageError(fmt.Sprintf("%q is not a port", p))
		}
		host = h
	}
	if !device.IsHost(host) {
		return "", 0, usageError(fmt.Sprintf("%q is not the name or address of a machine", s))
	}
	return host, port, nil
}

// locate finds out where others can reach this machine, unless the user has said
// so. With a port, only what the user said is right.
func (a *app) locate(outside string, port int) []string {
	if port != 0 {
		return []string{outside}
	}
	here := device.Addresses()
	if outside == "" && !slices.ContainsFunc(here, public) {
		outside = device.PublicAddress(a.ctx)
	}
	if here = here[:min(len(here), 2)]; outside != "" || len(here) == 0 {
		here = append(here, cmp.Or(outside, "127.0.0.1"))
	}
	return here
}

func public(address string) bool { return !device.Private(address) }

const helpJoin = `
Paste the line that syn pair shows on the other machine. This connects the two
and syncs right away:

  syn join 1Rk3...                       the project goes where you are
  syn join 1Rk3... blog                  the project goes into the folder blog

If the folder you are in has other files, you are asked first, and the project
can go into a new folder instead. The first sync never deletes anything.

On the same network, the short code is enough:

  syn join 7-tiger-piano                 finds the machine
  syn join 192.168.1.20 7-tiger-piano    goes straight to an address

Options:
  --no-sync   only connect, and say what the first sync would do
  --yes, -y   do not ask anything`

func (a *app) join(args []string) error {
	var noSync bool
	rest, err := a.options(args, map[string]any{"--no-sync": &noSync})
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageError("paste the whole line that syn pair shows on the other machine: syn join <code>")
	}
	in, bad := device.ParseInvite(rest[0])
	if errors.Is(bad, device.ErrCutOff) {
		// Some terminals break a long line when it is copied.
		if whole, err := device.ParseInvite(strings.Join(rest, "")); err == nil {
			in, bad, rest = whole, nil, rest[:1]
		}
	}
	address, code, number, ok := "", "", "", false
	switch {
	case bad == nil:
		rest = rest[1:]
	case !errors.Is(bad, device.ErrNoInvite):
		return bad
	default:
		if code, number, ok = device.ParseCode(rest[0]); ok {
			rest = rest[1:]
		} else if len(rest) > 1 {
			if code, number, ok = device.ParseCode(rest[1]); ok {
				address, rest = rest[0], rest[2:]
			}
		}
		if !ok {
			return usageError(fmt.Sprintf("%q is not a code. Paste the whole line that syn pair shows on the other machine", rest[0]))
		}
	}
	if len(rest) > 1 {
		return usageError(fmt.Sprintf("did not expect %q", rest[1]))
	}

	if in != nil && device.MadeHere(in) {
		return errors.New("this code is for another machine, not for the one that made it. To sync two folders on the same machine, use: syn link <folder>")
	}

	// See what is wrong with the folder before the code is used up.
	p := &place{app: a}
	if len(rest) == 1 {
		p.chosen = a.within(rest[0])
	}
	if err := p.check(); err != nil {
		return err
	}
	var link *replica.Link
	var s *engine.Session
	if in != nil {
		link, s, err = a.accept(in)
	} else {
		link, err = a.joinNearby(address, code, number)
	}
	if err != nil {
		return err
	}
	return a.settle(p, link, s, noSync)
}

// accept uses a long code. If this machine has a login of its own there, it is
// used, and the session goes on. A server that is reached that way installs what
// it needs by itself, and may run syn.yml, because we could do so anyway.
func (a *app) accept(in *device.Invite) (*replica.Link, *engine.Session, error) {
	a.progress("Looking for the other machine")
	refused := false
	for _, link := range transport.Known(a.ctx, in) {
		a.progress("Connecting to %s", link.Name)
		s, err := a.dial(link, true)
		if err != nil {
			continue // there are other ways
		}
		folder, proof, err := s.Claim(device.ClaimID(in.Seed))
		if err == nil && hmac.Equal(proof, device.ClaimProof(in.Seed)) {
			link.Path = folder
			return link, s, nil
		}
		s.Close()
		var said *wire.RemoteError
		refused = refused || err == nil || errors.As(err, &said)
	}
	if a.ctx.Err() != nil {
		return nil, nil, a.ctx.Err()
	}
	a.progress("Looking for the other machine")
	link, err := device.Accept(a.ctx, in)
	if err != nil && refused && a.ctx.Err() == nil {
		err = device.ErrUsed // the right machine has said so
	}
	return link, nil, err
}

// joinNearby uses a short code.
func (a *app) joinNearby(address, code, number string) (*replica.Link, error) {
	if address != "" {
		return device.Join(a.ctx, address, code)
	}
	a.progress("Looking for the other machine")
	found := device.Search(a.ctx, number, "")
	if a.ctx.Err() != nil {
		return nil, a.ctx.Err()
	}
	if len(found) == 0 {
		return nil, fmt.Errorf("no machine on this network is waiting with a code that starts with %s.\nIf it is somewhere else, or a firewall is in the way, paste the long line that syn pair shows there", number)
	}
	// The same machine can answer from several addresses.
	names := map[string]bool{}
	var list []string
	for _, f := range found {
		names[f.Name] = true
		list = append(list, fmt.Sprintf("  %s at %s", name(f.Name), f.Addr))
	}
	if len(names) > 1 {
		return nil, fmt.Errorf("several machines are waiting with that number:\n%s\nAdd the right address: syn join <address> %s", strings.Join(list, "\n"), code)
	}
	return device.Join(a.ctx, found[0].Addr, code)
}

// place finds the folder for a project that a code leads to. That is the folder
// the user is in, or one in there that has the project's name, if it is empty, has
// the same files or was connected to it before. Otherwise it is a new folder,
// unless the user wants to mix.
type place struct {
	*app
	chosen string // named by the user, who will know why
	link   *replica.Link
	s      *engine.Session
	c      *engine.Comparison // if both sides were compared already
}

// check finds problems that can be found without the other machine.
func (p *place) check() error {
	dir, err := replica.Canonical(cmp.Or(p.chosen, p.dir))
	if err == nil {
		r, err := replica.Open(dir)
		if err == nil {
			err = connected(r)
		}
		if err != nil && !errors.Is(err, replica.ErrUnknown) {
			return err
		}
		// In a folder with far more than a project, there can be a new one.
		if err := replica.Suitable(dir); err != nil && (p.chosen != "" || !errors.Is(err, replica.ErrTooMuch)) {
			return err
		}
	} else if dir, err = filepath.Abs(cmp.Or(p.chosen, p.dir)); err != nil {
		return err
	}
	for { // the closest folder that is there
		if _, err := os.Stat(dir); err == nil || filepath.Dir(dir) == dir {
			break
		}
		dir = filepath.Dir(dir)
	}
	try, err := os.MkdirTemp(dir, ".syn-")
	if err != nil {
		var where *os.PathError
		if errors.As(err, &where) {
			err = where.Err
		}
		return fmt.Errorf("cannot write in %s: %w", dir, err)
	}
	return os.Remove(try)
}

// open makes dir this side of the session.
func (p *place) open(dir string) error {
	r, err := p.unlinked(dir)
	if err != nil {
		return err
	}
	r.Link = p.link
	if p.s == nil {
		p.s, err = p.connect(r, false)
	} else {
		err = p.s.Open(r, p.link.Path, false)
	}
	return err
}

// try opens dir and reports whether the project belongs there. It looks at the
// names on top first, because reading a folder with everything the user has can
// take long.
func (p *place) try(dir string) (bool, error) {
	_, before := replica.Open(dir)
	if err := p.open(dir); err != nil {
		var busy connectedError
		if errors.Is(err, replica.ErrTooMuch) || errors.As(err, &busy) {
			return false, nil
		}
		return false, err
	}
	if p.yes || !p.s.Here.Base(p.s.There.ID).IsZero() { // they have been connected before
		return true, nil
	}
	if !strangers(onTop(dir), visible(p.s.There.Names), 10) {
		c, err := p.s.Compare(p.ctx, nil)
		if err != nil {
			return false, err
		}
		if !strangers(files(c.Here), files(c.There), 3) {
			p.c = c
			return true, nil
		}
	}
	if errors.Is(before, replica.ErrUnknown) {
		p.s.Here.Unlock()
		p.s.Here.Forget()
	}
	return false, nil
}

// find opens the right folder.
func (p *place) find() error {
	if p.chosen != "" {
		if err := os.MkdirAll(p.chosen, 0o755); err != nil {
			return err
		}
		return p.open(p.chosen)
	}
	if ok, err := p.try(p.dir); ok || err != nil {
		return err
	}
	inside := filepath.Join(p.dir, projectName(p.link.Path))
	if len(onTop(inside)) > 0 {
		if ok, err := p.try(inside); ok || err != nil {
			return err
		}
	}
	dir := inside
	for i := 2; !free(dir); i++ {
		dir = fmt.Sprintf("%s-%d", inside, i)
	}
	if root, err := replica.Canonical(p.dir); err == nil && replica.Suitable(root) == nil {
		p.done()
		p.tell("%s has other files than %s.", root, p.link)
		if p.confirm(fmt.Sprintf("Put the project in there all the same? Otherwise it goes into a new folder, %s.", filepath.Base(dir))) {
			return p.open(p.dir)
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return p.open(dir)
}

// free reports whether a new project can go to dir.
func free(dir string) bool {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	r, err := replica.Open(dir)
	return len(entries) == 0 && (err != nil || r.Link == nil)
}

// settle saves the link that a code has led to and syncs for the first time.
func (a *app) settle(p *place, link *replica.Link, s *engine.Session, noSync bool) error {
	p.link, p.s = link, s
	defer func() {
		if p.s != nil {
			p.s.Close()
		}
	}()
	if err := p.find(); err != nil {
		return err
	}
	s, c := p.s, p.c
	if c == nil {
		var err error
		if c, err = s.Compare(a.ctx, nil); err != nil {
			return err
		}
	}
	s.Here.Link.Path = s.There.Root
	if err := a.keep(s); err != nil {
		return err
	}
	where := "here"
	if dir, err := replica.Canonical(a.dir); err == nil && dir != s.Here.Root {
		where = "in " + s.Here.Root
	}
	if noSync {
		a.preview(s, c)
		a.say("\nRun syn %s to sync.", where)
		return nil
	}
	if err := s.Release(); err != nil { // the sync looks at both sides again
		return err
	}
	out, in := c.Plan.ToTheirs, c.Plan.ToOurs
	if !a.yes && (large(out) || large(in)) {
		a.say("This is a lot for a first sync: %s (%s) to send and %s (%s) to receive.", plural(len(out), "file"), size(bytesIn(out)), plural(len(in), "file"), size(bytesIn(in)))
		if !a.confirm("Go ahead?") {
			a.say("Nothing was synced yet. When you are ready, run syn %s.", where)
			return nil
		}
	}
	_, err := a.syncOnce(s, nil, true, false)
	if err == nil || errors.Is(err, errAttention) {
		a.say("\nFrom now on, run syn %s to sync, or syn watch to keep both sides the same.", where)
	}
	return err
}

// large reports whether this is more than what people expect from a side project,
// perhaps because it is the wrong folder.
func large(changes []merge.Change) bool { return len(changes) > 2000 || bytesIn(changes) > 200<<20 }

// strangers reports whether two folders have nothing to do with each other: there
// is something in both, but of the smaller one, less than one name in so many is in
// the other, too.
func strangers(ours, theirs []string, many int) bool {
	have := map[string]bool{}
	for _, n := range ours {
		have[strings.ToLower(n)] = true
	}
	same := 0
	for _, n := range theirs {
		if have[strings.ToLower(n)] {
			same++
		}
	}
	return same*many < min(len(ours), len(theirs))
}

func files(side merge.Side) []string {
	var out []string
	for path, e := range side.Files {
		if e.Mode != object.Dir {
			out = append(out, path)
		}
	}
	return visible(out)
}

func onTop(dir string) []string {
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return visible(names)
}

// visible leaves out what lies in many folders and says nothing about them.
func visible(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(n string) bool {
		return strings.HasPrefix(n, ".") || strings.EqualFold(n, "desktop.ini") || strings.EqualFold(n, "thumbs.db")
	})
}

var (
	notInFolderName = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1f]+`)
	reserved        = regexp.MustCompile(`(?i)^(con|prn|aux|nul|com\d|lpt\d)(\.|$)`)
)

// projectName turns the path of a folder on another machine into a folder name
// that is fine everywhere.
func projectName(path string) string {
	path = strings.TrimRight(path, `/\`)
	n := path[strings.LastIndexAny(path, `/\`)+1:]
	n = strings.Trim(notInFolderName.ReplaceAllString(n, "-"), " .-")
	if n == "" || reserved.MatchString(n) {
		n = "project-" + n
	}
	return strings.TrimRight(n, "-")
}
