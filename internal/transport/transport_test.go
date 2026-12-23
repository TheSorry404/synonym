package transport

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/TheSorry404/synonym/internal/replica"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]replica.Link{
		"example.com:blog":                   {Kind: "ssh", Target: "example.com", Name: "example.com", Path: "blog"},
		"me@example.com:~/blog":              {Kind: "ssh", Target: "me@example.com", Name: "example.com", Path: "~/blog"},
		"me@example.com:/srv/blog":           {Kind: "ssh", Target: "me@example.com", Name: "example.com", Path: "/srv/blog"},
		"me@[::1]:/srv":                      {Kind: "ssh", Target: "me@::1", Name: "::1", Path: "/srv"},
		"ssh://me@example.com:2222/srv/blog": {Kind: "ssh", Target: "ssh://me@example.com:2222", Name: "example.com", Path: "/srv/blog"},
		"ssh://example.com/~/blog":           {Kind: "ssh", Target: "ssh://example.com", Name: "example.com", Path: "~/blog"},
	} {
		got, err := Parse(in)
		if err != nil || !reflect.DeepEqual(*got, want) {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	for _, in := range []string{"example.com:", "ssh://example.com", "ssh:///x", "-oProxyCommand=evil:x", "me@:x"} {
		if got, err := Parse(in); err == nil {
			t.Errorf("%s was accepted: %+v", in, got)
		}
	}
	local := []string{"copy", "../copy", "/mnt/usb/a:b"}
	if runtime.GOOS == "windows" {
		local = append(local, `D:\copy`, "D:/copy")
	}
	for _, in := range local {
		abs, _ := filepath.Abs(in)
		if got, err := Parse(in); err != nil || got.Kind != "folder" || got.Path != abs {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
}

func TestVia(t *testing.T) {
	for in, name := range map[string]string{
		"docker exec -i box":                "box",
		"ssh -p 2222 me@example.com":        "me@example.com",
		"kubectl exec -i pod/web -c app --": "app",
		`wsl -d "Ubuntu 24.04" -e`:          "Ubuntu 24.04",
		"env":                               "env",
	} {
		got, err := Via(in, "/x")
		if err != nil || got.Name != name {
			t.Errorf("%s: %+v, %v", in, got, err)
		}
	}
	if args, _ := splitCommand(`a "b c" 'd "e' f\g ""`); !reflect.DeepEqual(args, []string{"a", "b c", `d "e`, `f\g`, ""}) {
		t.Errorf("split: %q", args)
	}
	for _, in := range []string{"", "  ", `x "y`} {
		if _, err := Via(in, "/x"); err == nil {
			t.Errorf("%q was accepted", in)
		}
	}
}

func TestPlatform(t *testing.T) {
	for in, want := range map[string]string{
		"synonym-needs Linux x86_64":  "linux/amd64",
		"synonym-needs Linux aarch64": "linux/arm64",
		"synonym-needs Linux armv7l":  "linux/arm",
		"synonym-needs Darwin arm64":  "darwin/arm64",
		"synonym-needs FreeBSD amd64": "freebsd/amd64",
		"synonym-needs Linux riscv64": "linux/riscv64",
		"synonym-needs Linux i686":    "linux/386",
	} {
		if a, b, err := platform(in); err != nil || a+"/"+b != want {
			t.Errorf("%s: %s/%s, %v", in, a, b, err)
		}
	}
	if _, _, err := platform("synonym-needs"); err == nil {
		t.Error("nonsense was accepted")
	}
	if _, err := program("plan9", "mips"); err == nil {
		t.Error("found a program for a system that has none")
	}
}

func TestTidy(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	for name, days := range map[string]int{
		"syn-000000000001":     0,  // in use by another machine
		"syn-000000000002":     30, // old
		"syn-000000000003":     30, // old, but what "syn" stands for
		"syn-000000000004":     30, // running right now
		"syn-000000000005.123": 30, // an upload that broke off
		"syn-000000000006.124": 0,  // an upload that is going on
		"syn-notes.txt":        30, // not ours
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		at := now.Add(-time.Duration(days) * 24 * time.Hour)
		os.Chtimes(path, at, at)
	}
	link := os.Symlink("syn-000000000003", filepath.Join(dir, "syn")) == nil
	tidy(filepath.Join(dir, "syn-000000000004"), now)
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		left = append(left, e.Name())
	}
	want := []string{"syn-000000000001", "syn-000000000004", "syn-000000000006.124", "syn-notes.txt"}
	if link {
		want = []string{"syn", "syn-000000000001", "syn-000000000003", "syn-000000000004", "syn-000000000006.124", "syn-notes.txt"}
	}
	if !reflect.DeepEqual(left, want) {
		t.Errorf("left %v\nwant %v", left, want)
	}
	if st, err := os.Stat(filepath.Join(dir, "syn-000000000004")); err != nil || now.Sub(st.ModTime()) > time.Minute {
		t.Error("the running program was not marked as used")
	}
	// A program that was installed by hand is none of our business.
	tidy(filepath.Join(dir, "syn"), now.Add(30*24*time.Hour))
	if entries, _ := os.ReadDir(dir); len(entries) != len(want) {
		t.Error("cleaned up although this is not an installed copy")
	}
}

// TestScripts checks the shell commands with every shell around.
func TestScripts(t *testing.T) {
	for _, sh := range []string{"sh", "bash", "dash", "zsh", "ksh"} {
		path, err := exec.LookPath(sh)
		if err != nil {
			continue
		}
		cmd := exec.Command(path, "-n")
		cmd.Stdin = strings.NewReader(fmt.Sprintf(probe, "abc") + fmt.Sprintf(install, "abc", 5))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("%s: %v %s", sh, err, out)
		}
	}
	if strings.Count(probe, "\n") != 1 || strings.Count(install, "\n") != 1 {
		t.Error("each script must be one line, or the shell reads ahead into the program")
	}
}
