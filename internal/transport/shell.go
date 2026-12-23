package transport

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TheSorry404/synonym/internal/replica"
	"github.com/TheSorry404/synonym/internal/wire"
)

// Getting a program running on a machine that only offers a shell:
//
// The command, for example "ssh host sh", starts a shell that reads commands
// from its input. The first line we send runs synonym if this exact version is
// there; it then takes over the shell's input and output. Otherwise the shell
// says what machine it is, and we send the matching program through the same
// connection. That way there is one login, one password prompt at most, and
// nothing has to be quoted for whatever shell the user has there.

const probe = `h=${SYNONYM_HOME:-"$HOME/.synonym"}; b="$h/bin/syn-%[1]s"; if [ -x "$b" ]; then exec "$b" serve --stdio; else printf '\nsynonym-needs %%s %%s\n' "$(uname -s)" "$(uname -m)"; fi
`

const install = `mkdir -p "$h/bin" && chmod 700 "$h" && printf '\nsynonym-send\n' && head -c %[2]d | gzip -dc > "$b.$$" && chmod 700 "$b.$$" && mv -f "$b.$$" "$b" && ln -sf "syn-%[1]s" "$h/bin/syn" && exec "$b" serve --stdio; rm -f "$b.$$"; exit 1
`

// installed matches what the script above leaves in the bin folder: programs, and
// unfinished ones.
var installed = regexp.MustCompile(`^syn-[0-9a-f]{12}(\.\d+)?$`)

// Tidy removes programs that were installed on this machine by the script above
// and have not been used for a week. Every machine that connects brings the
// version it needs, so more than one can be in use.
func Tidy() {
	if self, err := os.Executable(); err == nil {
		tidy(self, time.Now())
	}
}

func tidy(self string, now time.Time) {
	dir, name := filepath.Split(self)
	if !installed.MatchString(name) {
		return
	}
	os.Chtimes(self, now, now)
	current, _ := os.Readlink(filepath.Join(dir, "syn"))
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if e.Name() == name || e.Name() == current || !installed.MatchString(e.Name()) {
			continue
		}
		if st, err := e.Info(); err == nil && st.Mode().IsRegular() && now.Sub(st.ModTime()) > 7*24*time.Hour {
			os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// process is a running command whose input and output are the connection.
type process struct {
	name string
	cmd  *exec.Cmd
	in   io.WriteCloser
	out  *bufio.Reader
	errs lastWords
	once sync.Once
	// ahead is what was read while looking for a marker and still has to be
	// delivered.
	ahead string
}

func overShell(ctx context.Context, link *replica.Link, argv []string, opt Options) (_ io.ReadWriteCloser, err error) {
	id, err := programID()
	if err != nil {
		return nil, err
	}
	p := &process{name: link.Name, cmd: exec.Command(argv[0], argv[1:]...)}
	p.cmd.Stderr = &p.errs
	// A connection shared through ssh's ControlMaster keeps the error output
	// open after ssh has ended.
	p.cmd.WaitDelay = time.Second
	if p.in, err = p.cmd.StdinPipe(); err != nil {
		return nil, err
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p.out = bufio.NewReaderSize(out, 64<<10)
	if err := p.cmd.Start(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, fmt.Errorf("the program %s is not installed on this machine", argv[0])
		}
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { p.cmd.Process.Kill() })
	defer stop()
	defer func() {
		if err != nil {
			p.Close()
			if ctx.Err() != nil {
				err = ctx.Err()
			}
		}
	}()

	script := fmt.Sprintf(probe, id)
	if home := os.Getenv("SYNONYM_REMOTE_HOME"); home != "" {
		script = "SYNONYM_HOME='" + strings.ReplaceAll(home, "'", `'\''`) + "'; export SYNONYM_HOME; " + script
	}
	if _, err := io.WriteString(p.in, script); err != nil {
		return nil, p.explain(link, err)
	}
	limit := time.AfterFunc(20*time.Second, func() {
		if opt.Quiet { // some logins lead to a menu, and nobody is there to choose
			p.cmd.Process.Kill()
		}
	})
	line, err := p.marker("synonym-needs ")
	limit.Stop()
	if err != nil {
		return nil, p.explain(link, err)
	}
	if line == "" {
		return p, nil
	}

	goos, goarch, err := platform(line)
	if err != nil {
		return nil, err
	}
	gz, err := program(goos, goarch)
	if err != nil {
		return nil, err
	}
	opt.Say(fmt.Sprintf("Installing synonym on %s (%s/%s, %.1f MB)", link.Name, goos, goarch, float64(len(gz))/1e6))
	if _, err := fmt.Fprintf(p.in, install, id, len(gz)); err != nil {
		return nil, p.explain(link, err)
	}
	if _, err := p.marker("synonym-send"); err != nil {
		return nil, p.explain(link, err)
	}
	for sent := 0; sent < len(gz); {
		n, err := p.in.Write(gz[sent:min(sent+32<<10, len(gz))])
		if err != nil {
			return nil, p.explain(link, err)
		}
		sent += n
		opt.Meter(int64(sent), int64(len(gz)))
	}
	if _, err := p.marker("synonym-needs "); err != nil {
		return nil, p.explain(link, err)
	}
	return p, nil
}

// marker reads until synonym greets, which returns an empty line, or until a
// line starts with want. Everything else is noise from login scripts.
func (p *process) marker(want string) (string, error) {
	var seen, line strings.Builder
	for {
		b, err := p.out.ReadByte()
		if err != nil {
			return "", &wire.ErrNoGreeting{Noise: strings.TrimSpace(clip(seen.String(), 300)), Err: err}
		}
		if seen.Len() < 64<<10 {
			seen.WriteByte(b)
		}
		line.WriteByte(b)
		if b != '\n' {
			continue
		}
		text := line.String()
		line.Reset()
		if strings.HasSuffix(text, wire.Greeting) {
			p.ahead = wire.Greeting
			return "", nil
		}
		if strings.HasPrefix(text, want) {
			return strings.TrimSpace(text), nil
		}
	}
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "") + "..."
	}
	return s
}

// platform translates the output of uname into Go's names.
func platform(line string) (goos, goarch string, err error) {
	f := strings.Fields(line)
	if len(f) != 3 {
		return "", "", fmt.Errorf("could not find out what kind of system the other side is: %q", line)
	}
	goos = strings.ToLower(f[1])
	switch m := f[2]; {
	case m == "x86_64" || m == "amd64":
		goarch = "amd64"
	case m == "aarch64" || m == "arm64":
		goarch = "arm64"
	case strings.HasPrefix(m, "armv"):
		goarch = "arm"
	case m == "i386" || m == "i686":
		goarch = "386"
	default:
		goarch = m
	}
	return goos, goarch, nil
}

// explain turns a failed start into something the user can act on.
func (p *process) explain(link *replica.Link, err error) error {
	p.Close() // so that all error output has arrived
	said := p.errs.String()
	var none *wire.ErrNoGreeting
	if said == "" && errors.As(err, &none) {
		said = none.Noise
	}
	if said == "" {
		said = err.Error()
	}
	msg := fmt.Sprintf("could not start synonym on %s:\n  %s", link.Name, strings.ReplaceAll(said, "\n", "\n  "))
	low := strings.ToLower(said)
	switch {
	case link.Kind == "ssh" && (strings.Contains(low, "permission denied (") || strings.Contains(low, "could not resolve") || strings.Contains(low, "connect to") || strings.Contains(low, "host key verification")):
		msg += fmt.Sprintf("\nMake sure that this works first: ssh %s", link.Target)
	case strings.Contains(low, "'sh'") || strings.Contains(low, "sh: command not found") || strings.Contains(low, "the term 'sh'"):
		msg += "\nThe other side has no Unix shell. If it is a Windows machine, use \"syn pair\" there instead."
	}
	return errors.New(msg)
}

func (p *process) Read(b []byte) (int, error) {
	if p.ahead != "" {
		n := copy(b, p.ahead)
		p.ahead = p.ahead[n:]
		return n, nil
	}
	return p.out.Read(b)
}

func (p *process) Write(b []byte) (int, error) { return p.in.Write(b) }

// Close ends the connection. The other side notices the end of its input and
// stops by itself; a command that does not is stopped.
func (p *process) Close() error {
	p.once.Do(func() {
		p.in.Close()
		t := time.AfterFunc(2*time.Second, func() { p.cmd.Process.Kill() })
		p.cmd.Wait()
		t.Stop()
	})
	return nil
}

// Said returns the error output of the command, which often explains why a
// connection broke.
func (p *process) Said() string { return p.errs.String() }

// lastWords keeps the end of what is written to it.
type lastWords struct {
	mu  sync.Mutex
	buf []byte
}

func (w *lastWords) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	if extra := len(w.buf) - 4<<10; extra > 0 {
		w.buf = w.buf[extra:]
	}
	return len(p), nil
}

func (w *lastWords) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(string(w.buf), "?"), "\r", ""))
}
