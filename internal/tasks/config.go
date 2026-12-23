// Package tasks runs the commands described in a project's syn.yml after a sync:
// builds, tests, and services that keep running.
package tasks

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/object"
)

// FileName is the name of the task file in a project's root folder.
const FileName = "syn.yml"

// DefaultTask is the name of the only task in a file without a tasks section.
const DefaultTask = "app"

// Filter selects paths with gitignore-style patterns.
type Filter struct {
	Lines    []string
	patterns ignore.Patterns
}

func newFilter(lines []string) Filter { return Filter{lines, ignore.ParsePatterns(lines)} }

// Set reports whether there is a filter at all.
func (f Filter) Set() bool { return len(f.Lines) > 0 }

// Any reports whether the filter selects at least one of the paths.
func (f Filter) Any(paths []string) bool {
	for _, p := range paths {
		if f.patterns.Match(p) {
			return true
		}
	}
	return false
}

// Step is one command that is expected to finish.
type Step struct {
	Run  string
	When Filter
}

// Task is a list of steps, optionally followed by a service to start.
type Task struct {
	Name    string
	Steps   []Step
	Start   string
	Check   string
	Needs   []string
	When    Filter
	Env     map[string]string
	EnvFile []string
	Dir     string
	Timeout time.Duration
	Manual  bool
}

// Config is a parsed syn.yml.
type Config struct {
	Tasks    []*Task
	Rollback bool
}

// Task returns the task with the given name, or nil.
func (c *Config) Task(name string) *Task {
	for _, t := range c.Tasks {
		if t.Name == name {
			return t
		}
	}
	return nil
}

// Load reads syn.yml from a project folder. It returns nil if there is none.
func Load(root string) (*Config, error) {
	data, err := os.ReadFile(filepath.Join(root, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", FileName, err)
	}
	return c, nil
}

// DefaultTimeout ends a step that hangs.
const DefaultTimeout = 30 * time.Minute

var (
	taskKeys = []string{"run", "start", "check", "needs", "when", "env", "env-file", "dir", "timeout", "manual"}
	topKeys  = []string{"run", "start", "check", "when", "env", "env-file", "dir", "timeout", "rollback", "tasks"}
	goodName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

// Parse reads the text of a syn.yml.
func Parse(data []byte) (*Config, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, errors.New(strings.TrimPrefix(err.Error(), "yaml: "))
	}
	if len(doc.Content) == 0 {
		return &Config{}, nil
	}
	top := doc.Content[0]
	if top.Kind == yaml.ScalarNode {
		return nil, at(top, `expected "key: value", for example "start: npm start"`)
	}
	keys, err := mapping(top, topKeys)
	if err != nil {
		return nil, err
	}
	c := &Config{}
	if n := keys["rollback"]; n != nil {
		if err := n.Decode(&c.Rollback); err != nil {
			return nil, at(n, "rollback must be true or false")
		}
	}
	list := keys["tasks"]
	if list == nil {
		t, err := parseTask(DefaultTask, keys)
		if err != nil {
			return nil, err
		}
		if len(t.Steps) == 0 && t.Start == "" {
			return nil, at(top, `nothing to do: add "run" or "start"`)
		}
		c.Tasks = []*Task{t}
		return c, nil
	}
	for _, k := range []string{"run", "start", "check", "when", "timeout"} {
		if keys[k] != nil {
			return nil, at(keys[k], fmt.Sprintf("%q belongs inside a task once there is a tasks section", k))
		}
	}
	shared, err := parseTask("", keys)
	if err != nil {
		return nil, err
	}
	if list.Kind != yaml.MappingNode {
		return nil, at(list, "tasks must map names to tasks")
	}
	for i := 0; i < len(list.Content); i += 2 {
		name, body := list.Content[i], list.Content[i+1]
		if !goodName.MatchString(name.Value) {
			return nil, at(name, fmt.Sprintf("%q is not a usable task name; use letters, digits, - and _", name.Value))
		}
		if c.Task(name.Value) != nil {
			return nil, at(name, "there are two tasks called "+name.Value)
		}
		var t *Task
		if body.Kind == yaml.ScalarNode || body.Kind == yaml.SequenceNode {
			t, err = parseTask(name.Value, map[string]*yaml.Node{"run": body})
		} else {
			var keys map[string]*yaml.Node
			if keys, err = mapping(body, taskKeys); err == nil {
				t, err = parseTask(name.Value, keys)
			}
		}
		if err != nil {
			return nil, err
		}
		if len(t.Steps) == 0 && t.Start == "" {
			return nil, at(name, "task "+name.Value+` has nothing to do: add "run" or "start"`)
		}
		env := map[string]string{}
		for k, v := range shared.Env {
			env[k] = v
		}
		for k, v := range t.Env {
			env[k] = v
		}
		t.Env = env
		t.EnvFile = append(append([]string(nil), shared.EnvFile...), t.EnvFile...)
		if t.Dir == "" {
			t.Dir = shared.Dir
		}
		c.Tasks = append(c.Tasks, t)
	}
	return c, c.checkNeeds(list)
}

func at(n *yaml.Node, msg string) error { return fmt.Errorf("line %d: %s", n.Line, msg) }

// mapping returns the values of a YAML mapping by key and rejects unknown keys.
func mapping(n *yaml.Node, known []string) (map[string]*yaml.Node, error) {
	if n.Kind != yaml.MappingNode {
		return nil, at(n, "expected keys and values")
	}
	out := map[string]*yaml.Node{}
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i]
		ok := false
		for _, name := range known {
			ok = ok || name == k.Value
		}
		if !ok {
			msg := fmt.Sprintf("unknown key %q", k.Value)
			if guess := closest(k.Value, known); guess != "" {
				msg += fmt.Sprintf("; did you mean %q?", guess)
			} else {
				msg += "; known keys are " + strings.Join(known, ", ")
			}
			return nil, at(k, msg)
		}
		if out[k.Value] != nil {
			return nil, at(k, fmt.Sprintf("%q appears twice", k.Value))
		}
		out[k.Value] = n.Content[i+1]
	}
	return out, nil
}

// closest finds a known word at most two typing mistakes away.
func closest(word string, known []string) string {
	best, bestDist := "", 3
	for _, k := range known {
		if d := distance(strings.ToLower(word), k); d < bestDist && d < len(k) {
			best, bestDist = k, d
		}
	}
	return best
}

func distance(a, b string) int {
	row := make([]int, len(b)+1)
	for j := range row {
		row[j] = j
	}
	for i := 1; i <= len(a); i++ {
		diag := row[0]
		row[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			diag, row[j] = row[j], min(row[j]+1, row[j-1]+1, diag+cost)
		}
	}
	return row[len(b)]
}

func parseTask(name string, keys map[string]*yaml.Node) (*Task, error) {
	t := &Task{Name: name, Timeout: DefaultTimeout, Env: map[string]string{}}
	var err error
	text := func(key string) (string, error) {
		n := keys[key]
		if n == nil {
			return "", nil
		}
		if n.Kind != yaml.ScalarNode || n.Tag == "!!null" {
			return "", at(n, key+" must be a single value")
		}
		return n.Value, nil
	}
	list := func(key string) ([]string, error) {
		n := keys[key]
		if n == nil {
			return nil, nil
		}
		return stringList(n, key)
	}
	if n := keys["run"]; n != nil {
		if t.Steps, err = parseSteps(n); err != nil {
			return nil, err
		}
	}
	if t.Start, err = text("start"); err != nil {
		return nil, err
	}
	if t.Check, err = text("check"); err != nil {
		return nil, err
	}
	if t.Check != "" && t.Start == "" {
		return nil, at(keys["check"], `check needs a "start" command to check`)
	}
	if t.Needs, err = list("needs"); err != nil {
		return nil, err
	}
	when, err := list("when")
	if err != nil {
		return nil, err
	}
	t.When = newFilter(when)
	if t.EnvFile, err = list("env-file"); err != nil {
		return nil, err
	}
	for _, f := range t.EnvFile {
		if !object.ValidPath(f) {
			return nil, at(keys["env-file"], "env-file must be a path inside the project")
		}
	}
	if t.Dir, err = text("dir"); err != nil {
		return nil, err
	}
	t.Dir = strings.Trim(strings.TrimPrefix(filepath.ToSlash(t.Dir), "./"), "/")
	if t.Dir == "." {
		t.Dir = ""
	}
	if t.Dir != "" && !object.ValidPath(t.Dir) {
		return nil, at(keys["dir"], "dir must be a folder inside the project")
	}
	if n := keys["env"]; n != nil {
		if n.Kind != yaml.MappingNode {
			return nil, at(n, "env must map names to values")
		}
		for i := 0; i < len(n.Content); i += 2 {
			if n.Content[i+1].Kind != yaml.ScalarNode {
				return nil, at(n.Content[i+1], "env values must be plain text")
			}
			t.Env[n.Content[i].Value] = n.Content[i+1].Value
		}
	}
	if n := keys["timeout"]; n != nil {
		d, err := time.ParseDuration(n.Value)
		if err != nil || d <= 0 {
			return nil, at(n, "timeout must look like 90s, 10m or 1h")
		}
		t.Timeout = d
	}
	if n := keys["manual"]; n != nil {
		if err := n.Decode(&t.Manual); err != nil {
			return nil, at(n, "manual must be true or false")
		}
	}
	return t, nil
}

func parseSteps(n *yaml.Node) ([]Step, error) {
	one := func(n *yaml.Node) (Step, error) {
		switch {
		case n.Kind == yaml.ScalarNode && n.Tag != "!!null" && strings.TrimSpace(n.Value) != "":
			return Step{Run: n.Value}, nil
		case n.Kind == yaml.MappingNode:
			keys, err := mapping(n, []string{"run", "when"})
			if err != nil {
				return Step{}, err
			}
			if keys["run"] == nil || keys["run"].Kind != yaml.ScalarNode {
				return Step{}, at(n, `a step needs a "run" command`)
			}
			s := Step{Run: keys["run"].Value}
			if w := keys["when"]; w != nil {
				when, err := stringList(w, "when")
				if err != nil {
					return Step{}, err
				}
				s.When = newFilter(when)
			}
			return s, nil
		}
		return Step{}, at(n, "a step must be a command")
	}
	if n.Kind != yaml.SequenceNode {
		s, err := one(n)
		return []Step{s}, err
	}
	var out []Step
	for _, c := range n.Content {
		s, err := one(c)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

func stringList(n *yaml.Node, key string) ([]string, error) {
	if n.Kind == yaml.ScalarNode && n.Tag != "!!null" {
		return []string{n.Value}, nil
	}
	if n.Kind != yaml.SequenceNode {
		return nil, at(n, key+" must be a value or a list")
	}
	var out []string
	for _, c := range n.Content {
		if c.Kind != yaml.ScalarNode {
			return nil, at(c, key+" must be a list of plain values")
		}
		out = append(out, c.Value)
	}
	return out, nil
}

// checkNeeds verifies that needs name real tasks and do not go in circles.
func (c *Config) checkNeeds(n *yaml.Node) error {
	const visiting, done = 1, 2
	state := map[string]int{}
	var visit func(t *Task, trail []string) error
	visit = func(t *Task, trail []string) error {
		trail = append(trail, t.Name)
		if state[t.Name] == visiting {
			return at(n, "tasks need each other in a circle: "+strings.Join(trail, " needs "))
		}
		if state[t.Name] == done {
			return nil
		}
		state[t.Name] = visiting
		for _, name := range t.Needs {
			dep := c.Task(name)
			if dep == nil {
				names := make([]string, 0, len(c.Tasks))
				for _, t := range c.Tasks {
					names = append(names, t.Name)
				}
				sort.Strings(names)
				return at(n, fmt.Sprintf("task %s needs %q, but there are only %s", t.Name, name, strings.Join(names, ", ")))
			}
			if dep.Manual && !t.Manual {
				return at(n, fmt.Sprintf("task %s needs %s, which only runs by hand", t.Name, name))
			}
			if err := visit(dep, trail); err != nil {
				return err
			}
		}
		state[t.Name] = done
		return nil
	}
	for _, t := range c.Tasks {
		if err := visit(t, nil); err != nil {
			return err
		}
	}
	return nil
}
