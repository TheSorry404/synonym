package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/TheSorry404/synonym/internal/disk"
	"github.com/TheSorry404/synonym/internal/replica"
)

// A service is a command that keeps running. A small supervisor process, this
// same program, starts it, writes down its output, and restarts it if it
// crashes. The supervisor holds a lock for as long as it lives, so whether a
// service is up never depends on a process id that could have been reused.
//
// Files in a task's folder:
//
//	service.json  what to run
//	state.json    what is going on
//	alive         locked by the supervisor
//	stop          created to ask the supervisor to stop
//	log, log.1    output of the service
//	steps.log     output of the task's steps in the last run

type spec struct {
	Command string   `json:"command"`
	Dir     string   `json:"dir"`
	Env     []string `json:"env"`
}

// ServiceState is what the supervisor writes down.
type ServiceState struct {
	Status   string    `json:"status"` // running, restarting, stopped or exited
	Since    time.Time `json:"since"`
	Pid      int       `json:"pid,omitempty"`
	Restarts int       `json:"restarts,omitempty"`
	Exit     string    `json:"exit,omitempty"` // how it ended last time
}

const (
	stopGrace = 10 * time.Second // between asking a service to stop and forcing it
	poll      = 100 * time.Millisecond
	maxLog    = 5 << 20
)

const envMark = "--synonym-env--"

// PrintEnv writes this process's environment in the form loginEnv reads. It is
// what the hidden print-env command does.
func PrintEnv(w io.Writer) {
	data, _ := json.Marshal(os.Environ())
	fmt.Fprintf(w, "%s%s%s\n", envMark, data, envMark)
}

func readState(dir string) (s ServiceState) {
	if data, err := os.ReadFile(filepath.Join(dir, "state.json")); err == nil {
		json.Unmarshal(data, &s)
	}
	return s
}

func writeState(dir string, s ServiceState) {
	data, _ := json.Marshal(s)
	disk.WriteFile(filepath.Join(dir, "state.json"), data, 0o600)
}

// alive reports whether a supervisor is running for the task folder.
func alive(dir string) bool {
	l, err := replica.TryLock(filepath.Join(dir, "alive"))
	l.Unlock()
	return l == nil && err == nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// Supervise runs the service described in dir until asked to stop. It is the
// whole life of the supervisor process.
func Supervise(dir string) error {
	// Someone checking on us may hold the lock for an instant.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lock, err := replica.WaitLock(ctx, filepath.Join(dir, "alive"))
	if err != nil {
		return fmt.Errorf("already running: %w", err)
	}
	defer lock.Unlock()
	data, err := os.ReadFile(filepath.Join(dir, "service.json"))
	if err != nil {
		return err
	}
	var sp spec
	if err := json.Unmarshal(data, &sp); err != nil {
		return err
	}
	log := &rotatingLog{path: filepath.Join(dir, "log")}
	defer log.Close()
	stop := filepath.Join(dir, "stop")
	st := ServiceState{}
	wait := time.Second
	for {
		started := time.Now()
		cmd := shell(sp.Command)
		cmd.Dir, cmd.Env = sp.Dir, sp.Env
		cmd.Stdout, cmd.Stderr = log, log
		cmd.WaitDelay = 2 * time.Second
		if err := cmd.Start(); err != nil {
			writeState(dir, ServiceState{Status: "exited", Since: started, Exit: err.Error()})
			return err
		}
		st.Status, st.Since, st.Pid = "running", started, cmd.Process.Pid
		writeState(dir, st)
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		var result error
		for running := true; running; {
			select {
			case result = <-ended:
				running = false
			case <-time.After(poll):
				if !exists(stop) {
					continue
				}
				terminate(cmd, false)
				select {
				case <-ended:
				case <-time.After(stopGrace):
					terminate(cmd, true)
					<-ended
				}
				writeState(dir, ServiceState{Status: "stopped", Since: time.Now()})
				return nil
			}
		}
		// The command is gone; anything it left behind goes too, so that a
		// port it held is free for the next start.
		terminate(cmd, true)
		st.Pid, st.Since, st.Exit = 0, time.Now(), describeExit(result)
		if result == nil {
			st.Status = "exited"
			writeState(dir, st)
			return nil
		}
		if time.Since(started) > time.Minute {
			wait = time.Second
		}
		st.Status = "restarting"
		writeState(dir, st)
		fmt.Fprintf(log, "[synonym] %s; starting again in %s\n", st.Exit, wait)
		for until := time.Now().Add(wait); time.Now().Before(until); time.Sleep(poll) {
			if exists(stop) {
				writeState(dir, ServiceState{Status: "stopped", Since: time.Now()})
				return nil
			}
		}
		wait = min(2*wait, time.Minute)
		st.Restarts++
	}
}

func describeExit(err error) string {
	if err == nil {
		return "finished"
	}
	return strings.Replace(err.Error(), "exit status", "exited with code", 1)
}

// rotatingLog keeps the newest output, between 5 and 10 MB of it.
type rotatingLog struct {
	path string
	mu   sync.Mutex
	f    *os.File
	size int64
}

func (l *rotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return len(p), nil // losing output beats stopping the service
		}
		l.f = f
		if st, err := f.Stat(); err == nil {
			l.size = st.Size()
		}
	}
	n, _ := l.f.Write(p)
	if l.size += int64(n); l.size > maxLog {
		l.f.Close()
		l.f, l.size = nil, 0
		os.Rename(l.path, l.path+".1")
	}
	return len(p), nil
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	return l.f.Close()
}

// stopService asks the supervisor in dir to stop and waits until it has.
func stopService(ctx context.Context, dir string) error {
	if !alive(dir) {
		return nil
	}
	stop := filepath.Join(dir, "stop")
	if err := os.WriteFile(stop, nil, 0o600); err != nil {
		return err
	}
	defer os.Remove(stop)
	ctx, cancel := context.WithTimeout(ctx, stopGrace+10*time.Second)
	defer cancel()
	lock, err := replica.WaitLock(ctx, filepath.Join(dir, "alive"))
	lock.Unlock()
	if err != nil {
		return errors.New("the running service did not stop")
	}
	return nil
}

// launch starts a supervisor for the service described in dir.
func launch(dir string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	os.Remove(filepath.Join(dir, "stop"))
	writeState(dir, ServiceState{Status: "starting", Since: time.Now()})
	cmd := exec.Command(self, "supervise", dir)
	Detach(cmd)
	cmd.Dir = dir
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// startService replaces the running service, if any, and waits until the new one
// is ready.
func startService(ctx context.Context, dir string, sp spec, check string, checkFor time.Duration) error {
	if err := stopService(ctx, dir); err != nil {
		return err
	}
	data, err := json.Marshal(sp)
	if err != nil {
		return err
	}
	if err := disk.WriteFile(filepath.Join(dir, "service.json"), data, 0o600); err != nil {
		return err
	}
	log := &rotatingLog{path: filepath.Join(dir, "log")}
	fmt.Fprintf(log, "[synonym] %s: %s\n", time.Now().Format("2006-01-02 15:04:05"), sp.Command)
	log.Close()
	if err := launch(dir); err != nil {
		return err
	}
	err = waitReady(ctx, dir, sp, check, checkFor)
	if err != nil {
		stopService(context.WithoutCancel(ctx), dir)
		if st := readState(dir); st.Status == "stopped" {
			st.Status, st.Exit = "failed", err.Error()
			writeState(dir, st)
		}
	}
	return err
}

// settle is how long a service without a check has to stay up to count as ready.
const settle = 2 * time.Second

func waitReady(ctx context.Context, dir string, sp spec, check string, checkFor time.Duration) error {
	start := time.Now()
	var last error
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
		switch st := readState(dir); {
		case st.Status == "starting" && time.Since(start) > 10*time.Second:
			return errors.New("the service could not be started")
		case st.Status == "restarting", st.Status == "exited", st.Restarts > 0:
			return errors.New("the service ended right after it started: " + st.Exit)
		case st.Status != "running":
			continue
		}
		if check == "" {
			if time.Since(start) > settle {
				return nil
			}
			continue
		}
		if last = probe(ctx, sp, check); last == nil {
			return nil
		}
		if time.Since(start) > checkFor {
			return fmt.Errorf("not ready after %s: check %s: %v", checkFor, check, last)
		}
	}
}

var portOnly = regexp.MustCompile(`^:?(\d+)$`)

// probe tests once whether a service is ready. The check is a URL, a port, or a
// command.
func probe(ctx context.Context, sp spec, check string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if strings.HasPrefix(check, "http://") || strings.HasPrefix(check, "https://") {
		req, err := http.NewRequestWithContext(ctx, "GET", check, nil)
		if err != nil {
			return err
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		res.Body.Close()
		if res.StatusCode >= 400 {
			return errors.New(res.Status)
		}
		return nil
	}
	if m := portOnly.FindStringSubmatch(check); m != nil {
		conn, err := new(net.Dialer).DialContext(ctx, "tcp", net.JoinHostPort("localhost", m[1]))
		if err != nil {
			return err
		}
		return conn.Close()
	}
	_, err := runCommand(ctx, check, sp.Dir, sp.Env, io.Discard)
	return err
}

// runCommand runs a command to its end, or stops it when ctx is done.
func runCommand(ctx context.Context, command, dir string, env []string, out io.Writer) (*exec.Cmd, error) {
	cmd := shell(command)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdout, cmd.Stderr = out, out
	cmd.WaitDelay = 2 * time.Second
	if err := cmd.Start(); err != nil {
		return cmd, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if errors.Is(err, exec.ErrWaitDelay) {
			err = nil // it finished; something it left in the background has our pipe
		}
		return cmd, err
	case <-ctx.Done():
	}
	terminate(cmd, false)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		terminate(cmd, true)
		<-done
	}
	return cmd, ctx.Err()
}
