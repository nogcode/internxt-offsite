package disk

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

func TestFind(t *testing.T) {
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

// TestKeep is the retention table of the script this replaces.
func TestKeep(t *testing.T) {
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

func TestSnapshotPrune(t *testing.T) {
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
	day := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	must(t, Snapshot(ctx, mp, day))
	must(t, Snapshot(ctx, mp, day))
	out, err := exec.Command(btrfs, "property", "get", "-ts", filepath.Join(snap, "2026-12-01"), "ro").Output()
	if ms, _ := filepath.Glob(filepath.Join(snap, "*")); len(ms) != 1 || strings.TrimSpace(string(out)) != "ro=true" {
		t.Fatalf("snapshots %v, %s %v", ms, out, err)
	}
	for i := 1; i < 14; i++ {
		must(t, Snapshot(ctx, mp, day.AddDate(0, 0, i)))
	}
	if d, err := Prune(ctx, mp, 0, 0, 0); err == nil || d != nil {
		t.Fatalf("empty keep list: deleted %v, %v", d, err)
	}
	must(t, os.Mkdir(filepath.Join(snap, "2026-11-30"), 0o700)) // not a snapshot: left alone
	d, err := Prune(ctx, mp, 1, 0, 0)
	if err == nil || len(d) != maxPrune || d[0] != "2026-12-01" || d[9] != "2026-12-10" {
		t.Fatalf("first prune deleted %v, %v", d, err)
	}
	must(t, os.Remove(filepath.Join(snap, "2026-11-30")))
	if d, err := Prune(ctx, mp, 1, 0, 0); err != nil || !slices.Equal(d, []string{"2026-12-11"}) {
		t.Fatalf("second prune deleted %v, %v; want only down to %d", d, err, minSnapshots)
	}
}

func TestRsync(t *testing.T) {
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
	fake(t, "rsync", "exit 24") // files vanished while copying
	must(t, func() error { _, err := Rsync(ctx, src, dst, nil, false); return err }())
	fake(t, "rsync", "echo boom >&2; exit 23")
	if _, err := Rsync(ctx, src, dst, nil, false); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("exit 23: %v", err)
	}
}

func TestScrubDue(t *testing.T) {
	now := time.Now()
	r := Record{LastScrub: now.Add(-time.Hour), Damaged: true}
	if r.ScrubDue(now, false) || !r.ScrubDue(now, true) {
		t.Error("a damaged disk is scrubbed again at once by hand, and not by run-due")
	}
	if r.Damaged = false; r.ScrubDue(now, true) {
		t.Error("a clean disk scrubbed an hour ago is scrubbed again")
	}
}

func TestMassChange(t *testing.T) {
	for _, c := range []struct {
		s    Stats
		mass bool
	}{
		{Stats{Files: 1000, Created: 1000, Transferred: 1000}, false}, // first copy
		{Stats{Files: 1000, Transferred: 250}, false},                 // a quarter exactly
		{Stats{Files: 1000, Transferred: 251}, true},
		{Stats{Files: 600, Deleted: 400}, true},
		{Stats{Files: 10, Deleted: 99}, false},                      // under 100
		{Stats{Files: 1000, Created: 300, Transferred: 300}, false}, // only new files
	} {
		if err := c.s.MassChange(); (err != nil) != c.mass {
			t.Errorf("%+v: %v, want mass change %v", c.s, err, c.mass)
		}
	}
}
