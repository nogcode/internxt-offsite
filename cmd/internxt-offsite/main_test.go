package main

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const minimal = `[general]
base_dir = "/srv/internxt-offsite"
drift_roots = ["/srv"]
[proxy]
image = "internxt/webdav:v1.6.10@sha256:<digest>"
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "data"
repo = "main"
paths = ["/srv/data"]
[notify]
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
		{[]string{"-c", missing, "status"}, exitcode.Usage},
		{[]string{"-c", bad, "status"}, exitcode.Usage},
		{[]string{"-c", good, "status"}, exitcode.Fail},
		{[]string{"-c", missing, "config"}, exitcode.Fail},
		{[]string{"-c", good, "proxy"}, exitcode.Usage},
		{[]string{"-c", good, "proxy", "sideways"}, exitcode.Usage},
		{[]string{"-c", good, "proxy", "up"}, exitcode.Fail},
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
	t.Setenv("INTERNXT_OFFSITE_CONFIG", "")
	t.Chdir(dir) // no etc/config.toml here
	if got := run([]string{"status"}, io.Discard); got != exitcode.Usage {
		t.Errorf("default path: got %d, want %d", got, exitcode.Usage)
	}
}
