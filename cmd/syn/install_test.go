package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// release serves the installers and an archive for this machine, the way a release
// on GitHub does. The syn in it is this test program.
func release(t *testing.T) (url string) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	program, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{}
	for _, name := range []string{"install.sh", "install.fish", "install.ps1"} {
		if files[name], err = os.ReadFile("../../" + name); err != nil {
			t.Fatal(err)
		}
	}
	base := "synonym-" + runtime.GOOS + "-" + runtime.GOARCH
	var out bytes.Buffer
	name := base + ".tar.gz"
	if runtime.GOOS == "windows" {
		name = base + ".zip"
		w := zip.NewWriter(&out)
		f, _ := w.CreateHeader(&zip.FileHeader{Name: base + "/syn.exe", Method: zip.Store})
		f.Write(program)
		w.Close()
	} else {
		gz, _ := gzip.NewWriterLevel(&out, gzip.NoCompression)
		w := tar.NewWriter(gz)
		w.WriteHeader(&tar.Header{Name: base + "/syn", Mode: 0o755, Size: int64(len(program))})
		w.Write(program)
		w.Close()
		gz.Close()
	}
	files[name] = out.Bytes()
	files["SHA256SUMS"] = fmt.Appendf(nil, "%064d  synonym-other.tar.gz\n%x  %s\n", 0, sha256.Sum256(out.Bytes()), name)
	files["damaged/"+name] = out.Bytes()[:out.Len()/2]
	files["damaged/SHA256SUMS"] = files["SHA256SUMS"]

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream") // as on GitHub
		w.Write(data)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

// account is a user who has just got their computer.
type account struct {
	t    *testing.T
	home string
	env  []string
}

func newAccount(t *testing.T, env ...string) *account {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	a := &account{t: t, home: home}
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); name != "ZDOTDIR" && !strings.HasPrefix(name, "XDG_") {
			a.env = append(a.env, e)
		}
	}
	a.env = append(a.env, "HOME="+home, "SYN_TEST_MAIN=1")
	a.env = append(a.env, env...)
	return a
}

// run runs a command with some input and returns what it prints. It fails the test
// if the command does, unless it is expected to.
func (a *account) run(fails bool, input string, argv ...string) string {
	a.t.Helper()
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir, cmd.Env, cmd.Stdin = a.home, a.env, strings.NewReader(input)
	out, err := cmd.CombinedOutput()
	if (err != nil) != fails {
		a.t.Errorf("%s: %v\n%s", argv, err, out)
	}
	return string(out)
}

func (a *account) read(name string) string {
	data, _ := os.ReadFile(filepath.Join(a.home, name))
	return string(data)
}

// findShell returns where a shell is. It skips the test if there is none, except in
// CI, where nothing should be left out without anyone noticing.
func findShell(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("SYN_TEST_SHELLS") == "all" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	return path
}

func TestInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.ps1 has a test of its own")
	}
	if os.Getuid() == 0 {
		t.Skip("would install into /usr/local/bin")
	}
	url := release(t)
	script, err := os.ReadFile("../../install.sh")
	if err != nil {
		t.Fatal(err)
	}

	// What a new terminal window starts, and which file makes syn known there.
	windows := []struct {
		shell, option, file string
	}{
		{"bash", "-ic", ".bashrc"},
		{"zsh", "-ic", ".zshrc"},
		{"fish", "-c", ".config/fish/conf.d/synonym.fish"},
		{"sh", "-lc", ".profile"},
	}
	if runtime.GOOS == "darwin" {
		windows[0].option, windows[0].file = "-lc", ".bash_profile"
		windows[1].option = "-lic"
	}
	for _, w := range windows {
		t.Run(w.shell, func(t *testing.T) {
			t.Parallel()
			path := findShell(t, w.shell)
			a := newAccount(t, "SHELL="+path, "SYNONYM_DOWNLOAD_URL="+url)
			if w.shell != "fish" {
				os.WriteFile(filepath.Join(a.home, w.file), []byte("# mine, without a newline"), 0o644)
			}
			contains(t, a.run(false, string(script), "sh"), "Downloading", "Installed synonym dev as "+a.home+"/.local/bin/syn", "Added", w.file)
			contains(t, a.run(false, "", path, w.option, "syn version; command -v syn"), "synonym dev", a.home+"/.local/bin/syn")
			before := a.read(w.file)
			if w.shell != "fish" {
				contains(t, before, "# mine, without a newline\n")
			}
			// An update from the same window, which does not know the folder yet.
			if out := a.run(false, string(script), "sh"); strings.Contains(out, "Added") || a.read(w.file) != before {
				t.Errorf("the second time:\n%s\n%s:\n%s", out, w.file, a.read(w.file))
			}
			left, _ := filepath.Glob(a.home + "/.local/bin/.*")
			if len(left) > 0 {
				t.Errorf("left behind: %s", left)
			}
		})
	}

	t.Run("on the PATH", func(t *testing.T) {
		t.Parallel()
		a := newAccount(t, "SHELL=/bin/bash", "SYNONYM_DOWNLOAD_URL="+url)
		a.env = append(a.env, "SYNONYM_INSTALL_DIR=my tools", "PATH="+a.home+"/other:"+a.home+"/my tools:"+os.Getenv("PATH"))
		if out := a.run(false, string(script), "sh"); strings.Contains(out, "your PATH") {
			t.Errorf("there was nothing to say about the PATH:\n%s", out)
		}
		os.Mkdir(a.home+"/other", 0o755)
		os.WriteFile(a.home+"/other/syn", []byte("#!/bin/sh\n"), 0o755)
		contains(t, a.run(false, string(script), "sh"), "different program", a.home+"/other/syn")
		entries, _ := os.ReadDir(a.home)
		if len(entries) != 2 {
			t.Errorf("changed more than needed: %v", entries)
		}
	})

	t.Run("damaged", func(t *testing.T) {
		t.Parallel()
		a := newAccount(t, "SHELL=/bin/bash", "SYNONYM_DOWNLOAD_URL="+url+"/damaged")
		contains(t, a.run(true, string(script), "sh"), "Error: the download is damaged")
		a.env = append(a.env, "SYNONYM_DOWNLOAD_URL="+url+"/nowhere")
		contains(t, a.run(true, string(script), "sh"), "Error: cannot download "+url+"/nowhere/SHA256SUMS", "404")
		// The connection broke while the script itself was on its way.
		a.run(false, string(script[:strings.LastIndex(string(script), "\nmain\n")]), "sh")
		if entries, _ := filepath.Glob(a.home + "/.local/bin/*"); len(entries) > 0 {
			t.Errorf("installed anyway: %s", entries)
		}
	})

	t.Run("install.fish", func(t *testing.T) {
		t.Parallel()
		findShell(t, "fish")
		// Fish is not the default shell of this user.
		a := newAccount(t, "SHELL=/bin/zsh", "SYNONYM_DOWNLOAD_URL="+url)
		line := "curl -fsSL " + url + "/install.fish | source\n"
		out := a.run(false, "", "fish", "-c", line+"syn version; functions -q __synonym_install; or echo tidy")
		contains(t, out, "Installed synonym dev as "+a.home+"/.local/bin/syn", "Added", "conf.d/synonym.fish", "\nsynonym dev\n", "tidy")
		contains(t, a.run(false, "", "fish", "-c", "syn version; command -v syn"), "synonym dev", a.home+"/.local/bin/syn")
		if out := a.run(false, "", "fish", "-c", line); strings.Contains(out, "your PATH") {
			t.Errorf("the second time:\n%s", out)
		}
		if a.read(".zshrc") != "" {
			t.Error("changed the settings of another shell")
		}
		a.env = append(a.env, "SYNONYM_DOWNLOAD_URL="+url+"/nowhere", "SYNONYM_INSTALL_DIR="+a.home+"/elsewhere")
		out = a.run(false, "", "fish", "-c", strings.TrimSpace(line)+"; string match -q '*elsewhere*' $PATH; or echo untouched")
		contains(t, out, "404", "untouched")
	})
}

// TestReadme makes sure that the commands people copy are the ones in the scripts.
func TestReadme(t *testing.T) {
	for _, script := range []string{"install.sh", "install.fish", "install.ps1"} {
		text, err := os.ReadFile("../../" + script)
		if err != nil {
			t.Fatal(err)
		}
		command := ""
		for _, line := range strings.Split(string(text), "\n") {
			if command = strings.TrimPrefix(line, "#   "); command != line {
				break
			}
		}
		for _, name := range []string{"README.md", "README.zh-CN.md"} {
			readme, err := os.ReadFile("../../" + name)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(readme), "\n"+command+"\n") {
				t.Errorf("%s does not have %q", name, command)
			}
		}
	}
}
