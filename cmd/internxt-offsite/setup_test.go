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
// counts its writes in dir/writes; with dir/broken, -l fails like an unreadable table.
func fakeCrontab(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/sh
d=$(dirname "$0")
if [ "$1" = -l ]; then
	[ -e "$d/broken" ] && { echo "crontab: permission denied" >&2; exit 1; }
	[ -e "$d/table" ] || { echo "no crontab for root" >&2; exit 1; }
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

	if err := addCron(ctx, bin, line); err != nil || read("table") != line+"\n" {
		t.Fatalf("no crontab: %v %q", err, read("table"))
	}
	if err := addCron(ctx, bin, line); err != nil || read("writes") != "x\n" {
		t.Fatalf("same line again must not rewrite: %v %q", err, read("writes"))
	}

	// an earlier tick line of this binary is replaced; other lines, another install's tick and a last line without newline stay
	other := "0 3 * * * /usr/local/bin/cleanup\n*/15 * * * * /srv/old/bin/internxt-offsite tick\n"
	if err := os.WriteFile(filepath.Join(dir, "table"), []byte(other+"*/5 * * * * "+bin+" -c x tick >> y 2>&1\n# end"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := addCron(ctx, bin, line); err != nil || read("table") != other+"# end\n"+line+"\n" {
		t.Fatalf("replace: %v %q", err, read("table"))
	}

	// a crontab that cannot be read is never rewritten
	if err := os.WriteFile(filepath.Join(dir, "broken"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before := read("table")
	if err := addCron(ctx, bin, "* * * * * other"); err == nil || !strings.Contains(err.Error(), "crontab -l") || read("table") != before {
		t.Fatalf("broken: %v %q", err, read("table"))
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

func TestLowerDailyGrace(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url", Payload: "exit-code"}
	finished, fail := false, error(nil)
	var calls []string
	savedGrace, savedDone := setGrace, seedDone
	t.Cleanup(func() { setGrace, seedDone = savedGrace, savedDone })
	seedDone = func(context.Context, *config.Config) (bool, error) { return finished, nil }
	setGrace = func(_ context.Context, key, check string, grace time.Duration) error {
		calls = append(calls, fmt.Sprintf("%s %s %v", strings.TrimSpace(key), check, grace))
		return fail
	}
	var out strings.Builder
	step := func(want int) {
		t.Helper()
		lowerDailyGrace(context.Background(), c, &out)
		if len(calls) != want {
			t.Fatalf("calls %q, want %d:\n%s", calls, want, out.String())
		}
	}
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
	if !strings.Contains(out.String(), "WARN  healthchecks daily grace: HTTP 503; tried again after the next run") {
		t.Fatalf("out:\n%s", out.String())
	}
	fail = nil
	step(2)
	step(2) // done once
	if calls[1] != "k daily 6h0m0s" || !strings.Contains(out.String(), "OK    healthchecks: daily grace lowered to 6h0m0s") {
		t.Fatalf("calls %q:\n%s", calls, out.String())
	}
	c.Notify.Type = "none"
	if err := os.Remove(filepath.Join(base, "state", graceMark)); err != nil {
		t.Fatal(err)
	}
	step(2) // alerts turned off
}
