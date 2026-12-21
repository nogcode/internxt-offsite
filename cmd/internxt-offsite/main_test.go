package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// script writes the executable sh script dir/name.
func script(t *testing.T, dir, name, body string) {
	t.Helper()
	mustDo(t, os.MkdirAll(dir, 0o700))
	mustDo(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o700))
}

// testConfig is a config on an empty base_dir with the repo main and the given sets in it.
func testConfig(t *testing.T, sets ...string) *config.Config {
	t.Helper()
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	c.Notify.Type = "none"
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	for _, s := range sets {
		c.Sets = append(c.Sets, config.Set{Name: s, Repo: "main", Paths: []string{c.General.BaseDir}})
	}
	return c
}

// configTOML is a valid config file on base.
func configTOML(base string) string {
	return `[general]
base_dir = "` + base + `"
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
}

func TestExitCodes(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		mustDo(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}
	valid := configTOML(filepath.Join(dir, "no-base")) // valid, but nothing is installed there
	good, bad, missing := write("good.toml", valid), write("bad.toml", "[general]\nbogus = 1\n"), filepath.Join(dir, "missing.toml")
	// an error in one part of the config stops only the commands of that part
	badDisk := write("bad-disk.toml", valid+"[disk]\nbogus = 1\n")
	badRemote := write("bad-remote.toml", strings.Replace(valid, "offsite/restic-main", "/x", 1))
	for _, tt := range []struct {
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
		{[]string{"--config", good, "recovery-kit", "test", "--identity", missing}, exitcode.Fail},
		{[]string{"--config", badDisk, "recovery-kit", "test", "--identity", missing}, exitcode.Fail},
		{[]string{"--config", badRemote, "recovery-kit", "test", "--identity", missing}, exitcode.Usage},
		{[]string{"-c", good, "recovery-kit", "create", "--output", missing}, exitcode.Usage}, // no public keys
		{[]string{"-c", good, "escrow", "test"}, exitcode.Fail},
		{[]string{"-c", good, "prune", "--max-repack-size", "20GB"}, exitcode.Usage},
		{[]string{"-c", good, "prune", "--max-repack-size", "-1"}, exitcode.Usage},
	} {
		if got := run(tt.args, io.Discard); got != tt.want {
			t.Errorf("run(%q) = %d, want %d", tt.args, got, tt.want)
		}
	}
	for name := range commands {
		if name == "rclone" { // passes its arguments on
			continue
		}
		if got := run([]string{"-c", good, name, "surplus"}, io.Discard); got != exitcode.Usage {
			t.Errorf("%s with an unknown argument: exit %d, want %d", name, got, exitcode.Usage)
		}
	}
}

func TestDefaultConfigIsNeverInTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	marker := plantTree(t, dir)
	t.Setenv("INTERNXT_OFFSITE_CONFIG", filepath.Join(dir, "etc", "config.toml"))
	if got := run([]string{"status"}, io.Discard); got != exitcode.Fail { // loaded, then its tree is refused
		t.Errorf("config from the environment: exit %d, want %d", got, exitcode.Fail)
	}
	t.Setenv("INTERNXT_OFFSITE_CONFIG", "")
	t.Chdir(dir)
	if got := run([]string{"status"}, io.Discard); got != exitcode.Usage {
		t.Errorf("a config in the working directory: exit %d, want %d", got, exitcode.Usage)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the planted rclone ran")
	}
}

// plantTree writes base/etc/config.toml with base_dir = base and a group-writable
// base/bin/rclone that creates the returned marker file if it ever runs.
func plantTree(t *testing.T, base string) string {
	t.Helper()
	mustDo(t, os.MkdirAll(filepath.Join(base, "etc"), 0o755))
	mustDo(t, os.WriteFile(filepath.Join(base, "etc", "config.toml"), []byte(configTOML(base)), 0o600))
	script(t, filepath.Join(base, "bin"), "rclone", `: >"$0.ran"`)
	rclone := filepath.Join(base, "bin", "rclone")
	mustDo(t, os.Chmod(rclone, 0o775)) // bypass umask
	return rclone + ".ran"
}

// Every command that runs bin/ stops at a tree that fails checkTree, before the lock and before rclone.
func TestUntrustedTreeIsRefused(t *testing.T) {
	for _, cmd := range []string{
		"run-due", "start", "verify", "forget", "prune", "init main", "restore-test", "restore", "status", "recovery-kit create",
		"tick", "run", "drill", "escrow export", // the names of 0.4.0
	} {
		base := t.TempDir()
		marker := plantTree(t, base)
		if got := run(append([]string{"-c", filepath.Join(base, "etc", "config.toml")}, strings.Fields(cmd)...), io.Discard); got != exitcode.Fail {
			t.Errorf("%s: exit %d, want %d", cmd, got, exitcode.Fail)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Errorf("%s: the untrusted rclone ran", cmd)
		}
		if ls, err := os.ReadDir(base); err != nil || len(ls) != 2 {
			t.Errorf("%s: went on past the check, base_dir has %v (%v)", cmd, ls, err)
		}
	}
}
