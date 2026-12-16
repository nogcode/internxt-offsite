package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

const minimal = `[general]
base_dir = "/srv/internxt-offsite"
monitored_folders = ["/srv"]
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "data"
repo = "main"
paths = ["/srv/data"]
[alerts]
type = "none"
`

func TestRun(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "config.toml")
	bad := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(good, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("[general]\nbogus = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// an error in one part of the config stops only the commands of that part
	badDisk, badRemote := filepath.Join(dir, "bad-disk.toml"), filepath.Join(dir, "bad-remote.toml")
	if err := os.WriteFile(badDisk, []byte(minimal+"[disk]\nbogus = 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badRemote, []byte(strings.Replace(minimal, "offsite/restic-main", "/x", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(dir, "missing.toml")
	tests := []struct {
		args []string
		want int
	}{
		{nil, exitcode.Usage},
		{[]string{"-h"}, exitcode.OK},
		{[]string{"-x"}, exitcode.Usage},
		{[]string{"-c"}, exitcode.Usage},
		{[]string{"-c", good, "bogus"}, exitcode.Usage},
		{[]string{"-c", missing, "version"}, exitcode.OK},
		{[]string{"version", "extra"}, exitcode.Usage},
		{[]string{"-c", missing, "status"}, exitcode.Usage},
		{[]string{"-c", bad, "status"}, exitcode.Usage},
		{[]string{"-c", good, "status"}, exitcode.Fail},
		{[]string{"-c", missing, "config"}, exitcode.Fail},
		{[]string{"-c", good, "recovery-kit", "create", "extra"}, exitcode.Usage},
		{[]string{"--config", good, "recovery-kit", "test", "--identity", missing}, exitcode.Fail},
		{[]string{"--config", badDisk, "recovery-kit", "test", "--identity", missing}, exitcode.Fail},
		{[]string{"--config", badRemote, "recovery-kit", "test", "--identity", missing}, exitcode.Usage},
		{[]string{"-c", good, "recovery-kit", "create", "--output", missing}, exitcode.Usage}, // no public keys
		{[]string{"-c", good, "escrow", "export", "extra"}, exitcode.Usage},
		{[]string{"-c", good, "escrow", "test"}, exitcode.Fail},
		{[]string{"-c", good, "prune", "--max-repack-size", "20GB"}, exitcode.Usage},
		{[]string{"-c", good, "prune", "--max-repack-size", "-1"}, exitcode.Usage},
	}
	for _, tt := range tests {
		if got := run(tt.args, io.Discard); got != tt.want {
			t.Errorf("run(%q) = %d, want %d", tt.args, got, tt.want)
		}
	}
	for name := range commands {
		if got := run([]string{"-c", good, name, "export"}, io.Discard); got == exitcode.OK {
			t.Errorf("%s: unimplemented command exited 0", name)
		}
	}
}

func TestDefaultConfigPath(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "env.toml")
	if err := os.WriteFile(p, []byte(minimal), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("INTERNXT_OFFSITE_CONFIG", p)
	if got := run([]string{"status"}, io.Discard); got != exitcode.Fail {
		t.Errorf("env config: got %d, want %d (config should load)", got, exitcode.Fail)
	}
	// a config and rclone planted in the working directory are never used
	marker := plantTree(t, dir)
	t.Setenv("INTERNXT_OFFSITE_CONFIG", "")
	t.Chdir(dir)
	if got := run([]string{"status"}, io.Discard); got != exitcode.Usage {
		t.Errorf("default path: got %d, want %d", got, exitcode.Usage)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted rclone ran")
	}
}

// plantTree writes base/etc/config.toml with base_dir = base and a group-writable
// base/bin/rclone that creates the returned marker file if it ever runs.
func plantTree(t *testing.T, base string) string {
	t.Helper()
	for _, d := range []string{"etc", "bin"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cfg := strings.ReplaceAll(minimal, "/srv/internxt-offsite", base)
	if err := os.WriteFile(filepath.Join(base, "etc", "config.toml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	rclone := filepath.Join(base, "bin", "rclone")
	if err := os.WriteFile(rclone, []byte("#!/bin/sh\n: >\"$0.ran\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(rclone, 0o775); err != nil { // bypass umask
		t.Fatal(err)
	}
	return rclone + ".ran"
}

// Every command that runs bin/ refuses a tree that fails checkTree before executing rclone.
func TestRefusesUntrustedTree(t *testing.T) {
	cmds := []string{
		"run-due", "start", "verify", "forget", "prune", "init", "restore-test", "restore", "status", "recovery-kit create",
		"tick", "run", "drill", "escrow export", // the names of 0.4.0
	}
	for _, cmd := range cmds {
		base := t.TempDir()
		marker := plantTree(t, base)
		var stderr bytes.Buffer
		got := run(append([]string{"-c", filepath.Join(base, "etc", "config.toml")}, strings.Fields(cmd)...), &stderr)
		if got != exitcode.Fail || !strings.Contains(stderr.String(), "writable by group or others") {
			t.Errorf("%s: exit %d, %q", cmd, got, stderr.String())
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: the untrusted rclone ran", cmd)
		}
	}
}
