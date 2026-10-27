//go:build integration

package integration

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/NGarate/internxt-offsite/deploy"
)

// TestInstallDoctor is M8 Done locally: install, then config, secrets, init, doctor exits 0.
// The pinned restic and rclone are pre-placed by runSetup, so install downloads nothing.
func TestInstallDoctor(t *testing.T) {
	addr := engFreeAddr(t)
	x, base, _ := runSetup(t, addr)
	engStartStandIn(t, filepath.Join(base, "bin", "rclone"), t.TempDir(), addr, "offsite", runPass)

	code, out := x.run("install", "--base-dir", base)
	runExpect(t, "install", code, out, 0, "OK    bin/restic: 0.19.1 already installed", "OK    bin/rclone: 1.75.2 already installed",
		"OK    bin/internxt-offsite: installed", "OK    etc/compose.yaml: installed", "OK    etc/config.toml: exists, kept")
	for name, want := range map[string][]byte{"etc/compose.yaml": deploy.Compose, "proxy/entrypoint.sh": deploy.Entrypoint} {
		if b, err := os.ReadFile(filepath.Join(base, name)); err != nil || !bytes.Equal(b, want) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// the installed binary is the one the scheduler runs
	x.bin = filepath.Join(base, "bin", "internxt-offsite")
	for _, r := range []string{"crit", "main"} {
		code, out = x.run("init", r)
		runExpect(t, "init "+r, code, out, 0, "initialised")
	}
	code, out = x.run("doctor")
	runExpect(t, "doctor", code, out, 0, "OK    secrets:", "OK    proxy config:", "OK    repo crit: 0 snapshots", "OK    repo main: 0 snapshots")
	code, out = x.run("install", "--base-dir", base)
	runExpect(t, "install again", code, out, 0, "OK    bin/internxt-offsite: unchanged", "OK    etc/compose.yaml: unchanged")
}
