//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
)

// TestSetup: setup from the built binary over a prepared base creates both repos,
// passes doctor, writes the tick line to the crontab and starts the first run.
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
		"\n" + "j\n" + // no API key: skip alerts, yes
		"\n" // start the first backup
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
		"✓ Everything checked", "✓ Scheduled", "✓ First backup started", "All set.",
	} {
		if !strings.Contains(string(out), want) {
			t.Errorf("setup output lacks %q", want)
		}
	}
	tab, _ := os.ReadFile(filepath.Join(cron, "table"))
	bin := filepath.Join(base, "bin", "internxt-offsite")
	if want := "*/15 * * * * PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin " + bin + " -c " + filepath.Join(base, "etc", "config.toml") + " tick >> " + filepath.Join(base, "logs", "tick.log") + " 2>&1\n"; string(tab) != want {
		t.Errorf("crontab = %q, want %q", tab, want)
	}

	// the detached run ends on its own; wait for its lock before the temp dirs go
	first := filepath.Join(base, "logs", "first-run.txt")
	runWaitFor(t, first, "OK    set main: snapshot")
	for range 300 {
		lock, err := schedule.Acquire(base)
		if err == nil {
			lock.Close()
			break
		}
		if exitcode.Code(err) != exitcode.Locked {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
	}
	b, _ := os.ReadFile(first)
	t.Logf("first run:\n%s", b)

	// again from the installed binary: nothing to do but keep and not start
	x.bin = bin
	cmd = x.cmd(x.cfg, "setup")
	cmd.Stdin = strings.NewReader("\n" + "\n" + "j\n" + "j\n")
	out, err = cmd.CombinedOutput()
	t.Logf("setup again -> %v\n%s", err, out)
	if err != nil || strings.Contains(string(out), "created in Internxt") || strings.Contains(string(out), "First backup started") || !strings.Contains(string(out), "All set.") {
		t.Fatalf("setup again: %v", err)
	}
}
