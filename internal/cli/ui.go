package cli

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"
)

// ui prints to the terminal. Results go to out, everything that is only
// interesting while waiting goes to err.
type ui struct {
	out, err io.Writer
	in       io.Reader
	color    bool // out understands colors
	live     bool // err can redraw a line
	asks     bool // there is someone to answer questions
	width    int

	mu    sync.Mutex
	shown bool // a progress line is on the screen
	next  time.Time
}

func newUI() *ui {
	u := &ui{out: os.Stdout, err: os.Stderr, in: os.Stdin, width: 80}
	u.color = term.IsTerminal(int(os.Stdout.Fd())) && os.Getenv("NO_COLOR") == "" && enableColor(os.Stdout)
	u.live = term.IsTerminal(int(os.Stderr.Fd())) && enableColor(os.Stderr) && os.Getenv("TERM") != "dumb"
	u.asks = term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
	if w, _, err := term.GetSize(int(os.Stderr.Fd())); err == nil && w > 20 {
		u.width = w
	}
	return u
}

func (u *ui) paint(code, s string) string {
	if !u.color || s == "" {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (u *ui) bold(s string) string   { return u.paint("1", s) }
func (u *ui) dim(s string) string    { return u.paint("2", s) }
func (u *ui) red(s string) string    { return u.paint("31", s) }
func (u *ui) green(s string) string  { return u.paint("32", s) }
func (u *ui) yellow(s string) string { return u.paint("33", s) }
func (u *ui) cyan(s string) string   { return u.paint("36", s) }

func (u *ui) clear() {
	if u.shown {
		fmt.Fprint(u.err, "\r\x1b[K")
		u.shown = false
	}
}

// say prints a line.
func (u *ui) say(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	fmt.Fprintf(u.out, format+"\n", args...)
}

// capture returns what f would have printed.
func (u *ui) capture(f func()) string {
	var b strings.Builder
	out := u.out
	u.out = &b
	defer func() { u.out = out }()
	f()
	return b.String()
}

// tell prints a line about what is going on, as opposed to a result.
func (u *ui) tell(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	fmt.Fprintf(u.err, format+"\n", args...)
}

// progress shows a line that the next output replaces.
func (u *ui) progress(format string, args ...any) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.live || time.Now().Before(u.next) {
		return
	}
	u.next = time.Now().Add(60 * time.Millisecond)
	line := fmt.Sprintf(format, args...)
	if utf8.RuneCountInString(line) >= u.width {
		line = string([]rune(line)[:u.width-1])
	}
	fmt.Fprint(u.err, "\r\x1b[K", line)
	u.shown = true
}

func (u *ui) done() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	u.next = time.Time{}
}

// confirm asks a yes-or-no question. Without someone to answer it is a no.
func (u *ui) confirm(question string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.clear()
	if !u.asks {
		return false
	}
	fmt.Fprintf(u.err, "%s [y/N] ", question)
	line, _ := bufio.NewReader(u.in).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}

// name prepares a file name for the terminal.
func name(path string) string {
	for _, c := range path {
		if !strconv.IsPrint(c) || c == utf8.RuneError {
			return strconv.Quote(path)
		}
	}
	return path
}

func size(n int64) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d bytes", n)
	case n < 1<<20:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	case n < 1<<30:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

func seconds(d float64) string {
	if d < 60 {
		return fmt.Sprintf("%.1fs", d)
	}
	return time.Duration(d * float64(time.Second)).Round(time.Second).String()
}
