package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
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
	script(t, dir, "crontab", `d=$(dirname "$0")
if [ "$1" = -l ]; then
	[ -e "$d/broken" ] && { cat "$d/broken" >&2; exit 1; }
	[ -e "$d/table" ] || { cat "$d/missing" >&2 2>/dev/null || echo "no crontab for root" >&2; exit 1; }
	cat "$d/table"; exit 0
fi
cat > "$d/table"; echo x >> "$d/writes"`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	return dir
}

func TestAddCron(t *testing.T) {
	dir := fakeCrontab(t)
	ctx := context.Background()
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	write := func(name, s string) { t.Helper(); mustDo(t, os.WriteFile(filepath.Join(dir, name), []byte(s), 0o600)) }
	line := "*/15 * * * * " + tickCommand("/srv/ixo")

	if err := addCron(ctx, line); err != nil || read("table") != line+"\n" {
		t.Fatalf("no crontab: %v %q", err, read("table"))
	}
	if err := addCron(ctx, line); err != nil || read("writes") != "x\n" {
		t.Fatalf("same line again must not rewrite: %v %q", err, read("writes"))
	}

	// earlier tick lines, of this or a moved install, are replaced; other lines and a last line without newline stay
	other := "0 3 * * * /usr/local/bin/cleanup\n"
	write("table", other+"*/15 * * * * /srv/old/bin/internxt-offsite tick\n*/5 * * * * /srv/ixo/bin/internxt-offsite -c x tick >> y 2>&1\n# end")
	if err := addCron(ctx, line); err != nil || read("table") != other+"# end\n"+line+"\n" {
		t.Fatalf("replace: %v %q", err, read("table"))
	}

	// busybox has no table: empty
	mustDo(t, os.Remove(filepath.Join(dir, "table")))
	write("missing", "crontab: can't open 'root': No such file or directory\n")
	if err := addCron(ctx, line); err != nil || read("table") != line+"\n" {
		t.Fatalf("busybox, no table: %v %q", err, read("table"))
	}

	// a crontab that cannot be read is never rewritten, busybox's other open errors included
	for _, msg := range []string{"crontab: permission denied", "crontab: can't open 'root': Input/output error"} {
		write("broken", msg+"\n")
		before := read("table")
		if err := addCron(ctx, "* * * * * other"); err == nil || read("table") != before {
			t.Fatalf("%s: %v %q", msg, err, read("table"))
		}
	}
}

func TestComposeApps(t *testing.T) {
	ctx, dir := context.Background(), t.TempDir()
	if apps, err := composeApps(ctx, dir); apps != nil || err != nil {
		t.Fatalf("no docker: %v %v", apps, err)
	}
	script(t, dir, "docker", `[ "$*" = "compose ls --format json" ] || exit 9
echo '[{"Name":"gallery","Status":"running(4)","ConfigFiles":"/d/gallery/compose.yaml,/d/gallery/hw.yaml"},{"Name":"web","Status":"running(1)","ConfigFiles":"/d/web/compose.yaml"}]'`)
	apps, err := composeApps(ctx, "/nonexistent:"+dir)
	if err != nil || len(apps) != 2 || apps[0].Name != "gallery" || !slices.Equal(apps[0].Files, []string{"/d/gallery/compose.yaml", "/d/gallery/hw.yaml"}) ||
		apps[1].Name != "web" || !slices.Equal(apps[1].Files, []string{"/d/web/compose.yaml"}) {
		t.Fatalf("apps %+v: %v", apps, err)
	}
	script(t, dir, "docker", "echo 'Cannot connect to the Docker daemon' >&2\nexit 1")
	if _, err := composeApps(ctx, dir); err == nil || !strings.Contains(err.Error(), "Cannot connect to the Docker daemon") {
		t.Fatalf("docker's stderr is not in the error: %v", err)
	}
}

// The daily check's grace is lowered once when the seed is done and raised again when a set seeds anew.
func TestDailyGraceFollowsTheSeed(t *testing.T) {
	c := testConfig(t)
	base := c.General.BaseDir
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	savedGrace, savedDone, savedSeeded := setGrace, seedDone, seeded
	t.Cleanup(func() { setGrace, seedDone, seeded = savedGrace, savedDone, savedSeeded })
	readBack, uploaded, apiErr := true, true, error(nil)
	seedDone = func(context.Context, *config.Config) (bool, error) { return uploaded && readBack, nil }
	seeded = func(*config.Config) (bool, error) { return uploaded, nil }
	var graces []time.Duration // asked of the API
	setGrace = func(_ context.Context, _, check string, grace time.Duration) error {
		if check != notify.CheckDaily {
			t.Errorf("changed the check %q", check)
		}
		graces = append(graces, grace)
		return apiErr
	}
	step := func(name string, want ...time.Duration) {
		t.Helper()
		graces = nil
		dailyGrace(context.Background(), c, io.Discard)
		if !slices.Equal(graces, want) {
			t.Fatalf("%s: set %v, want %v", name, graces, want)
		}
	}

	step("no API key")
	mustDo(t, os.MkdirAll(filepath.Join(base, "secrets"), 0o700))
	mustDo(t, os.WriteFile(filepath.Join(base, notify.KeyFile), []byte("k\n"), 0o600))
	uploaded = false
	step("seeding")
	uploaded, apiErr = true, errors.New("HTTP 503")
	step("seed done, API down", notify.DailyGrace)
	apiErr = nil
	step("tried again", notify.DailyGrace)
	step("already lowered")
	readBack = false
	step("packs a run left to read back")
	uploaded = false
	step("a folder added", notify.SeedGrace)
	step("already raised")
	uploaded, readBack = true, true
	step("seeded again", notify.DailyGrace)
	mustDo(t, os.Remove(filepath.Join(base, notify.GraceMark)))
	c.Notify.Type = "none"
	step("alerts turned off")
}
