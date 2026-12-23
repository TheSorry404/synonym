package tasks

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/replica"
)

// Event reports progress of a run.
type Event struct {
	Task string  `json:"task,omitempty"`
	Kind string  `json:"kind"` // step, line, ok, up, failed, skipped or note
	Text string  `json:"text,omitempty"`
	Took float64 `json:"took,omitempty"` // seconds
}

// Options says what to run.
type Options struct {
	Root    string
	State   string   // where task state and logs are kept
	Changed []string // paths the sync changed
	Only    []string // run just these tasks, whatever changed
	All     bool     // run every task that is not manual, whatever changed
	Force   bool     // also run steps whose "when" does not match
	Emit    func(Event)

	// CheckFor is how long a service may take to pass its check.
	CheckFor time.Duration
}

// Result is the outcome of one task.
type Result struct {
	Task   string    `json:"task"`
	Status string    `json:"status"` // ok, failed or skipped
	Why    string    `json:"why,omitempty"`
	At     time.Time `json:"at"`
	Took   float64   `json:"took,omitempty"`
}

// ErrRunning means another run has not finished.
var ErrRunning = errors.New("tasks are still running from an earlier sync")

type runner struct {
	Options
	cfg  *Config
	base []string // environment
	list string   // file with the changed paths

	mu    sync.Mutex
	clean map[string]bool // steps and tasks that succeeded and are still current
}

func fingerprint(v ...any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:12])
}

func taskKey(t *Task) string { return "task " + t.Name + " " + fingerprint(t) }
func stepKey(t *Task, s Step) string {
	return "step " + t.Name + " " + fingerprint(t.Dir, s.Run)
}

// Run runs the tasks that are due. A task is due when something it cares about
// changed, or when it did not succeed last time. The result lists the tasks that
// were due; it is empty if there was nothing to do.
func Run(ctx context.Context, cfg *Config, o Options) ([]Result, error) {
	if o.CheckFor == 0 {
		o.CheckFor = time.Minute
	}
	if err := os.MkdirAll(o.State, 0o700); err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	lock, err := replica.WaitLock(lctx, filepath.Join(o.State, "lock"))
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, ErrRunning
	}
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()

	r := &runner{Options: o, cfg: cfg, clean: map[string]bool{}}
	r.load()
	r.retire(ctx)
	for _, name := range o.Only {
		if cfg.Task(name) == nil {
			return nil, fmt.Errorf("there is no task called %q in %s", name, FileName)
		}
	}
	due := r.due()
	if len(due) == 0 {
		return nil, nil
	}
	if r.base, err = loginEnv(10 * time.Second); err != nil {
		r.Emit(Event{Task: DefaultTask, Kind: "note", Text: "could not load your login settings, such as the PATH: " + err.Error()})
	}
	r.list = filepath.Join(o.State, "changed.txt")
	if err := os.WriteFile(r.list, []byte(strings.Join(o.Changed, "\n")+"\n"), 0o600); err != nil {
		return nil, err
	}

	// Mark everything that is due as unfinished first. If the run fails or is
	// cut off, what was not reached runs next time even if nothing changes.
	plan := map[*Task][]Step{}
	for _, t := range due {
		delete(r.clean, taskKey(t))
		for _, s := range t.Steps {
			if !s.When.Set() || o.Force || !r.clean[stepKey(t, s)] || s.When.Any(o.Changed) {
				plan[t] = append(plan[t], s)
				delete(r.clean, stepKey(t, s))
			}
		}
	}
	if err := r.save(); err != nil {
		return nil, err
	}

	results := make([]Result, len(due))
	finished := map[string]chan struct{}{}
	index := map[string]int{}
	for i, t := range due {
		finished[t.Name], index[t.Name] = make(chan struct{}), i
	}
	slots := make(chan struct{}, max(2, runtime.NumCPU()))
	var wg sync.WaitGroup
	for i, t := range due {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(finished[t.Name])
			res := Result{Task: t.Name, Status: "ok", At: time.Now().UTC().Truncate(time.Second)}
			for _, need := range t.Needs {
				if ch := finished[need]; ch != nil {
					<-ch
					if n := results[index[need]]; n.Status != "ok" {
						res.Status, res.Why = "skipped", need+" did not succeed"
					}
				}
			}
			if res.Status == "ok" {
				slots <- struct{}{}
				start := time.Now()
				if err := r.task(ctx, t, plan[t]); err != nil {
					res.Status, res.Why = "failed", err.Error()
				}
				res.Took = time.Since(start).Seconds()
				<-slots
			}
			results[i] = res
			kind := res.Status
			if kind == "ok" && t.Start != "" {
				kind = "up"
			}
			r.Emit(Event{Task: t.Name, Kind: kind, Text: res.Why, Took: res.Took})
			if data, err := json.Marshal(res); err == nil {
				disk.WriteFile(filepath.Join(r.dir(t.Name), "result.json"), data, 0o600)
			}
		}()
	}
	wg.Wait()
	return results, ctx.Err()
}

func (r *runner) dir(task string) string { return filepath.Join(r.State, task) }

func (r *runner) load() {
	if data, err := os.ReadFile(filepath.Join(r.State, "clean.json")); err == nil {
		json.Unmarshal(data, &r.clean)
	}
}

// save writes the finished steps and tasks, dropping what syn.yml no longer has.
func (r *runner) save() error {
	keep := map[string]bool{}
	for _, t := range r.cfg.Tasks {
		if k := taskKey(t); r.clean[k] {
			keep[k] = true
		}
		for _, s := range t.Steps {
			if k := stepKey(t, s); r.clean[k] {
				keep[k] = true
			}
		}
	}
	data, err := json.Marshal(keep)
	if err != nil {
		return err
	}
	return disk.WriteFile(filepath.Join(r.State, "clean.json"), data, 0o600)
}

func (r *runner) succeed(key string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.clean[key] = true
	return r.save()
}

func (r *runner) due() []*Task {
	want := map[string]bool{}
	var need func(t *Task)
	need = func(t *Task) {
		want[t.Name] = true
		for _, n := range t.Needs {
			if dep := r.cfg.Task(n); !r.clean[taskKey(dep)] && !want[n] {
				need(dep)
			}
		}
	}
	for _, name := range r.Only {
		need(r.cfg.Task(name))
	}
	if len(r.Only) == 0 {
		for _, t := range r.cfg.Tasks {
			changed := len(r.Changed) > 0
			if t.When.Set() {
				changed = t.When.Any(r.Changed)
			}
			if !t.Manual && (r.All || r.Force || changed || !r.clean[taskKey(t)] || down(r.dir(t.Name))) {
				want[t.Name] = true
			}
		}
	}
	var out []*Task
	for _, t := range r.cfg.Tasks {
		if want[t.Name] {
			out = append(out, t)
		}
	}
	return out
}

// down reports whether a service should be running but is not, because the
// machine was restarted.
func down(dir string) bool {
	st := readState(dir)
	return (st.Status == "running" || st.Status == "restarting") && !alive(dir)
}

// retire stops services that syn.yml no longer mentions.
func (r *runner) retire(ctx context.Context) {
	entries, _ := os.ReadDir(r.State)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if t := r.cfg.Task(e.Name()); t != nil && t.Start != "" {
			continue
		}
		if dir := r.dir(e.Name()); alive(dir) {
			if err := stopService(ctx, dir); err == nil {
				r.Emit(Event{Task: e.Name(), Kind: "note", Text: "stopped; it is no longer in " + FileName})
			}
		}
	}
}

func (r *runner) task(ctx context.Context, t *Task, steps []Step) error {
	dir := r.dir(t.Name)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	work := filepath.Join(r.Root, filepath.FromSlash(t.Dir))
	if st, err := os.Stat(work); err != nil || !st.IsDir() {
		return fmt.Errorf("the folder %s does not exist", t.Dir)
	}
	env, err := r.env(t)
	if err != nil {
		return err
	}
	log, err := os.Create(filepath.Join(dir, "steps.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	out := &lineWriter{emit: func(line string) {
		fmt.Fprintln(log, line)
		r.Emit(Event{Task: t.Name, Kind: "line", Text: line})
	}}
	for _, s := range steps {
		r.Emit(Event{Task: t.Name, Kind: "step", Text: s.Run})
		fmt.Fprintln(log, "$ "+s.Run)
		sctx, cancel := context.WithTimeout(ctx, t.Timeout)
		hint := time.AfterFunc(time.Minute, func() {
			r.Emit(Event{Task: t.Name, Kind: "note", Text: `still running after a minute. A command that is meant to keep running belongs under "start", not "run"`})
		})
		_, err := runCommand(sctx, s.Run, work, env, out)
		hint.Stop()
		timedOut := ctx.Err() == nil && errors.Is(sctx.Err(), context.DeadlineExceeded)
		cancel()
		out.Flush()
		if timedOut {
			return fmt.Errorf("stopped after %s: %s", t.Timeout, firstLine(s.Run))
		}
		if ctx.Err() != nil {
			return errors.New("interrupted")
		}
		if err != nil {
			return fmt.Errorf("%s: %s", firstLine(s.Run), describeExit(err))
		}
		if err := r.succeed(stepKey(t, s)); err != nil {
			return err
		}
	}
	if t.Start != "" {
		r.Emit(Event{Task: t.Name, Kind: "step", Text: t.Start})
		from := int64(0)
		if st, err := os.Stat(filepath.Join(dir, "log")); err == nil {
			from = st.Size()
		}
		err := startService(ctx, dir, spec{t.Start, work, env}, t.Check, r.CheckFor)
		// Show what the service said while it was starting.
		for _, line := range tail(filepath.Join(dir, "log"), from, 30) {
			if !strings.HasPrefix(line, "[synonym] ") {
				r.Emit(Event{Task: t.Name, Kind: "line", Text: line})
			}
		}
		if err != nil {
			return err
		}
	}
	return r.succeed(taskKey(t))
}

func firstLine(s string) string {
	line, rest, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if rest != "" {
		line += " ..."
	}
	return line
}

func (r *runner) env(t *Task) ([]string, error) {
	env := append([]string(nil), r.base...)
	for _, name := range t.EnvFile {
		data, err := os.ReadFile(filepath.Join(r.Root, filepath.FromSlash(name)))
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s does not exist on this machine. Files like it are not synced because they often hold secrets; create it here", name)
		}
		if err != nil {
			return nil, err
		}
		env = append(env, parseEnv(data)...)
	}
	names := make([]string, 0, len(t.Env))
	for k := range t.Env {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		env = append(env, k+"="+t.Env[k])
	}
	return append(env, "SYN_TASK="+t.Name, "SYN_CHANGED_FILES="+r.list), nil
}

// parseEnv reads the usual KEY=value lines, with optional quotes and "export".
func parseEnv(data []byte) []string {
	var out []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		k, v, ok := strings.Cut(line, "=")
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if !ok || k == "" || strings.HasPrefix(k, "#") {
			continue
		}
		if n := len(v); n >= 2 && (v[0] == '"' || v[0] == '\'') && v[n-1] == v[0] {
			v = v[1 : n-1]
		} else if i := strings.Index(v, " #"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		out = append(out, k+"="+v)
	}
	return out
}

// lineWriter splits output into lines.
type lineWriter struct {
	mu   sync.Mutex
	buf  []byte
	emit func(string)
}

const maxLine = 8 << 10

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf = append(w.buf, p...)
	for {
		i := bytes.IndexByte(w.buf, '\n')
		if i < 0 {
			if len(w.buf) < maxLine {
				return len(p), nil
			}
			i = maxLine
			w.emit(string(w.buf[:i]))
			w.buf = w.buf[i:]
			continue
		}
		line := string(bytes.TrimRight(w.buf[:i], "\r"))
		// A progress bar redraws one line many times; keep its last state.
		if j := strings.LastIndexByte(line, '\r'); j >= 0 {
			line = line[j+1:]
		}
		w.emit(strings.ToValidUTF8(line, "\uFFFD"))
		w.buf = w.buf[i+1:]
	}
}

func (w *lineWriter) Flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.buf) > 0 {
		w.emit(strings.ToValidUTF8(string(w.buf), "\uFFFD"))
		w.buf = nil
	}
}

// tail returns up to n lines from the end of a file, starting no earlier than
// the byte offset from.
func tail(path string, from int64, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	if st.Size() < from {
		from = 0 // rotated since
	}
	from = max(from, st.Size()-1<<20)
	if _, err := f.Seek(from, io.SeekStart); err != nil {
		return nil
	}
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if lines = append(lines, sc.Text()); len(lines) > n {
			lines = lines[1:]
		}
	}
	return lines
}

// Info describes a task for "syn ps".
type Info struct {
	Name     string    `json:"name"`
	Service  bool      `json:"service"`
	Status   string    `json:"status"`
	Detail   string    `json:"detail,omitempty"`
	Since    time.Time `json:"since"`
	Pid      int       `json:"pid,omitempty"`
	Restarts int       `json:"restarts,omitempty"`
}

// List reports on every task that has run.
func List(state string) []Info {
	entries, _ := os.ReadDir(state)
	var out []Info
	for _, e := range entries {
		dir := filepath.Join(state, e.Name())
		if !e.IsDir() {
			continue
		}
		in := Info{Name: e.Name()}
		var res Result
		if data, err := os.ReadFile(filepath.Join(dir, "result.json")); err == nil && json.Unmarshal(data, &res) == nil {
			in.Status, in.Detail, in.Since = res.Status, res.Why, res.At
		}
		if exists(filepath.Join(dir, "service.json")) {
			in.Service = true
			st := readState(dir)
			up := alive(dir)
			if up || in.Status == "ok" {
				in.Status, in.Detail, in.Since, in.Pid, in.Restarts = st.Status, st.Exit, st.Since, st.Pid, st.Restarts
			}
			if !up && (st.Status == "running" || st.Status == "restarting") {
				in.Status, in.Detail, in.Pid = "down", "was running before the machine restarted", 0
			}
		}
		if in.Status != "" {
			out = append(out, in)
		}
	}
	return out
}

// Stop stops services: the named one, or all if name is empty. It returns the
// names of those that were running.
func Stop(ctx context.Context, state, name string) ([]string, error) {
	entries, _ := os.ReadDir(state)
	var stopped []string
	for _, e := range entries {
		dir := filepath.Join(state, e.Name())
		if !e.IsDir() || name != "" && e.Name() != name || !alive(dir) {
			continue
		}
		if err := stopService(ctx, dir); err != nil {
			return stopped, fmt.Errorf("%s: %w", e.Name(), err)
		}
		stopped = append(stopped, e.Name())
	}
	return stopped, nil
}

// Resume starts services that were running when the machine went down.
func Resume(state string) (started []string, err error) {
	entries, _ := os.ReadDir(state)
	for _, e := range entries {
		dir := filepath.Join(state, e.Name())
		if !down(dir) {
			continue
		}
		if e := launch(dir); e != nil {
			err = errors.Join(err, e)
			continue
		}
		started = append(started, e.Name())
	}
	return started, err
}

// Logs writes the last lines a task printed, and with follow keeps writing new
// ones until ctx ends.
func Logs(ctx context.Context, state, name string, lines int, follow bool, w io.Writer) error {
	if name == "" {
		infos := List(state)
		for _, in := range infos {
			if in.Service || len(infos) == 1 {
				if name != "" {
					return errors.New("there are several services; say which one: syn logs <name>")
				}
				name = in.Name
			}
		}
		if name == "" {
			return errors.New("nothing has run yet, or say which task: syn logs <name>")
		}
	}
	if !goodName.MatchString(name) {
		return fmt.Errorf("there is no task called %q", name)
	}
	path := filepath.Join(state, name, "log")
	if !exists(path) {
		path = filepath.Join(state, name, "steps.log")
	}
	if !exists(path) {
		return fmt.Errorf("there is no output from a task called %q", name)
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	at := st.Size()
	for _, l := range tail(path, 0, lines) {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	for follow {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(200 * time.Millisecond):
		}
		f, err := os.Open(path)
		if err != nil {
			continue // between two log files
		}
		if st, err := f.Stat(); err == nil && st.Size() != at {
			if st.Size() < at {
				at = 0
			}
			f.Seek(at, io.SeekStart)
			n, err := io.Copy(w, f)
			at += n
			if err != nil {
				f.Close()
				return err
			}
		}
		f.Close()
	}
	return nil
}
