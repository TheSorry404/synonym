//go:build unix

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// shell builds the process for a command line. It leads a process group of its
// own, so everything it starts can be stopped together.
func shell(command string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", "-e", "-c", command)
	if bash, err := exec.LookPath("bash"); err == nil {
		cmd = exec.Command(bash, "-e", "-o", "pipefail", "-c", command)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// terminate asks a process group to stop, and later makes it.
func terminate(cmd *exec.Cmd, force bool) {
	sig := syscall.SIGTERM
	if force {
		sig = syscall.SIGKILL
	}
	syscall.Kill(-cmd.Process.Pid, sig)
}

// Detach lets a process outlive this one and its terminal.
func Detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

// loginEnv returns the environment of an interactive login. Tools installed with
// nvm, pyenv or rustup are only on the PATH there, and people expect a command
// that works in their terminal to work here too. If that fails, it returns this
// process's own environment and the reason.
func loginEnv(patience time.Duration) ([]string, error) {
	fallback := os.Environ()
	self, err := os.Executable()
	if err != nil {
		return fallback, err
	}
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/sh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, "-ilc", "exec '"+self+"' print-env")
	Detach(cmd)
	// The shell may have started programs of its own. They have to go as well.
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	out, _ := cmd.Output()
	if _, out, ok := bytes.Cut(out, []byte(envMark)); ok {
		var env []string
		if out, _, ok = bytes.Cut(out, []byte(envMark)); ok && json.Unmarshal(out, &env) == nil {
			return env, nil
		}
	}
	name := filepath.Base(sh)
	if ctx.Err() != nil {
		return fallback, fmt.Errorf("%s took longer than %s to start", name, patience)
	}
	return fallback, fmt.Errorf("%s ended early", name)
}
