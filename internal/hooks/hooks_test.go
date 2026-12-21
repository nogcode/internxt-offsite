package hooks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func script(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil { // t.TempDir is 0777 minus the umask, and Trusted walks up to it
		t.Fatal(err)
	}
	p := filepath.Join(dir, "hook.sh")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil { // bypass umask
		t.Fatal(err)
	}
	return p
}

func TestRunGivesOnlyItsOwnEnvironment(t *testing.T) {
	t.Setenv("SECRET", "leak")
	p := script(t, `echo "$SET_NAME $PATH ${SECRET:-unset}"`, 0o700)
	out, err := Run(context.Background(), filepath.Dir(p), p, 10*time.Second, "SET_NAME=photos")
	if want := "photos " + MinimalPath + " unset"; err != nil || out != want {
		t.Errorf("out = %q %v, want %q", out, err, want)
	}
}

func TestRunReturnsTheExitCodeAndTheLastLines(t *testing.T) {
	p := script(t, "seq 1 100; echo boom >&2; exit 3", 0o700)
	out, err := Run(context.Background(), filepath.Dir(p), p, 10*time.Second)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Errorf("err = %v, want exit code 3", err)
	}
	if lines := strings.Split(out, "\n"); len(lines) != tailLines || lines[tailLines-1] != "boom" {
		t.Errorf("out = %q, want the last %d lines", out, tailLines)
	}
}

func TestRunRefusesAnUntrustedScript(t *testing.T) {
	p := script(t, `touch "$MARK"`, 0o770)
	mark := filepath.Join(t.TempDir(), "ran")
	if _, err := Run(context.Background(), filepath.Dir(p), p, 10*time.Second, "MARK="+mark); err == nil {
		t.Error("a group-writable script was accepted")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("a group-writable script ran")
	}
}

func TestTrusted(t *testing.T) {
	root := t.TempDir()
	for dir, mode := range map[string]os.FileMode{".": 0o755, "ok": 0o755, "loose": 0o777} {
		if err := errors.Join(os.MkdirAll(filepath.Join(root, dir), 0o700), os.Chmod(filepath.Join(root, dir), mode)); err != nil { // bypass umask
			t.Fatal(err)
		}
	}
	for _, f := range []string{"ok/hook.sh", "loose/hook.sh"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{
		"ok/link.sh": "hook.sh", "loose/link.sh": "../ok/hook.sh", "ok/out.sh": "/bin/sh", "linked": "/bin", // trusted themselves, but not below root
	} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	me := os.Geteuid()
	tests := []struct {
		name, path string
		euid       int
		trusted    bool
	}{
		{"own file", "ok/hook.sh", me, true},
		{"symlink in a trusted dir", "ok/link.sh", me, true},
		{"file in a loose dir", "loose/hook.sh", me, false},
		{"symlink in a loose dir", "loose/link.sh", me, false},
		{"symlink out of root", "ok/out.sh", me, false},
		{"dir linked out of root", "linked/sh", me, false},
		{"missing", "ok/gone.sh", me, false},
		{"file of another user", "ok/hook.sh", me + 1, me == 0}, // root's files are trusted by all
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := Trusted(root, filepath.Join(root, tt.path), tt.euid); (err == nil) != tt.trusted {
				t.Errorf("Trusted = %v, want trusted %v", err, tt.trusted)
			}
		})
	}
}

func TestRunStopsAtTheTimeout(t *testing.T) {
	p := script(t, "exec sleep 60", 0o700)
	if _, err := Run(context.Background(), filepath.Dir(p), p, 10*time.Millisecond); err == nil {
		t.Error("a hook over its timeout did not fail")
	}
}

func TestCancelKillsTheWholeProcessGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	p := script(t, "sleep 60 &\necho $! >"+pidFile+".new\nmv "+pidFile+".new "+pidFile+"\nwait\n", 0o700)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := Run(ctx, filepath.Dir(p), p, time.Minute); done <- err }()
	var pid int
	waitFor(t, func() bool {
		data, err := os.ReadFile(pidFile)
		if err == nil {
			pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
		}
		return err == nil
	})
	cancel()
	if err := <-done; err == nil {
		t.Error("a cancelled hook did not fail")
	}
	waitFor(t, func() bool { return !alive(pid) })
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
	}
}

// alive reports whether pid runs and is not a zombie awaiting its reaper.
func alive(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	_, after, _ := strings.Cut(string(data), ") ")
	return !strings.HasPrefix(after, "Z")
}
