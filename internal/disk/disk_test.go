package disk

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/robfig/cron/v3"
)

// fake puts an executable name running script first on PATH.
func fake(t *testing.T, name, script string) {
	t.Helper()
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700))
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestFindWantsExactlyOneDiskWithTheLabel(t *testing.T) {
	const dev = `{"name":"/dev/sdb1","label":"offline","uuid":"u1","type":"part","pkname":"/dev/sdb"}`
	fake(t, "lsblk", `echo '{"blockdevices":[{"name":"/dev/sdb","label":null,"type":"disk"},`+dev+`,`+dev+`]}'`)
	d, err := Find(context.Background(), "offline")
	if err != nil || d != (Device{Path: "/dev/sdb1", UUID: "u1", Whole: "sdb"}) {
		t.Fatalf("Find = %+v, %v", d, err)
	}
	if _, err := Find(context.Background(), "other"); !errors.Is(err, ErrNone) {
		t.Errorf("no disk: %v", err)
	}
	fake(t, "lsblk", `echo '{"blockdevices":[`+dev+`,{"name":"/dev/sdc","label":"offline","type":"disk"}]}'`)
	if _, err := Find(context.Background(), "offline"); !errors.Is(err, ErrSeveral) {
		t.Errorf("two disks: %v", err)
	}
}

func TestKeepCountsDaysWeeksAndMonths(t *testing.T) {
	end := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	names := []string{"junk", "2026-13-99"}
	for i := range 400 {
		names = append(names, end.AddDate(0, 0, -i).Format(time.DateOnly))
	}
	k := keep(names, 30, 12, 6)
	if len(k) != 41 { // 30 daily + 7 weekly + 4 monthly
		t.Errorf("kept %d, want 41", len(k))
	}
	for d, want := range map[string]bool{
		"2026-12-10": true, "2026-11-11": true, "2026-11-10": false, // 30th and 31st daily
		"2026-11-08": true, "2026-09-27": true, "2026-09-20": false, // a weekly, the 12th and 13th
		"2026-07-31": true, "2026-06-30": false, // 6th and 7th monthly
	} {
		if slices.Contains(k, d) != want {
			t.Errorf("%s kept: %v, want %v", d, !want, want)
		}
	}
	if keep(nil, 30, 12, 6) != nil {
		t.Error("an empty list keeps something")
	}
}

func TestPruneDeletesFewAndOnlySnapshots(t *testing.T) {
	btrfs, err := exec.LookPath("btrfs")
	if err != nil {
		t.Skip("no btrfs binary")
	}
	ctx, mp := context.Background(), t.TempDir()
	snap := filepath.Join(mp, "snap")
	if out, err := exec.Command(btrfs, "subvolume", "create", filepath.Join(mp, "data")).CombinedOutput(); err != nil {
		t.Skipf("TMPDIR is not on btrfs: %s", out)
	}
	// a user may not delete a read-only snapshot: clear the flag, then remove it
	fake(t, "btrfs", `[ "$1 $2" = "subvolume delete" ] && { `+btrfs+` property set "$3" ro false && exec rm -rf "$3"; }; exec `+btrfs+` "$@"`)
	t.Cleanup(func() {
		ms, _ := filepath.Glob(filepath.Join(snap, "*"))
		for _, m := range ms {
			_ = exec.Command(btrfs, "property", "set", m, "ro", "false").Run()
		}
	})
	day := func(i int) time.Time { return time.Date(2026, 12, 1+i, 12, 0, 0, 0, time.UTC) }
	must(t, Snapshot(ctx, mp, day(0), false))
	must(t, Snapshot(ctx, mp, day(0), false)) // the day's snapshot stays as it is
	if err := Snapshot(ctx, t.TempDir(), day(0), false); err == nil {
		t.Error("a snapshot that could not be made was not reported")
	}
	if err := os.WriteFile(filepath.Join(snap, "2026-12-01", "f"), nil, 0o600); err == nil {
		t.Fatal("the snapshot is writable")
	}
	const weekly = "2026-12-06" // a Sunday: the third week's snapshot
	var unkept []string
	for i := range maxPrune + minSnapshots + 1 {
		must(t, Snapshot(ctx, mp, day(i), false))
		if d := day(i).Format(time.DateOnly); d != weekly {
			unkept = append(unkept, d)
		}
	}
	if d, err := Prune(ctx, mp, 0, 0, 0); err == nil || d != nil {
		t.Fatalf("a retention that keeps nothing: deleted %v, %v", d, err)
	}
	foreign := filepath.Join(snap, "2026-11-30") // not a snapshot: left alone
	must(t, os.Mkdir(foreign, 0o700))
	if d, err := Prune(ctx, mp, 1, 3, 0); err == nil || !slices.Equal(d, unkept[:maxPrune]) {
		t.Fatalf("first prune deleted %v, %v; want the %d oldest not kept and an error for %s", d, err, maxPrune, foreign)
	}
	must(t, os.Remove(foreign))
	if d, err := Prune(ctx, mp, 1, 0, 0); err != nil || !slices.Equal(d, []string{weekly}) {
		t.Fatalf("second prune deleted %v, %v; want only down to %d", d, err, minSnapshots)
	}
}

func TestRsyncMirrorsTheSource(t *testing.T) {
	ctx, src, dst := context.Background(), t.TempDir(), filepath.Join(t.TempDir(), "nas", "srv")
	for _, f := range []string{"a", "b", "x.log"} {
		must(t, os.WriteFile(filepath.Join(src, f), []byte(f), 0o600))
	}
	excl := []string{"--exclude=*.log"}
	if st, err := Rsync(ctx, src, dst, excl, false); err != nil || st != (Stats{Files: 2, Created: 2, Transferred: 2}) {
		t.Fatalf("first copy: %+v, %v", st, err)
	}
	must(t, os.WriteFile(filepath.Join(dst, "old.log"), nil, 0o600)) // excluded: deleted from the disk too
	must(t, os.Remove(filepath.Join(src, "b")))
	must(t, os.WriteFile(filepath.Join(src, "a"), []byte("changed"), 0o600))
	if st, err := Rsync(ctx, src, dst, excl, false); err != nil || st != (Stats{Files: 1, Deleted: 2, Transferred: 1}) {
		t.Fatalf("second copy: %+v, %v", st, err)
	}
	if got, _ := os.ReadDir(dst); len(got) != 1 || got[0].Name() != "a" {
		t.Errorf("on the disk: %v", got)
	}
}

func TestRsyncExitCodes(t *testing.T) {
	src := t.TempDir()
	for _, tt := range []struct {
		script          string
		ok, interrupted bool
	}{
		{"exit 24", true, false}, // files vanished while copying
		{"exit 23", false, false},
		{"exit 20", false, true}, // a signal
	} {
		fake(t, "rsync", tt.script)
		_, err := Rsync(context.Background(), src, filepath.Join(t.TempDir(), "dst"), nil, false)
		if (err == nil) != tt.ok || errors.Is(err, ErrInterrupted) != tt.interrupted {
			t.Errorf("%s: err = %v, want ok %v, interrupted %v", tt.script, err, tt.ok, tt.interrupted)
		}
	}
}

// The kernel holds btrfs until the scrub ends, whatever signal it gets, and a
// cancel that comes before the kernel has begun is refused.
func TestScrubIsCancelledWithTheContext(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	must(t, syscall.Mkfifo(started, 0o600))
	fake(t, "btrfs", `cd `+dir+`
case "$2" in
resume) exit 2;;
start) trap '' TERM; echo > started; until [ -e cancelled ]; do sleep 0.05; done; echo > ended; exit 1;;
cancel) [ -e refused ] || { echo > refused; exit 2; }; echo > cancelled;;
esac`)
	ctx, cancel := context.WithCancel(t.Context())
	go func() {
		_, _ = os.ReadFile(started) // returns once the scrub has started
		cancel()
	}()
	if damaged, err := Scrub(ctx, dir); damaged || !errors.Is(err, context.Canceled) {
		t.Errorf("Scrub = %v, %v", damaged, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ended")); err != nil {
		t.Error("the scrub was left running:", err)
	}
}

// btrfs says a resumed scrub is clean whatever the part before the cut found.
func TestResumedScrubKeepsTheDamageFoundBefore(t *testing.T) {
	for _, tt := range []struct {
		name, resume, start, total string
		damaged                    bool
	}{
		{"clean", "0", "9", "0", false},
		{"damage before the cut", "0", "9", "1", true},
		{"damage after it", "3", "9", "1", true},
		{"nothing to go on with, clean", "2", "0", "0", false},
		{"nothing to go on with, damage", "2", "3", "1", true},
	} {
		fake(t, "btrfs", `case "$2" in resume) exit `+tt.resume+`;; start) exit `+tt.start+`;; status) echo "	uncorrectable_errors: `+tt.total+`";; esac`)
		if damaged, err := Scrub(t.Context(), "/mnt/x"); damaged != tt.damaged || err != nil {
			t.Errorf("%s: damaged %v, %v", tt.name, damaged, err)
		}
	}
}

func TestScrubDue(t *testing.T) {
	now := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)
	const day = 24 * time.Hour
	for _, tt := range []struct {
		name            string
		ago             time.Duration
		damaged, byHand bool
		due             bool
	}{
		{"clean, just scrubbed", time.Hour, false, true, false},
		{"clean, long ago", 60 * day, false, false, true},
		{"clean, some days ago", 10 * day, false, false, false},
		{"damaged, some days ago", 10 * day, true, false, true},
		{"damaged, just scrubbed", time.Hour, true, false, false},
		{"damaged, just scrubbed, by hand", time.Hour, true, true, true}, // how a repaired disk gets its clean scrub
	} {
		if got := (Record{LastScrub: now.Add(-tt.ago), Damaged: tt.damaged}).ScrubDue(now, tt.byHand); got != tt.due {
			t.Errorf("%s: due %v, want %v", tt.name, got, tt.due)
		}
	}
}

func TestDueGoesOnWithACutCopyAFewTimes(t *testing.T) {
	yearly, err := cron.ParseStandard("0 0 1 1 *")
	must(t, err)
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	ended := State{LastStart: now.Add(-time.Hour), LastFinish: now, Tries: 1}
	cut, crashed, looping := ended, ended, ended
	cut.Cut = true
	crashed.LastFinish = time.Time{}
	looping.Cut, looping.Tries = true, maxTries
	for _, tt := range []struct {
		name string
		st   State
		due  bool
	}{{"never ran", State{}, true}, {"ended", ended, false}, {"cut", cut, true}, {"crashed", crashed, true}, {"cut again and again", looping, false}} {
		if got := tt.st.Due(yearly, now); got != tt.due {
			t.Errorf("%s: due %v", tt.name, got)
		}
	}
}

func TestMassChange(t *testing.T) {
	const n = 1000
	for _, tt := range []struct {
		name string
		s    Stats
		mass bool
	}{
		{"first copy", Stats{Files: n, Created: n, Transferred: n}, false},
		{"only new files", Stats{Files: n, Created: 300, Transferred: 300}, false},
		{"rewritten at the limit", Stats{Files: n, Transferred: n / massShare}, false},
		{"rewritten over the limit", Stats{Files: n, Transferred: n/massShare + 1}, true},
		{"rewritten over the limit among new files", Stats{Files: 2 * n, Created: n, Transferred: n + n/massShare + 1}, true},
		{"deleted at the limit", Stats{Files: n - n/massShare, Deleted: n / massShare}, false},
		{"deleted over the limit", Stats{Files: n - 400, Deleted: 400}, true},
		{"too few to count", Stats{Deleted: massMin - 1}, false},
	} {
		if err := tt.s.MassChange(); (err != nil) != tt.mass {
			t.Errorf("%s: %v, want mass change %v", tt.name, err, tt.mass)
		}
	}
}
