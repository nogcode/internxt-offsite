package hooks

import (
	"context"
	"fmt"
	"os"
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

func TestRun(t *testing.T) {
	tests := []struct {
		name, body string
		mode       os.FileMode
		wantOut    string
		wantErr    string // "" means success
	}{
		{"env", `echo "$SET_NAME $PATH"; echo "${SECRET:-unset}"`, 0o700, "photos " + MinimalPath + "\nunset", ""},
		{"exit code", "echo boom >&2; exit 3", 0o700, "boom", "exit status 3"},
		{"tail", "seq 1 100", 0o700, seqLines(81, 100), ""},
		{"group writable", "true", 0o770, "", "writable by group or others"},
		{"missing", "", 0, "", "no such file"},
	}
	t.Setenv("SECRET", "leak")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "missing")
			if tt.mode != 0 {
				p = script(t, tt.body, tt.mode)
			}
			out, err := Run(context.Background(), filepath.Dir(p), p, 10*time.Second, "SET_NAME=photos")
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if out != tt.wantOut {
				t.Errorf("out = %q, want %q", out, tt.wantOut)
			}
		})
	}
}

func TestTrusted(t *testing.T) {
	ok := script(t, "true", 0o700)
	loose := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(loose, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(loose, 0o777); err != nil { // bypass umask
		t.Fatal(err)
	}
	inLoose := filepath.Join(loose, "hook.sh")
	if err := os.WriteFile(inLoose, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(filepath.Dir(ok), "link.sh")
	if err := os.Symlink(ok, link); err != nil {
		t.Fatal(err)
	}
	looseLink := filepath.Join(loose, "link.sh")
	if err := os.Symlink(ok, looseLink); err != nil {
		t.Fatal(err)
	}
	// base/hooks/out.sh and base/linked/ point into ok's own temp dir, outside base
	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil { // bypass umask
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(base, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	outLink := filepath.Join(base, "hooks", "out.sh")
	if err := os.Symlink(ok, outLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(ok), filepath.Join(base, "linked")); err != nil {
		t.Fatal(err)
	}
	me := os.Geteuid()
	tests := []struct {
		name, path string
		euid       int
		want       string // "" means trusted
	}{
		{"own file", ok, me, ""},
		{"symlink in a trusted dir", link, me, ""},
		{"file in a loose dir", inLoose, me, "loose is writable by group or others"},
		{"symlink in a loose dir", looseLink, me, "loose is writable by group or others"},
		{"symlink out of base_dir", outLink, me, "is not below"},
		{"dir linked out of base_dir", filepath.Join(base, "linked", "hook.sh"), me, "is not below"},
	}
	if me != 0 {
		tests = append(tests, struct {
			name, path string
			euid       int
			want       string
		}{"not owned by root when running as root", ok, 0, "owned by uid"})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := Trusted(filepath.Dir(filepath.Dir(tt.path)), tt.path, tt.euid)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("trusted = %v, want %q", err, tt.want)
			}
		})
	}
}

func seqLines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "%d\n", i)
	}
	return strings.TrimSpace(b.String())
}

func TestRunTimeoutKillsGroup(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "pid")
	p := script(t, "sleep 60 &\necho $! >"+pidFile+"\nwait\n", 0o700)
	start := time.Now()
	_, err := Run(context.Background(), filepath.Dir(p), p, 300*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "timed out after 300ms") {
		t.Fatalf("err = %v, want timeout", err)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("took %v", d)
	}
	data, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(data)))
	for deadline := time.Now().Add(3 * time.Second); alive(pid); {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still running", pid)
		}
		time.Sleep(20 * time.Millisecond)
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
