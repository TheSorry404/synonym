//go:build unix

package tasks

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestLoginEnv tries login shells with all kinds of start files.
func TestLoginEnv(t *testing.T) {
	shell := func(script string) {
		path := filepath.Join(t.TempDir(), "fakesh")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SHELL", path)
	}
	t.Setenv("FROM_HERE", "yes")

	shell(`echo "Welcome!"; export TOOLS=/opt/tools; eval "$2"`)
	env, err := loginEnv(10 * time.Second)
	if err != nil || !slices.Contains(env, "TOOLS=/opt/tools") || !slices.Contains(env, "FROM_HERE=yes") {
		t.Errorf("%v, %v", env, err)
	}

	// It starts something that keeps running and holds on to the output.
	shell(`export TOOLS=/opt/tools; sleep 30 & eval "$2"`)
	start := time.Now()
	if env, err := loginEnv(10 * time.Second); err != nil || !slices.Contains(env, "TOOLS=/opt/tools") || time.Since(start) > 5*time.Second {
		t.Errorf("with a background program: %v after %s", err, time.Since(start))
	}

	shell(`sleep 30`)
	start = time.Now()
	env, err = loginEnv(300 * time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "fakesh took longer than 300ms") || !slices.Contains(env, "FROM_HERE=yes") {
		t.Errorf("a shell that hangs: %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Errorf("gave up after %s only", time.Since(start))
	}

	shell(`exit 3`)
	if env, err := loginEnv(time.Second); err == nil || !strings.Contains(err.Error(), "ended early") || !slices.Contains(env, "FROM_HERE=yes") {
		t.Errorf("a shell that fails: %v", err)
	}
}
