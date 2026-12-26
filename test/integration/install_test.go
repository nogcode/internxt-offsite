//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/robfig/cron/v3"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// The pinned restic and rclone are in place, so install must download nothing; then init and doctor.
func TestInstallThenDoctor(t *testing.T) {
	t.Parallel()
	x := newThreeSets(t)
	x.env = append(x.env, "HTTPS_PROXY=http://127.0.0.1:1") // any download fails
	built, cfg, restic := readFile(t, x.bin), readFile(t, x.path("etc/config.toml")), readFile(t, x.path("bin/restic"))

	for range 2 { // again over itself changes nothing
		x.expect(exitcode.OK, "install", "--base-dir", x.base)
		if readFile(t, x.path("bin/internxt-offsite")) != built || readFile(t, x.path("bin/restic")) != restic {
			t.Fatal("install left other binaries than this one and the pinned restic")
		}
		if readFile(t, x.path("etc/config.toml")) != cfg {
			t.Fatal("install changed an existing config")
		}
	}

	x.bin = x.path("bin/internxt-offsite") // the one the scheduler runs
	x.expect(exitcode.OK, "init", "crit")
	x.expect(exitcode.Fail, "doctor") // repo main is missing
	x.expect(exitcode.OK, "init", "main")
	x.expect(exitcode.OK, "doctor")

	repo := filepath.Join(x.remote, "offsite", "restic-crit", "config")
	before := readFile(t, repo)
	x.expect(exitcode.Fail, "init", "crit")
	if readFile(t, repo) != before || len(x.ids("crit", "keys")) != 1 {
		t.Fatal("a second init changed the repo")
	}
}

// Setup over a prepared base creates the repos and a crontab line, and that line backs up as cron runs it.
func TestSetupSchedulesTheFirstBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("as root, setup would write to this machine's /etc/cron.d")
	}
	t.Parallel()
	x := newThreeSets(t)
	dir := t.TempDir()
	runWrite(t, filepath.Join(dir, "crontab"), `#!/bin/sh
d=$(dirname "$0")
[ "$1" = -l ] && { cat "$d/table" 2>/dev/null || { echo "no crontab for root" >&2; exit 1; }; exit 0; }
cat > "$d/table"
`, 0o755)
	x.env = append(x.env, "PATH="+dir+":"+os.Getenv("PATH"))
	setup := func(answers string) string {
		t.Helper()
		cmd := x.cmd("setup")
		cmd.Stdin = strings.NewReader(answers)
		x.expectCmd(exitcode.OK, cmd)
		return readFile(t, filepath.Join(dir, "table"))
	}

	table := setup(x.base + "\n" + // install folder
		"\n" + // keep the folders
		"\n" + "j\n") // no API key: skip alerts, yes
	if len(x.ids("crit", "keys")) != 1 || len(x.ids("main", "keys")) != 1 {
		t.Fatal("setup did not create both repos")
	}
	f := strings.SplitN(table, " ", 6)
	if _, err := cron.ParseStandard(strings.Join(f[:min(5, len(f))], " ")); err != nil || len(f) != 6 || strings.Count(table, "\n") != 1 {
		t.Fatalf("crontab = %q (%v), want one line", table, err)
	}
	x.onlyRunDue()
	tick := exec.Command("/bin/sh", "-c", f[5]) //nolint:gosec // the line setup wrote
	tick.Env = x.env
	x.expectCmd(exitcode.Partial, tick) // the set empty fails
	x.wantSets("crit ok", "main ok", "empty fail")

	x.bin = x.path("bin/internxt-offsite") // again, from the installed binary: nothing to do but keep
	if again := setup("\n" + "\n" + "j\n"); again != table {
		t.Fatalf("crontab after a second setup = %q, want %q", again, table)
	}
}
