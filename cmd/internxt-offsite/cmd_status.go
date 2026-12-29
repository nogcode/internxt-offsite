package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
	"github.com/nogcode/internxt-offsite/internal/tripwire"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

// quotaTimeout bounds the one live probe; status must answer when the remote is down.
const quotaTimeout = 30 * time.Second

func cmdStatus(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: status")
	}
	if _, err := os.Stat(c.General.BaseDir); err != nil { //nolint:gosec // base_dir from the validated config
		return fmt.Errorf("status: base_dir: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), quotaTimeout)
	defer cancel()
	return status(ctx, c, os.Stdout)
}

// status prints local state only, plus the live quota (rclone about) and
// the disk plugged in. It names sets and repos but never secrets or URLs.
// A config error of one part is printed in place of that part.
func status(ctx context.Context, c *config.Config, w io.Writer) error {
	var err error
	if c.RemoteErr != nil {
		configLines(w, "remote", c.RemoteErr)
	} else {
		err = statusRemote(ctx, c, w)
	}
	return errors.Join(err, statusDisk(ctx, c, w))
}

func configLines(w io.Writer, part string, err error) {
	fmt.Fprintf(w, "%s: not shown, its config has errors:\n", part)
	for l := range strings.SplitSeq(err.Error(), "\n") {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// statusDisk prints the disk copy: whether it runs, its last result, each
// disk seen and the one plugged in now. Nothing without [disk].
func statusDisk(ctx context.Context, c *config.Config, w io.Writer) error {
	if c.DiskErr != nil {
		configLines(w, "disk copy", c.DiskErr)
		return nil
	}
	if c.Disk == nil {
		return nil
	}
	base := c.General.BaseDir
	st, err := disk.ReadState(base)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "disk copy:")
	l, err := schedule.Hold(ctx, base, "disk", 0)
	busy := errors.Is(err, schedule.ErrBusy)
	switch {
	case busy:
		fmt.Fprintln(w, "  running now")
	case err != nil:
		return err
	default:
		_ = l.Close()
	}
	line := "  last " + when(st.LastStart)
	switch {
	case st.LastStart.IsZero():
	case busy && st.Cut && !st.LastFinish.Before(st.LastStart): // saved so before the scrub, in case of a crash
		line = "  started " + when(st.LastStart) + ": the copy is done, reading the whole disk to check it"
	case busy && st.WasCut(): // the copy that runs now, not one that was cut
		line = "  started " + when(st.LastStart)
	case st.WasCut():
		line += ", not complete"
		if c.Disk.Schedule != "" && st.Retries < c.Schedule.MaxRetries {
			line += ": run-due goes on with it"
		}
	default:
		line += fmt.Sprintf(", %s, exit %d (%s)", st.LastFinish.Sub(st.LastStart).Round(time.Second), st.LastResult, exitcode.Text(st.LastResult))
	}
	fmt.Fprintln(w, line)
	if e, _, _ := strings.Cut(st.LastError, "\n"); e != "" {
		fmt.Fprintln(w, "   ", e)
	}
	for _, uuid := range slices.Sorted(maps.Keys(st.Disks)) {
		r := st.Disks[uuid]
		line := fmt.Sprintf("  disk %s: last clean copy %s, last scrub %s", c.Disk.Name(uuid), when(r.LastCopy), when(r.LastScrub))
		if r.Damaged {
			line += ", which found damage"
		}
		fmt.Fprintln(w, line)
		for _, s := range c.Disk.Sets {
			fmt.Fprintf(w, "    set %-20s %s\n", s, partText(r.Sets, s))
		}
		for _, a := range c.Disk.CloudAccounts {
			fmt.Fprintf(w, "    account %-16s %s\n", a, partText(r.Accounts, a))
		}
		if n := len(r.Snapshots); n > 0 {
			fmt.Fprintf(w, "    %d snapshots, %s to %s; %d%% of the disk free\n", n, r.Snapshots[0], r.Snapshots[n-1], r.Free)
		}
	}
	// its own limit: the quota probe above may have used up ctx's
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	switch dev, err := disk.Find(fctx, c.Disk.Label); {
	case errors.Is(err, disk.ErrNone):
		fmt.Fprintln(w, "  plugged in: none")
	case err != nil:
		fmt.Fprintln(w, "  plugged in: unknown:", firstLine(err))
	default:
		fmt.Fprintf(w, "  plugged in: disk %s (%s)\n", c.Disk.Name(dev.UUID), dev.Path)
	}
	return nil
}

// partText is what a disk holds of a set or account. A copy made before the
// tool kept this, or none, leaves nothing to show.
func partText(parts map[string]disk.Part, name string) string {
	p, ok := parts[name]
	if !ok {
		return "no details yet: the next copy to this disk records them"
	}
	return fmt.Sprintf("copied %s, %d files, %s", when(p.Time), p.Files, size(p.Bytes))
}

func statusRemote(ctx context.Context, c *config.Config, w io.Writer) error {
	base := c.General.BaseDir
	now := time.Now()
	action, step, err := running(base)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "running:", cmp.Or(action, "nothing"))
	if step != "" {
		fmt.Fprintln(w, " ", step)
	}
	st, err := schedule.Load(base)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "schedule:")
	for _, a := range []string{schedule.Run, schedule.Verify, schedule.Maintenance} {
		s := st[a]
		line := fmt.Sprintf("  %-12s last %s", label(a), when(s.LastStart))
		switch {
		case s.LastStart.IsZero():
		case s.LastFinish.IsZero(): // it runs now, or it was cut
			line += ", not finished"
		case s.LastFinish.Before(s.LastStart): // the seed's nested verify is recorded as started at the window end
			line = fmt.Sprintf("  %-12s last %s, exit %d (%s), also counts for the runs due until %s", label(a), when(s.LastFinish), s.LastResult, exitcode.Text(s.LastResult), when(s.LastStart))
		default:
			line += fmt.Sprintf(", %s, exit %d (%s)", s.LastFinish.Sub(s.LastStart).Round(time.Second), s.LastResult, exitcode.Text(s.LastResult))
		}
		if !s.NextRetry.IsZero() && !s.LastFinish.IsZero() {
			line += fmt.Sprintf(", retry at %s with %d connection(s)", when(s.NextRetry), s.RetryConnections)
		}
		fmt.Fprintln(w, line)
	}

	reports, err := latestReports(base)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "last runs:")
	for _, a := range slices.Sorted(maps.Keys(reports.byAction)) {
		r := reports.byAction[a]
		fmt.Fprintf(w, "  %-12s %s, exit %d (%s)\n", label(a), when(r.End), r.ExitCode, exitcode.Text(r.ExitCode))
		if r.ExitCode != 0 && r.Error != "" { // a scheduled tick's FAIL lines live only here
			for l := range strings.SplitSeq(r.Error, "\n") {
				fmt.Fprintf(w, "    %s\n", l)
			}
		}
	}

	fmt.Fprintln(w, "initial backup:")
	store := seed.Store{BaseDir: base}
	var orphans int64
	for _, s := range c.RemoteSets() {
		ss, err := store.State(s.Name)
		if err != nil {
			return err
		}
		orphans += ss.OrphanBytes
		if ss.N == 0 {
			fmt.Fprintf(w, "  set %-10s not started\n", s.Name)
		} else {
			fmt.Fprintf(w, "  set %-10s %d of %d batches uploaded\n", s.Name, ss.K, ss.N)
		}
	}
	fmt.Fprintf(w, "  leftovers from interrupted uploads: about %.1f GiB (total so far; prune frees it)\n", transport.GiB(orphans))

	// shortcut: quota from a live rclone about or the newest report; add a cached probe if status must work offline with fresh numbers.
	u, err := newRemote(c).Usage(ctx)
	if err == nil {
		fmt.Fprintf(w, "quota: %.1f of %.1f GiB used (%d%%)\n", transport.GiB(u.Used), transport.GiB(u.Limit), percent(u.Used, u.Limit))
	} else {
		if q := reports.quota; q != nil {
			fmt.Fprintf(w, "quota: %.1f of %.1f GiB used (%d%%) at %s; the remote did not answer now: %s\n", transport.GiB(q.Quota.Used), transport.GiB(q.Quota.Limit), percent(q.Quota.Used, q.Quota.Limit), when(q.End), firstLine(err))
		} else {
			fmt.Fprintf(w, "quota: unknown; no report has it and the remote did not answer: %s\n", firstLine(err))
		}
	}

	fmt.Fprintln(w, "verify:")
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		r, err := verify.New(c, name)
		if err != nil {
			return err
		}
		weeks, err := r.CoverageWeeks(now)
		if err != nil {
			return err
		}
		if weeks < 0 {
			fmt.Fprintf(w, "  repo %-9s no reread yet\n", name)
			continue
		}
		fmt.Fprintf(w, "  repo %-9s oldest reread: %d weeks (limit %d)\n", name, weeks, r.T())
	}
	if v := reports.verify; v != nil {
		fmt.Fprintf(w, "  unverified packs: %d at %s (%d damaged)\n", v.Verify.Unverified, when(v.End), v.Verify.Mismatches)
	} else {
		fmt.Fprintln(w, "  unverified packs: unknown, no read-back yet")
	}

	if blocked, reasons, pending := tripwire.Peek(base); blocked {
		if pending {
			fmt.Fprintln(w, "deletion check: deletes BLOCKED; your review is noted: the next backup unblocks them if it finds nothing new")
		} else {
			fmt.Fprintf(w, "deletion check: deletes BLOCKED, needs your review: find out why, then run: touch %s\n", filepath.Join(state.Dir(base), "tripwire.ack"))
		}
		for _, r := range reasons {
			fmt.Fprintf(w, "  %s\n", r)
		}
	} else {
		fmt.Fprintln(w, "deletion check: deletes allowed")
	}
	return nil
}

// reportSummary holds the newest report per action, the newest with quota data and the last to end with verify data.
type reportSummary struct {
	byAction      map[string]*state.Report
	quota, verify *state.Report
}

// latestReports reads logs/runs newest first; an unreadable report is skipped.
func latestReports(base string) (reportSummary, error) {
	s := reportSummary{byAction: map[string]*state.Report{}}
	entries, err := os.ReadDir(state.ReportDir(base))
	if os.IsNotExist(err) {
		return s, nil
	}
	if err != nil {
		return s, fmt.Errorf("status: reports: %w", err)
	}
	for _, e := range slices.Backward(entries) { // names sort by start time
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(state.ReportDir(base), e.Name())) //nolint:gosec // entry of the report dir
		if err != nil {
			continue
		}
		r := &state.Report{}
		if json.Unmarshal(b, r) != nil {
			continue
		}
		if _, ok := s.byAction[r.Action]; !ok {
			s.byAction[r.Action] = r
		}
		if s.quota == nil && r.Quota != nil {
			s.quota = r
		}
		// by end, not start: the seed's nested verify starts after its run but ends hours before it
		if r.Verify != nil && (s.verify == nil || r.End.After(s.verify.End)) {
			s.verify = r
		}
	}
	return s, nil
}
