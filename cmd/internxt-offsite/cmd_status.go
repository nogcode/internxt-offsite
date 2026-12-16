package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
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

// status prints local state only, plus the live quota (rclone about).
// It names sets and repos but never secrets or URLs.
func status(ctx context.Context, c *config.Config, w io.Writer) error {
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
		case s.LastFinish.Before(s.LastStart): // the seed's nested verify is recorded as started at the window end
			line = fmt.Sprintf("  %-12s last %s, exit %d (%s), also counts for the runs due until %s", label(a), when(s.LastFinish), s.LastResult, exitcode.Text(s.LastResult), when(s.LastStart))
		default:
			line += fmt.Sprintf(", %s, exit %d (%s)", s.LastFinish.Sub(s.LastStart).Round(time.Second), s.LastResult, exitcode.Text(s.LastResult))
		}
		if !s.NextRetry.IsZero() {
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
	for _, s := range c.Sets {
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
