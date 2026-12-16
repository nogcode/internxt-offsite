package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/notify"
)

// fakeCrontab puts a crontab on PATH that keeps its table in dir/table and
// counts its writes in dir/writes; -l fails with the text of dir/broken when it
// exists, and with dir/missing (or cron's message) when there is no table.
func fakeCrontab(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d=$(dirname "$0")
if [ "$1" = -l ]; then
	[ -e "$d/broken" ] && { cat "$d/broken" >&2; exit 1; }
	[ -e "$d/table" ] || { cat "$d/missing" >&2 2>/dev/null || echo "no crontab for root" >&2; exit 1; }
	cat "$d/table"; exit 0
fi
cat > "$d/table"; echo x >> "$d/writes"
`
	if err := os.WriteFile(filepath.Join(dir, "crontab"), []byte(script), 0o755); err != nil { //nolint:gosec // test executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestAddCron(t *testing.T) {
	dir := fakeCrontab(t)
	ctx := context.Background()
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	bin := "/srv/ixo/bin/internxt-offsite"
	line := "*/15 * * * * " + tickCommand("/srv/ixo")

	if err := addCron(ctx, line); err != nil || read("table") != line+"\n" {
		t.Fatalf("no crontab: %v %q", err, read("table"))
	}
	if err := addCron(ctx, line); err != nil || read("writes") != "x\n" {
		t.Fatalf("same line again must not rewrite: %v %q", err, read("writes"))
	}

	// earlier tick lines, of this or a moved install, are replaced; other lines and a last line without newline stay
	other := "0 3 * * * /usr/local/bin/cleanup\n"
	if err := os.WriteFile(filepath.Join(dir, "table"), []byte(other+"*/15 * * * * /srv/old/bin/internxt-offsite tick\n*/5 * * * * "+bin+" -c x tick >> y 2>&1\n# end"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := addCron(ctx, line); err != nil || read("table") != other+"# end\n"+line+"\n" {
		t.Fatalf("replace: %v %q", err, read("table"))
	}

	// busybox has no table: empty
	if err := os.Remove(filepath.Join(dir, "table")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "missing"), []byte("crontab: can't open 'root': No such file or directory\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := addCron(ctx, line); err != nil || read("table") != line+"\n" {
		t.Fatalf("busybox, no table: %v %q", err, read("table"))
	}

	// a crontab that cannot be read is never rewritten, busybox's other open errors included
	for _, msg := range []string{"crontab: permission denied", "crontab: can't open 'root': Input/output error"} {
		if err := os.WriteFile(filepath.Join(dir, "broken"), []byte(msg+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before := read("table")
		if err := addCron(ctx, "* * * * * other"); err == nil || !strings.Contains(err.Error(), "crontab -l") || read("table") != before {
			t.Fatalf("%s: %v %q", msg, err, read("table"))
		}
	}
}

func TestComposeApps(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	if apps, err := composeApps(ctx, dir); apps != nil || err != nil {
		t.Fatalf("no docker: %v %v", apps, err)
	}
	docker := filepath.Join(dir, "docker")
	write := func(script string) {
		if err := os.WriteFile(docker, []byte("#!/bin/sh\n"+script), 0o755); err != nil { //nolint:gosec // test executable
			t.Fatal(err)
		}
	}
	write(`[ "$*" = "compose ls --format json" ] || exit 9
echo '[{"Name":"gallery","Status":"running(4)","ConfigFiles":"/d/gallery/compose.yaml,/d/gallery/hw.yaml"},{"Name":"web","Status":"running(1)","ConfigFiles":"/d/web/compose.yaml"}]'
`)
	apps, err := composeApps(ctx, "/nonexistent:"+dir)
	if err != nil || len(apps) != 2 || apps[0].Name != "gallery" || strings.Join(apps[0].Files, " ") != "/d/gallery/compose.yaml /d/gallery/hw.yaml" || apps[1].Files[0] != "/d/web/compose.yaml" {
		t.Fatalf("apps %+v: %v", apps, err)
	}
	write("echo 'Cannot connect to the Docker daemon' >&2\nexit 1\n")
	if _, err := composeApps(ctx, dir); err == nil || !strings.Contains(err.Error(), "Cannot connect to the Docker daemon") {
		t.Fatalf("err = %v", err)
	}
}

func TestDailyGrace(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	finished, planned, fail := false, true, error(nil)
	var calls []string
	savedGrace, savedDone, savedSeeded := setGrace, seedDone, seeded
	t.Cleanup(func() { setGrace, seedDone, seeded = savedGrace, savedDone, savedSeeded })
	seedDone = func(context.Context, *config.Config) (bool, error) { return finished, nil }
	seeded = func(*config.Config) (bool, error) { return planned, nil }
	setGrace = func(_ context.Context, key, check string, grace time.Duration) error {
		calls = append(calls, fmt.Sprintf("%s %s %v", strings.TrimSpace(key), check, grace))
		return fail
	}
	var out strings.Builder
	step := func(want int) {
		t.Helper()
		dailyGrace(context.Background(), c, &out)
		if len(calls) != want {
			t.Fatalf("calls %q, want %d:\n%s", calls, want, out.String())
		}
	}
	mark := filepath.Join(base, notify.GraceMark)
	finished = true
	step(0) // no key: nothing
	if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, notify.KeyFile), []byte("k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	finished = false
	step(0) // seeding
	finished, fail = true, errors.New("healthchecks daily grace: HTTP 503")
	step(1)
	if !strings.Contains(out.String(), "WARN  healthchecks daily grace: HTTP 503; tried again before the next backup") {
		t.Fatalf("out:\n%s", out.String())
	}
	fail = nil
	step(2)
	step(2) // done once
	if calls[1] != "k daily 6h0m0s" || !strings.Contains(out.String(), "OK    alerts: the daily alert now waits 6h: the initial backup is uploaded and read back") {
		t.Fatalf("calls %q:\n%s", calls, out.String())
	}
	finished = false
	step(2) // packs a run left to read back: no change
	planned = false
	step(3) // a folder added: its seed runs for days
	if _, err := os.Stat(mark); err == nil || calls[2] != "k daily 30h0m0s" || !strings.Contains(out.String(), "the daily alert now waits 30h: the initial backup of a set is uploading") {
		t.Fatalf("calls %q, mark %v:\n%s", calls, err, out.String())
	}
	step(3)
	planned, finished = true, true
	step(4) // lowered again
	c.Notify.Type = "none"
	if err := os.Remove(mark); err != nil {
		t.Fatal(err)
	}
	step(4) // alerts turned off
}
