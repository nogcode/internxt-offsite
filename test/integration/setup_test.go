//go:build integration

package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestSetup: setup from the built binary over a prepared base creates both repos,
// passes doctor and writes the tick line to the crontab; that tick runs the first backup.
func TestSetup(t *testing.T) {
	t.Parallel()
	x, base, _, _ := runSetup(t)
	cron := t.TempDir()
	runWrite(t, filepath.Join(cron, "crontab"), `#!/bin/sh
d=$(dirname "$0")
[ "$1" = -l ] && { cat "$d/table" 2>/dev/null || { echo "no crontab for root" >&2; exit 1; }; exit 0; }
cat > "$d/table"
`, 0o755)
	x.env = append(x.env, "PATH="+cron+":"+os.Getenv("PATH"))

	in := base + "\n" + // install folder
		"\n" + // keep the folders
		"\n" + "j\n" // no API key: skip alerts, yes
	cmd := x.cmd(x.cfg, "setup")
	cmd.Stdin = strings.NewReader(in)
	out, err := cmd.CombinedOutput()
	t.Logf("setup -> %v\n%s", err, out)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"✓ Installed in " + base, "✓ Signed in to Internxt", "✓ Backup password already set",
		"Backed up now:", "✓ Settings saved", `✓ Backup space "crit" created in Internxt`, `✓ Backup space "main" created in Internxt`,
		"✓ Everything checked", "✓ Scheduled: the first backup starts within 15 minutes", "All set.",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("setup output lacks %q", want)
		}
	}
	tab, _ := os.ReadFile(filepath.Join(cron, "table"))
	bin := filepath.Join(base, "bin", "internxt-offsite")
	if want := "*/15 * * * * PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin " + bin + " -c " + filepath.Join(base, "etc", "config.toml") + " run-due >> " + filepath.Join(base, "logs", "tick.log") + " 2>&1\n"; string(tab) != want {
		t.Errorf("crontab = %q, want %q", tab, want)
	}

	// the line cron runs, as cron runs it: the first tick backs up
	tick := exec.Command("/bin/sh", "-c", strings.TrimPrefix(strings.TrimSpace(string(tab)), "*/15 * * * * ")) //nolint:gosec // the line setup wrote
	tick.Env = x.env
	tout, err := tick.CombinedOutput() // exit 3: the fixture's set "empty" fails its sanity check on purpose
	if b, _ := os.ReadFile(filepath.Join(base, "logs", "tick.log")); !strings.Contains(string(b), "OK    set main: snapshot") {
		t.Fatalf("the first tick did not back up: %v %s\n%s", err, tout, b)
	}

	// again from the installed binary: nothing to do but keep
	x.bin = bin
	cmd = x.cmd(x.cfg, "setup")
	cmd.Stdin = strings.NewReader("\n" + "\n" + "j\n")
	out, err = cmd.CombinedOutput()
	t.Logf("setup again -> %v\n%s", err, out)
	if err != nil || strings.Contains(string(out), "created in Internxt") || !strings.Contains(string(out), "✓ Scheduled: the NAS checks every 15 minutes") || !strings.Contains(string(out), "All set.") {
		t.Fatalf("setup again: %v", err)
	}
}
