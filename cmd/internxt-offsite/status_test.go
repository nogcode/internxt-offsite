package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/state"
)

var t0 = time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC)

// noDisk puts first on PATH an lsblk that lists no device.
func noDisk(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	script(t, dir, "lsblk", `echo '{"blockdevices":[]}'`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
}

func writeReports(t *testing.T, base string, rs ...state.Report) {
	t.Helper()
	for _, r := range rs {
		_, err := state.WriteReport(base, &r)
		mustDo(t, err)
	}
}

// status works with the remote down and, as it takes no lock, only reads: a
// pending ack of the deletion check is left for the next audit.
func TestStatusShowsTheStateAndChangesNothing(t *testing.T) {
	c := testConfig(t, "crit", "photos")
	base := c.General.BaseDir
	writeReports(t, base, state.Report{
		Action: "run", Start: t0, End: t0, ExitCode: exitcode.Partial, Error: "hook-failed\nfolder-uncovered",
		Quota: &state.Quota{Used: 57, Limit: 100}, Verify: &state.VerifyReport{Unverified: 4217},
	})
	for f, s := range map[string]string{
		"seed/photos.json": `{"k":17,"n":43}`,
		"tripwire.json":    `{"block_deletes":true,"time":"2026-10-01T04:30:00Z","reasons":{"x":"snapshot 5ca1ab1e"}}`,
		"last.json":        `{"used_bytes":1}`,
		"tripwire.ack":     "",
	} {
		mustDo(t, state.WriteFile(filepath.Join(state.Dir(base), f), []byte(s)))
	}
	mustDo(t, os.Chtimes(filepath.Join(state.Dir(base), "tripwire.ack"), t0.Add(time.Hour), t0.Add(time.Hour)))
	before := tree(t, base)
	var b bytes.Buffer
	mustDo(t, status(context.Background(), c, &b))
	out := strings.ReplaceAll(b.String(), base, "") // a temp dir has digits too
	for _, want := range []string{"crit", "photos", "17", "43", "hook-failed", "folder-uncovered", "57", "4217", "5ca1ab1e"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	if !maps.Equal(before, tree(t, base)) {
		t.Error("status changed base_dir")
	}
}

// A config error of one copy is shown and hides only that copy.
func TestStatusShowsThePartWithoutErrors(t *testing.T) {
	noDisk(t)
	bad := errors.New("first\nsecond")
	for name, tt := range map[string]struct {
		remoteErr, diskErr error
		want               []string
		hidden             string
	}{
		"remote": {bad, nil, []string{"first", "second", "shelf", "docs", "4321", "acct:", "rsync-failed", "still-mounted"}, "photos"},
		"disk":   {nil, bad, []string{"first", "second", "photos"}, "shelf"},
	} {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, "photos")
			c.RemoteErr, c.DiskErr, c.Disk = tt.remoteErr, tt.diskErr, &config.Disk{Label: "offline", Sets: []string{"docs"}, CloudAccounts: []string{"acct:"}, Names: map[string]string{"uuid-a": "shelf"}}
			mustDo(t, disk.State{
				LastStart: t0, LastFinish: t0.Add(time.Hour), LastResult: exitcode.Partial, LastError: "rsync-failed\nstill-mounted",
				Disks: map[string]disk.Record{"uuid-a": {LastCopy: t0, Sets: map[string]disk.Part{"docs": {Time: t0, Files: 4321}}}},
			}.Save(c.General.BaseDir))
			var b bytes.Buffer
			mustDo(t, status(context.Background(), c, &b))
			for _, want := range tt.want {
				if !strings.Contains(b.String(), want) {
					t.Errorf("status lacks %q:\n%s", want, b.String())
				}
			}
			if strings.Contains(b.String(), tt.hidden) {
				t.Errorf("status shows %q:\n%s", tt.hidden, b.String())
			}
		})
	}
}

// status tells a disk copy that runs from one that was cut, and its look at the
// lock does not make a copy that starts at that moment skip.
func TestStatusAndARunningDiskCopy(t *testing.T) {
	dir := t.TempDir()
	script(t, dir, "lsblk", `echo '{"blockdevices":[{"name":"/dev/sdz1","label":"offline","uuid":"u1","type":"part","pkname":"/dev/sdz"}]}'`)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	c := testConfig(t)
	c.Disk = &config.Disk{Label: "offline", Schedule: "0 1 * * *"}
	base := c.General.BaseDir
	out := func(st disk.State) string {
		mustDo(t, st.Save(base))
		var b bytes.Buffer
		mustDo(t, status(t.Context(), c, &b))
		return b.String()
	}
	states := []disk.State{
		{LastStart: t0}, // started and not finished
		{LastStart: t0, LastFinish: t0.Add(time.Minute), Cut: true}, // copied, its scrub not finished
	}
	var cuts []string
	for _, st := range states {
		cuts = append(cuts, out(st))
		if !strings.Contains(cuts[len(cuts)-1], when(t0)) {
			t.Fatalf("status lacks the start of the copy:\n%s", cuts)
		}
	}
	synctest.Test(t, func(t *testing.T) { // its clock is fake
		l, err := schedule.Hold(t.Context(), base, "disk", 0)
		mustDo(t, err)
		for i, st := range states {
			running := out(st)
			for line := range strings.Lines(cuts[i]) {
				if strings.Contains(line, when(t0)) && strings.Contains(running, line) {
					t.Errorf("a running copy is shown as one that was cut: %q", line)
				}
			}
		}
		time.AfterFunc(time.Millisecond, func() { _ = l.Close() }) // as status lets go of it
		_, started, err := findAndLock(t.Context(), c)
		if err != nil {
			t.Fatalf("a copy that starts while the lock is looked at: %v", err)
		}
		_ = started.Close()
	})
}

// The last report does not hide a scheduled run that failed before it or was cut after it.
func TestStatusKeepsTheScheduledRunThatWentWrong(t *testing.T) {
	noDisk(t)
	const hour = time.Hour
	for name, tt := range map[string]struct {
		last   time.Time // start of the last run with a report
		sched  schedule.ActionState
		failed bool
	}{
		"failed": {t0.Add(2 * hour), schedule.ActionState{LastStart: t0, LastFinish: t0.Add(hour), LastResult: exitcode.Partial}, true},
		// not finished: the result is still the one of an older run
		"cut without a report": {t0.Add(-24 * hour), schedule.ActionState{LastStart: t0, LastResult: exitcode.Partial}, false},
		"stopped by a signal":  {t0.Add(time.Second), schedule.ActionState{LastStart: t0, LastResult: exitcode.Partial}, false},
	} {
		c := testConfig(t, "photos")
		writeReports(t, c.General.BaseDir, state.Report{Action: schedule.Run, Start: tt.last, End: tt.last.Add(hour)})
		mustDo(t, schedule.Save(c.General.BaseDir, schedule.State{schedule.Run: tt.sched}))
		var b bytes.Buffer
		mustDo(t, status(t.Context(), c, &b))
		out := b.String()
		if !strings.Contains(out, when(tt.last)) || !strings.Contains(out, when(t0)) || strings.Contains(out, result(exitcode.Partial)) != tt.failed {
			t.Errorf("%s:\n%s", name, out)
		}
	}
}

func TestLatestReports(t *testing.T) {
	base := t.TempDir()
	writeReports(
		t, base,
		state.Report{Action: "run", Start: t0, End: t0, Quota: &state.Quota{Used: 2}, Verify: &state.VerifyReport{Unverified: 7}},
		state.Report{Action: "run", Start: t0.Add(time.Hour), End: t0.Add(15 * time.Hour), ExitCode: exitcode.Partial, Verify: &state.VerifyReport{Unverified: 4}},
		// the seed's nested verify: starts after the run that ends last, with a count from before its uploads
		state.Report{Action: "verify", Start: t0.Add(2 * time.Hour), End: t0.Add(3 * time.Hour), Verify: &state.VerifyReport{}},
	)
	mustDo(t, os.WriteFile(filepath.Join(state.ReportDir(base), "torn.json"), []byte("{"), 0o600))
	s, err := latestReports(base)
	if err != nil || len(s.byAction) != 2 || s.byAction["run"].ExitCode != exitcode.Partial || s.quota.Quota.Used != 2 || s.verify.Verify.Unverified != 4 {
		t.Errorf("%+v, %v", s, err)
	}
}

// A read-back whose listing fails in one repo reports no verify figures, so
// the last complete count stays the latest instead of a partial one.
func TestFailedReadBackKeepsTheLastCount(t *testing.T) {
	for name, act := range map[string]func(context.Context, *env) int{
		"run": func(ctx context.Context, e *env) int {
			x := &runState{env: e}
			_ = x.verify(ctx, e.c.Sets, false, true, false)
			return x.worst
		},
		"verify": verifyAction,
	} {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t)
			base := c.General.BaseDir
			c.Repos = map[string]config.Repo{"a": {Remote: "offsite/restic-a"}, "b": {Remote: "offsite/restic-b"}}
			c.Sets = []config.Set{{Name: "a", Repo: "a"}, {Name: "b", Repo: "b"}}
			remote := fakeRemote(t, c, `case "$*" in *restic-b*) echo 'directory not found' >&2; exit 3;; esac; echo '[]'`)
			script(t, filepath.Join(base, "bin"), "restic", ":")
			writeReports(t, base, state.Report{Action: name, Start: t0, End: t0, Verify: &state.VerifyReport{Unverified: 7}})
			e := &env{c: c, remote: remote, w: io.Discard, report: &state.Report{Action: name, Start: t0.Add(time.Hour), End: t0.Add(time.Hour)}}
			if code := act(context.Background(), e); code == exitcode.OK {
				t.Error("exit 0 with a repo not read back")
			}
			writeReports(t, base, *e.report)
			if s, err := latestReports(base); err != nil || s.verify.Verify.Unverified != 7 {
				t.Errorf("latest count %+v, %v", s.verify, err)
			}
		})
	}
}

// The verify of an empty repo (the seed's first run) records no data subset: it read nothing.
func TestVerifyEmptyRepo(t *testing.T) {
	c := testConfig(t)
	base := c.General.BaseDir
	e := &env{c: c, remote: fakeRemote(t, c, "echo '[]'"), w: io.Discard, report: &state.Report{}}
	script(t, filepath.Join(base, "bin"), "restic", ":")
	if code := verifyAction(context.Background(), e); code != exitcode.OK || e.report.Verify == nil || e.report.Verify.Subsets != 0 {
		t.Errorf("exit %d, report %+v", code, e.report)
	}
	if exists(filepath.Join(state.Dir(base), "verify-subsets.tsv")) {
		t.Error("a subset was recorded for an empty repo")
	}
}

// The listing after a window cut renews only the unverified count: the run's
// read-back figures stay, and a failed listing does not change the exit code.
func TestVerifyRecount(t *testing.T) {
	prev := state.VerifyReport{ReadBack: 8, Mismatches: 1, Unverified: 5}
	for name, tt := range map[string]struct {
		rclone         string
		wantUnverified int
	}{
		"listed": {
			`echo '[{"Path":"ab/` + strings.Repeat("ab", 32) + `","Size":1,"ModTime":"` + time.Now().UTC().Format(time.RFC3339) + `"}]'`, 1,
		},
		"listing failed": {networkDown, prev.Unverified},
	} {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, "big")
			c.Schedule.Run = "* * * * *" // the window ends 1 h before the next minute: always over, nothing is read
			v, want := prev, prev
			want.Unverified = tt.wantUnverified
			x := &runState{env: &env{c: c, remote: fakeRemote(t, c, tt.rclone), w: io.Discard, report: &state.Report{Verify: &v}}}
			err := x.verify(context.Background(), c.Sets, true, false, true)
			if err != nil || *x.report.Verify != want || x.worst != exitcode.OK || len(x.fails) > 0 {
				t.Errorf("err %v, verify %+v, worst %d, fails %q", err, *x.report.Verify, x.worst, x.fails)
			}
		})
	}
}
