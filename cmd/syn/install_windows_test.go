package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows/registry"
)

func TestInstallWindows(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("changes the PATH of the user who runs it")
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, "Environment", registry.ALL_ACCESS)
	if err != nil {
		t.Fatal(err)
	}
	defer key.Close()
	if old, _, err := key.GetStringValue("Path"); err == nil {
		defer key.SetExpandStringValue("Path", old)
	} else {
		defer key.DeleteValue("Path")
	}
	url := release(t)
	line := "irm " + url + "/install.ps1 | iex"

	for _, shell := range []string{"powershell", "pwsh"} { // 5.1, which comes with Windows, and 7
		t.Run(shell, func(t *testing.T) {
			findShell(t, shell)
			run := func(fails bool, env []string, script string) string {
				t.Helper()
				cmd := exec.Command(shell, "-NoProfile", "-Command", script)
				cmd.Env = append(append(os.Environ(), "SYN_TEST_MAIN=1", "SYNONYM_DOWNLOAD_URL="+url), env...)
				out, err := cmd.CombinedOutput()
				if (err != nil) != fails {
					t.Errorf("%s: %v\n%s", script, err, out)
				}
				return string(out)
			}
			path := func() string {
				t.Helper()
				text, kind, err := key.GetStringValue("Path")
				if err != nil || kind != registry.EXPAND_SZ {
					t.Errorf("the PATH is damaged: kind %d, %v", kind, err)
				}
				return text
			}

			// A user without a PATH of their own.
			key.DeleteValue("Path")
			local := t.TempDir()
			dir := filepath.Join(local, `Programs\synonym`)
			env := []string{"LOCALAPPDATA=" + local}
			contains(t, run(false, env, line+"; syn version; (Get-Command syn).Source; $ErrorActionPreference"),
				"Installed synonym dev as "+dir+`\syn.exe`, "Added "+dir, "\nsynonym dev", "\n"+dir+`\syn.exe`, "Continue")
			if got := path(); got != dir {
				t.Errorf("the PATH is %q", got)
			}

			// One with a PATH that has to survive, and an update while syn is running.
			const mine = `%USERPROFILE%\bin;C:\Some Tools;`
			key.SetExpandStringValue("Path", mine)
			serve := exec.Command(dir+`\syn.exe`, "serve", "--port", freePort(t))
			serve.Env = append(os.Environ(), "SYN_TEST_MAIN=1", "SYNONYM_HOME="+t.TempDir())
			if err := serve.Start(); err != nil {
				t.Fatal(err)
			}
			contains(t, run(false, env, line), "Installed", "Added")
			if got := path(); got != mine+dir {
				t.Errorf("the PATH is %q", got)
			}
			serve.Process.Kill()
			serve.Wait()
			if out := run(false, env, line); strings.Contains(out, "your PATH") || path() != mine+dir {
				t.Errorf("the second time: %s\n%s", path(), out)
			}
			if left, _ := filepath.Glob(dir + `\*`); len(left) != 1 {
				t.Errorf("left behind: %s", left)
			}
			if _, _, err := key.GetStringValue("SYNONYM_INSTALLER"); err != registry.ErrNotExist {
				t.Errorf("left a variable behind: %v", err)
			}

			// Another syn comes first.
			other := t.TempDir()
			os.WriteFile(other+`\syn.cmd`, nil, 0o644)
			contains(t, run(false, append(env, "PATH="+other+";"+os.Getenv("PATH")), line), "different program", other+`\syn.cmd`)

			env[0] = "LOCALAPPDATA=" + t.TempDir()
			contains(t, run(true, append(env, "SYNONYM_DOWNLOAD_URL="+url+"/damaged"), "irm "+url+"/install.ps1 | iex"), "The download is damaged")
			contains(t, run(true, append(env, "SYNONYM_DOWNLOAD_URL="+url+"/nowhere"), "irm "+url+"/install.ps1 | iex"), "404")
			if got := path(); got != mine+dir {
				t.Errorf("a failed installation changed the PATH: %q", got)
			}
		})
	}
}
