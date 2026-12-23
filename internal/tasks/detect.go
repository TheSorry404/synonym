package tasks

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Suggestion is a starting point for a project's syn.yml.
type Suggestion struct {
	Found  string   // what the project looks like
	Text   string   // content for syn.yml, empty if there is nothing to run
	Ignore []string // build output that should stay on the machine that made it
}

// Suggest looks at a project and proposes how to build and start it.
func Suggest(root string) Suggestion {
	has := func(name string) bool { return exists(filepath.Join(root, name)) }
	read := func(name string) string {
		data, _ := os.ReadFile(filepath.Join(root, name))
		return string(data)
	}
	first := func(names ...string) string {
		for _, n := range names {
			if has(n) {
				return n
			}
		}
		return ""
	}
	app := strings.Trim(regexp.MustCompile(`[^a-z0-9_-]+`).ReplaceAllString(strings.ToLower(filepath.Base(root)), "-"), "-")
	if app == "" {
		app = "app"
	}

	if f := first("compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"); f != "" {
		return Suggestion{Found: f, Text: "run: docker compose up -d --build\n"}
	}
	if has("package.json") {
		return suggestNode(read("package.json"), first)
	}
	if has("go.mod") {
		pkg := "."
		if mains, _ := filepath.Glob(filepath.Join(root, "cmd", "*", "main.go")); !has("main.go") && len(mains) == 1 {
			pkg = "./cmd/" + filepath.Base(filepath.Dir(mains[0]))
		}
		return Suggestion{Found: "go.mod",
			Text:   fmt.Sprintf("run: go build -o bin/%s %s\nstart: ./bin/%s\n", app, pkg, app),
			Ignore: []string{"/bin/"}}
	}
	if has("Cargo.toml") {
		name := app
		if m := regexp.MustCompile(`(?m)^name\s*=\s*"([^"]+)"`).FindStringSubmatch(read("Cargo.toml")); m != nil {
			name = m[1]
		}
		return Suggestion{Found: "Cargo.toml", Text: fmt.Sprintf("run: cargo build --release\nstart: ./target/release/%s\n", name), Ignore: []string{"/target/"}}
	}
	if py := first("app.py", "main.py", "server.py", "manage.py", "requirements.txt", "pyproject.toml"); py != "" {
		return suggestPython(py, first)
	}
	if f := first("Makefile", "makefile"); f != "" {
		return Suggestion{Found: f, Text: "run: make\n"}
	}
	if has("CMakeLists.txt") {
		return Suggestion{Found: "CMakeLists.txt", Text: "run:\n  - cmake -S . -B build\n  - cmake --build build\n", Ignore: []string{"/build/"}}
	}
	for _, lang := range []struct{ glob, compiler string }{{"*.c", "cc"}, {"*.cpp", "c++"}, {"*.cc", "c++"}} {
		if files, _ := filepath.Glob(filepath.Join(root, lang.glob)); len(files) > 0 {
			return Suggestion{Found: lang.glob, Text: fmt.Sprintf("run: %s -O2 -Wall -o bin-%s %s\n", lang.compiler, app, lang.glob), Ignore: []string{"/bin-" + app}}
		}
	}
	if has("index.html") {
		return Suggestion{Found: "index.html"}
	}
	return Suggestion{}
}

func suggestNode(pkg string, first func(...string) string) Suggestion {
	var p struct {
		Scripts         map[string]string `json:"scripts"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	json.Unmarshal([]byte(pkg), &p)
	tool, install, lock := "npm", "npm install", "package.json"
	switch f := first("pnpm-lock.yaml", "yarn.lock", "bun.lock", "bun.lockb", "package-lock.json"); f {
	case "pnpm-lock.yaml":
		tool, install, lock = "pnpm", "pnpm install --frozen-lockfile", f
	case "yarn.lock":
		tool, install, lock = "yarn", "yarn install --frozen-lockfile", f
	case "bun.lock", "bun.lockb":
		tool, install, lock = "bun", "bun install --frozen-lockfile", f
	case "package-lock.json":
		install, lock = "npm ci", f
	}
	var b strings.Builder
	steps := ""
	if len(p.Dependencies)+len(p.DevDependencies) > 0 {
		steps += fmt.Sprintf("  - run: %s\n    when: %s   # only when this file changed\n", install, lock)
	}
	if p.Scripts["build"] != "" {
		steps += "  - " + tool + " run build\n"
	}
	if steps != "" {
		b.WriteString("run:\n" + steps)
	}
	switch {
	case p.Scripts["start"] != "" && tool == "bun":
		b.WriteString("start: bun run start\n")
	case p.Scripts["start"] != "":
		b.WriteString("start: " + tool + " start\n")
	default:
		if f := first("server.js", "index.js", "app.js"); f != "" {
			b.WriteString("start: node " + f + "\n")
		}
	}
	return Suggestion{Found: "package.json", Text: b.String()}
}

func suggestPython(entry string, first func(...string) string) Suggestion {
	var b strings.Builder
	python := "python3"
	if first("requirements.txt") != "" {
		python = ".venv/bin/python"
		b.WriteString("run:\n  - run: python3 -m venv .venv && .venv/bin/pip install -r requirements.txt\n    when: requirements.txt   # only when this file changed\n")
	}
	switch entry {
	case "manage.py":
		b.WriteString("start: " + python + " manage.py runserver 0.0.0.0:8000\n")
	case "app.py", "main.py", "server.py":
		b.WriteString("start: " + python + " -u " + entry + "\n")
	}
	return Suggestion{Found: entry, Text: b.String()}
}
