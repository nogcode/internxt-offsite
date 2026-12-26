package main

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// fakeCrontab puts a crontab on PATH that keeps its table in dir/table and
// counts its writes in dir/writes; -l fails with the text of dir/broken when it
// exists, and with dir/missing (or cron's message) when there is no table.
func fakeCrontab(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script(t, dir, "crontab", `d=$(dirname "$0")
[ "$1" = -V ] && { cat "$d/version"; exit 0; }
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

// doctor --fix puts the task where the cron of each system reads it and a reboot keeps it.
func TestDoctorFixSchedulesOnEachSystem(t *testing.T) {
	const other = "0 3 * * * /usr/local/bin/cleanup\n"
	saved := cronSys
	t.Cleanup(func() { cronSys = saved })
	for name, tt := range map[string]struct {
		daemon, version string   // the cron running and what crontab -V says
		etc             []string // what /etc has
		want            string   // the file that gets the task, besides or instead of the crontab
		system          bool     // want has a user column, and the crontab loses the task
		level           string   // of doctor afterwards, with the crontab in memory
		etcInMemory     bool
	}{
		"Debian, Ubuntu":        {"cron", "", []string{"cron.d/", "crontabs/root"}, "cron.d/internxt-offsite", true, "OK", false},
		"cronie":                {"crond", "cronie 1.7.2", []string{"cron.d/"}, "cron.d/internxt-offsite", true, "OK", false},
		"busybox":               {"crond", "", []string{"cron.d/", "crontabs/root"}, "crontabs/root", false, "OK", false},
		"QTS":                   {"crond", "", []string{"config/crontab"}, "config/crontab", false, "OK", false},
		"only a crontab":        {"crond", "", []string{"cron.d/"}, "", false, "WARN", false},
		"Unraid":                {"cron", "", []string{"cron.d/", "crontabs/root"}, "", false, "WARN", true},
		"cron in no process":    {"", "", []string{"cron.d/", "crontabs/root"}, "crontabs/root", false, "WARN", false},
		"cron only in a docker": {"docker", "", []string{"cron.d/", "crontabs/root"}, "crontabs/root", false, "WARN", false},
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := readyConfig(t)
			base, dir, sys := c.General.BaseDir, fakeCrontab(t), t.TempDir()
			mustDo(t, os.WriteFile(filepath.Join(dir, "version"), []byte(tt.version), 0o600))
			cronSys = cronSystem{
				etc: filepath.Join(sys, "etc"), spool: "/spool", proc: filepath.Join(sys, "proc"), root: true,
				inMemory: func(p string) bool { return p == "/spool" || tt.etcInMemory },
			}
			put := func(p, s string) {
				t.Helper()
				p = filepath.Join(sys, p)
				mustDo(t, os.MkdirAll(filepath.Dir(p), 0o700))
				mustDo(t, os.WriteFile(p, []byte(s), 0o600))
			}
			for _, f := range tt.etc {
				if strings.HasSuffix(f, "/") {
					mustDo(t, os.MkdirAll(filepath.Join(sys, "etc", f), 0o700))
				} else {
					put("etc/"+f, other)
				}
			}
			switch tt.daemon {
			case "":
			case "docker":
				put("proc/7/comm", "cron\n")
				mustDo(t, os.Mkdir(filepath.Join(sys, "proc/7/ns"), 0o700))
				mustDo(t, os.Symlink("pid:[1]", filepath.Join(sys, "proc/7/ns/pid")))
			default:
				put("proc/7/comm", tt.daemon+"\n")
			}
			line := "*/15 * * * * " + tickCommand(base) + "\n"
			table := filepath.Join(dir, "table")
			mustDo(t, os.WriteFile(table, []byte(other+strings.Replace(line, "run-due", "tick", 1)), 0o600))
			level := func() string {
				var b strings.Builder
				doctorTask(context.Background(), &checks{w: &b}, base)
				return strings.Fields(b.String())[0]
			}

			if level() != "WARN" {
				t.Error("no warning before the fix, with the crontab in memory")
			}
			before := tree(t, sys)
			mustDo(t, os.Chmod(filepath.Join(base, "bin"), 0o775)) //nolint:gosec // others could write what cron would run as root
			if err := cmdDoctor(c, []string{"--fix"}); err == nil || !maps.Equal(before, tree(t, sys)) {
				t.Fatalf("scheduled from an untrusted tree: %v", err)
			}
			mustDo(t, os.Chmod(filepath.Join(base, "bin"), 0o755)) //nolint:gosec // as installed
			for range 2 {                                          // again: the same
				if err := cmdDoctor(c, []string{"--fix"}); err != nil {
					t.Fatal(err)
				}
				wantTable := other + line
				if tt.system {
					wantTable = other
				}
				if got, _ := os.ReadFile(table); string(got) != wantTable {
					t.Fatalf("crontab = %q, want %q", got, wantTable)
				}
				got, _ := os.ReadFile(filepath.Join(sys, "etc", tt.want))
				if tt.system {
					lines := strings.Split(strings.TrimSpace(string(got)), "\n")
					f := strings.SplitN(lines[len(lines)-1]+"      ", " ", 7)
					if u, err := user.Lookup(f[5]); err != nil || u.Uid != "0" || strings.TrimSpace(f[6]) != tickCommand(base) {
						t.Fatalf("task %q: %v", f, err)
					}
				} else if tt.want != "" && string(got) != other+line {
					t.Fatalf("%s = %q", tt.want, got)
				}
				if _, err := os.Stat(filepath.Join(sys, "etc/cron.d/internxt-offsite")); err == nil && !tt.system {
					t.Fatal("wrote a file that this cron does not read")
				}
				if level() != tt.level {
					t.Fatalf("doctor says %s, want %s", level(), tt.level)
				}
			}
		})
	}
}

func TestInMemory(t *testing.T) {
	if !inMemory("/dev/shm") || inMemory("/proc") || inMemory("/nonexistent") {
		t.Error("want only the tmpfs")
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

// Healthchecks is asked only when the seed or the config changes what the checks must be.
func TestAlertsFollowTheSeedAndTheConfig(t *testing.T) {
	c := testConfig(t)
	base := c.General.BaseDir
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	savedSync, savedDone, savedSeeded := syncChecks, seedDone, seeded
	t.Cleanup(func() { syncChecks, seedDone, seeded = savedSync, savedDone, savedSeeded })
	readBack, uploaded, apiErr, diskHalf := true, true, error(nil), false
	seedDone = func(context.Context, *config.Config) (bool, error) {
		if diskHalf {
			t.Error("the disk half asked the remote")
		}
		return uploaded && readBack, nil
	}
	seeded = func(*config.Config) (bool, error) { return uploaded, nil }
	var graces []time.Duration // asked of the API
	syncChecks = func(_ context.Context, _ string, c *config.Config, want map[string]notify.Times) error {
		graces = append(graces, want[notify.CheckDaily].Grace)
		if apiErr != nil {
			return apiErr
		}
		return state.Write(filepath.Join(c.General.BaseDir, notify.Synced), want)
	}
	step := func(name string, want ...time.Duration) {
		t.Helper()
		graces = nil
		syncAlerts(context.Background(), c, io.Discard, !diskHalf)
		if !slices.Equal(graces, want) {
			t.Fatalf("%s: set %v, want %v", name, graces, want)
		}
	}

	step("no API key")
	mustDo(t, os.MkdirAll(filepath.Join(base, "secrets"), 0o700))
	mustDo(t, os.WriteFile(filepath.Join(base, notify.KeyFile), []byte("k\n"), 0o600))
	uploaded = false
	step("seeding", notify.SeedGrace)
	step("nothing changed")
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
	c.Schedule.Verify = "0 6 * * 0"
	step("another schedule", notify.DailyGrace)
	// the disk half keeps the grace the remote half decided, and does not lower one it does not know
	diskHalf, uploaded = true, false
	c.Schedule.Verify = "0 6 * * *"
	step("disk half, a folder added", notify.DailyGrace)
	uploaded = true
	mustDo(t, os.Remove(filepath.Join(base, notify.Synced)))
	step("disk half, no record", notify.SeedGrace)
	diskHalf = false
	c.Schedule.Verify = "0 7 * * 0"
	c.Notify.Type = "none"
	step("alerts turned off")
}
