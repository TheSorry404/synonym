package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/TheSorry404/synonym/internal/engine"
	"github.com/TheSorry404/synonym/internal/ignore"
	"github.com/TheSorry404/synonym/internal/replica"
)

const helpIgnore = `
Adds patterns to .synignore, which works like .gitignore:

  syn ignore uploads/       a folder
  syn ignore "*.log"        all files that end like this
  syn ignore config.json    one file

Ignored files stay as they are on both sides, and nothing about them is synced
anymore. Your .gitignore counts as well, and so do some rules everyone wants:
node_modules, .venv, __pycache__ and the like are ignored, and files that look
like secrets or databases are left alone.`

func (a *app) ignore(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageError("say what to leave alone, for example: syn ignore uploads/")
	}
	root, inside := a.dir, false
	if r, err := replica.Find(a.dir); err == nil {
		root, inside = r.Root, true
	}
	var lines []string
	for _, arg := range rest {
		// Something that exists is meant exactly, from the top of the folder.
		if st, err := os.Lstat(filepath.Join(a.dir, arg)); err == nil && inside && !strings.HasPrefix(arg, "/") {
			r, _ := replica.Find(a.dir)
			p, err := a.inFolder(r, arg)
			if err != nil {
				return err
			}
			if p == "." {
				return fmt.Errorf("that would ignore everything")
			}
			line := "/" + escape(p)
			if st.IsDir() {
				line += "/"
			}
			lines = append(lines, line)
			continue
		}
		lines = append(lines, arg)
	}
	added, err := addRules(root, lines)
	if err != nil {
		return err
	}
	if len(added) == 0 {
		a.say("That is already in .synignore.")
		return nil
	}
	a.say("Added %s to .synignore.", strings.Join(added, ", "))
	return nil
}

// escape protects characters that mean something in a pattern.
func escape(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

const helpInclude = `
Some files are left alone unless you ask for them: files that look secret, like
.env, databases, files over 50 MB, and whatever .gitignore excludes. This adds a
rule to .synignore that makes one of them sync:

  syn include data/seed.db

Think twice before you include a database that a running program writes to. It is
copied like any other file, and a copy made in the middle of a write is broken.`

func (a *app) include(args []string) error {
	rest, err := a.options(args, nil)
	if err != nil {
		return err
	}
	if len(rest) == 0 {
		return usageError("say which file to sync, for example: syn include .env")
	}
	r, err := a.folder()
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
	rules := engine.Ignored(r)
	var lines []string
	for _, arg := range rest {
		p, err := a.inFolder(r, arg)
		if err != nil {
			return err
		}
		if _, synced := r.Files[p]; synced {
			a.say("%s is already synced.", name(p))
			continue
		}
		lines = append(lines, rules.IncludeLines(p)...)
	}
	if len(lines) == 0 {
		return nil
	}
	added, err := addRules(r.Root, lines)
	if err != nil {
		return err
	}
	a.say("Added to .synignore: %s", strings.Join(added, "  "))
	return nil
}

// addRules appends lines to .synignore. The last matching line in the file wins,
// so a line only counts as already there if no exception follows it.
func addRules(root string, lines []string) (added []string, err error) {
	path := filepath.Join(root, ignore.SynFile)
	data, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	have := map[string]bool{}
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); strings.HasPrefix(l, "!") {
			have = map[string]bool{}
		}
		have[l] = true
	}
	text := string(data)
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	for _, l := range lines {
		if !have[l] {
			have[l] = true
			text += l + "\n"
			added = append(added, l)
		}
	}
	if len(added) == 0 {
		return nil, nil
	}
	return added, os.WriteFile(path, []byte(text), 0o644)
}
