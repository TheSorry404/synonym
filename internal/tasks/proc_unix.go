//go:build unix

package tasks

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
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
// that works in their terminal to work here too.
func loginEnv() []string {
	fallback := os.Environ()
	self, err := os.Executable()
	if err != nil {
		return fallback
	}
	sh := os.Getenv("SHELL")
	if sh == "" {
		sh = "/bin/sh"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, sh, "-ilc", "exec '"+self+"' print-env")
	Detach(cmd)
	cmd.WaitDelay = time.Second
	out, _ := cmd.Output()
	_, out, ok := bytes.Cut(out, []byte(envMark))
	if !ok {
		return fallback
	}
	var env []string
	if out, _, ok = bytes.Cut(out, []byte(envMark)); !ok || json.Unmarshal(out, &env) != nil {
		return fallback
	}
	return env
}
