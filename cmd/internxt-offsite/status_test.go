package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

func TestStatus(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	c.Sets = []config.Set{{Name: "crit", Repo: "crit"}, {Name: "main", Repo: "crit"}, {Name: "new", Repo: "crit"}}
	t0 := time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC)
	for i, r := range []state.Report{
		{Action: "run", Start: t0, End: t0, Quota: &state.Quota{Used: 2 << 30, Limit: 10 << 30}, Verify: &state.VerifyReport{Unverified: 7}},
		{Action: "run", Start: t0.Add(time.Hour), End: t0.Add(15 * time.Hour), ExitCode: 3, Error: "set data: hook failed\ndrift: /x is not covered", Verify: &state.VerifyReport{Unverified: 4, Mismatches: 1}},
		{Action: "verify", Start: t0.Add(-time.Hour), End: t0.Add(-time.Hour)},
		// the seed's nested verify: starts after the run that ends last, with a count from before its uploads
		{Action: "verify", Start: t0.Add(time.Hour + time.Minute), End: t0.Add(time.Hour + 2*time.Minute), Verify: &state.VerifyReport{}},
	} {
		if _, err := state.WriteReport(base, &r); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(state.ReportDir(base), "torn.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for set, js := range map[string]string{"crit": `{"k":3,"n":3}`, "main": `{"k":1,"n":4,"orphan_bytes":1073741824}`} {
		if err := state.WriteFile(filepath.Join(base, "state", "seed", set+".json"), []byte(js)); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.WriteFile(filepath.Join(base, "state", "tripwire.json"), []byte(`{"block_deletes":true,"time":"2026-10-01T04:30:00Z","reasons":{"x":"repo crit: snapshot 1234 not made by this tool"}}`)); err != nil {
		t.Fatal(err)
	}
	// the seed's nested verify: finished at t0, recorded as started at the window end
	if err := schedule.Save(base, schedule.State{schedule.Verify: {LastStart: t0.Add(14 * time.Hour), LastFinish: t0}}); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := status(context.Background(), c, &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"backup       last never",
		"verify       last " + t0.Local().Format("2006-01-02 15:04") + ", exit 0 (OK), also counts for the runs due until " + t0.Add(14*time.Hour).Local().Format("2006-01-02 15:04") + "\n",
		"backup       2026-10-01", ", exit 3", // newest run report
		"exit 3 (finished, but with problems)\n    set data: hook failed\n    drift: /x is not covered\n", // and why
		"set crit       3 of 3 batches uploaded",
		"set main       1 of 4 batches uploaded",
		"set new        not started",
		"leftovers from interrupted uploads: about 1.0 GiB (total so far; prune frees it)",
		"quota: 2.0 of 10.0 GiB used (20%)", "the remote did not answer now: rclone about: ", // fallback to the newest report with quota, and why
		"repo crit      no reread yet",
		"unverified packs: 4", "(1 damaged)",
		"deletion check: deletes BLOCKED", "snapshot 1234 not made by this tool",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
}

// A read-back whose listing fails in one repo leaves no verify figures, so
// status keeps the last complete count and its date instead of 0.
func TestStatusAfterFailedReadBack(t *testing.T) {
	for name, act := range map[string]func(context.Context, *env) int{
		"run": func(ctx context.Context, e *env) int {
			x := &runState{env: e}
			_ = x.verify(ctx, e.c.Sets, false, true, false)
			return x.worst
		},
		"verify": verifyAction,
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"a": {Remote: "offsite/restic-a"}, "b": {Remote: "offsite/restic-b"}}
			c.Sets = []config.Set{{Name: "a", Repo: "a"}, {Name: "b", Repo: "b"}}
			// rclone lsjson of repo b fails; repo a reads back an empty repo
			for f, sh := range map[string]string{
				"rclone": "case \"$*\" in *restic-b*) echo 'directory not found' >&2; exit 3;; esac\necho '[]'\n",
				"restic": "exit 0\n",
			} {
				if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(base, "bin", f), []byte("#!/bin/sh\n"+sh), 0o755); err != nil { //nolint:gosec // test script
					t.Fatal(err)
				}
			}
			t0 := time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC)
			if _, err := state.WriteReport(base, &state.Report{Action: name, Start: t0, End: t0, Verify: &state.VerifyReport{Unverified: 7}}); err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			e := &env{c: c, remote: transport.NewRemote(c), w: &b, report: &state.Report{Action: name, Start: t0.Add(time.Hour), End: t0.Add(time.Hour)}}
			if code := act(context.Background(), e); code == exitcode.OK || e.report.Verify != nil {
				t.Fatalf("code %d, verify %+v; output:\n%s", code, e.report.Verify, b.String())
			}
			if _, err := state.WriteReport(base, e.report); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if err := status(context.Background(), c, &out); err != nil {
				t.Fatal(err)
			}
			if want := "unverified packs: 7 at " + t0.Local().Format("2006-01-02 15:04"); !strings.Contains(out.String(), want) {
				t.Errorf("status lacks %q:\n%s", want, out.String())
			}
		})
	}
}

// The verify of an empty repo (the seed's first run) records no data subset: it read nothing.
func TestVerifyEmptyRepo(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	for f, sh := range map[string]string{"rclone": "echo '[]'", "restic": "exit 0"} {
		if err := os.WriteFile(filepath.Join(base, "bin", f), []byte("#!/bin/sh\n"+sh+"\n"), 0o755); err != nil { //nolint:gosec // test script
			t.Fatal(err)
		}
	}
	var b strings.Builder
	code := verifyAction(context.Background(), &env{c: c, w: &b, report: &state.Report{}})
	if code != exitcode.OK || !strings.Contains(b.String(), "SKIP  repo main reread: the repo has no data yet") {
		t.Errorf("exit %d:\n%s", code, b.String())
	}
	if _, err := os.Stat(filepath.Join(state.Dir(base), "verify-subsets.tsv")); err == nil {
		t.Error("a subset was recorded for an empty repo")
	}
}

// The listing after a window cut renews only the unverified count: the run's
// read-back figures stay, and a failed listing warns without changing the exit code.
func TestVerifyRecount(t *testing.T) {
	id := strings.Repeat("ab", 32)
	prev := state.VerifyReport{ReadBack: 8, Mismatches: 1, Unverified: 5}
	for name, tt := range map[string]struct {
		rclone, line string
		want         state.VerifyReport
	}{
		"listed": {
			`echo '[{"Path":"ab/` + id + `","Size":1,"ModTime":"` + time.Now().UTC().Format(time.RFC3339) + `"}]'`,
			"OK    repo main read-back: 0 packs (0 bytes) and 0 index/snapshot files downloaded and intact, 1 packs unverified; out of time",
			state.VerifyReport{ReadBack: 8, Mismatches: 1, Unverified: 1},
		},
		"listing failed": {"echo 'connection refused' >&2; exit 1", "WARN  repo main read-back: list packs of main", prev},
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "bin", "rclone"), []byte("#!/bin/sh\n"+tt.rclone+"\n"), 0o755); err != nil { //nolint:gosec // test script
				t.Fatal(err)
			}
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
			c.Sets = []config.Set{{Name: "big", Repo: "main"}}
			c.Schedule.Run = "* * * * *" // the window ends 1 h before the next minute: always over, nothing is read
			var b strings.Builder
			v := prev
			x := &runState{env: &env{c: c, w: &b, report: &state.Report{Verify: &v}}}
			err := x.verify(context.Background(), c.Sets, true, false, true)
			if err != nil || *x.report.Verify != tt.want || x.worst != exitcode.OK || len(x.fails) > 0 || !strings.Contains(b.String(), tt.line) {
				t.Errorf("err %v, verify %+v, worst %d, fails %q; output:\n%s", err, *x.report.Verify, x.worst, x.fails, b.String())
			}
		})
	}
}

// status runs without the run lock: a pending ack is shown, never applied, so
// a concurrent audit's tripwire.json and last.json are left alone.
func TestStatusLeavesAckPending(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	t0 := time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC)
	files := map[string]string{
		"tripwire.json": `{"block_deletes":true,"time":"2026-10-01T04:30:00Z","reasons":{"x":"repo crit: snapshot 1234 not made by this tool"}}`,
		"last.json":     `{"used_bytes":1}`,
		"tripwire.ack":  "",
	}
	for f, s := range files {
		if err := state.WriteFile(filepath.Join(state.Dir(base), f), []byte(s)); err != nil {
			t.Fatal(err)
		}
	}
	ack := filepath.Join(state.Dir(base), "tripwire.ack")
	if err := os.Chtimes(ack, t0.Add(time.Hour), t0.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := status(context.Background(), c, &b); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"deletion check: deletes BLOCKED; your review is noted", "snapshot 1234 not made by this tool"} {
		if !strings.Contains(b.String(), want) {
			t.Errorf("status lacks %q:\n%s", want, b.String())
		}
	}
	for f, s := range files {
		if got, err := os.ReadFile(filepath.Join(state.Dir(base), f)); err != nil || string(got) != s {
			t.Errorf("status changed %s: %q, %v", f, got, err)
		}
	}
}

// noDisk puts first on PATH an lsblk that lists no device.
func noDisk(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "lsblk"), []byte("#!/bin/sh\necho '{\"blockdevices\":[]}'\n"), 0o755); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

// A remote config error hides only the remote part; the disk part reads disk.json and finds no disk.
func TestStatusDisk(t *testing.T) {
	noDisk(t)
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.RemoteErr = errors.New("repos: bad\nschedule: bad")
	c.Disk = &config.Disk{Label: "offline"}
	t0 := time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC)
	st := disk.State{
		LastStart: t0, LastFinish: t0.Add(time.Hour), LastResult: 3, LastError: "set photos: failed\nmore",
		Disks: map[string]disk.Record{"uuid-a": {LastCopy: t0, LastScrub: t0, Damaged: true}},
	}
	if err := st.Save(base); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := status(context.Background(), c, &b); err != nil {
		t.Fatal(err)
	}
	at := t0.Local().Format("2006-01-02 15:04")
	want := "remote: not shown, its config has errors:\n  repos: bad\n  schedule: bad\n" +
		"disk copy:\n  last " + at + ", 1h0m0s, exit 3 (finished, but with problems)\n    set photos: failed\n" +
		"  disk uuid-a: last clean copy " + at + ", last scrub " + at + ", which found damage\n  plugged in: none\n"
	if b.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", b.String(), want)
	}
}
