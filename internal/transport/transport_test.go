package transport

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"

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
