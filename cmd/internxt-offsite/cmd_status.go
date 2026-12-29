package main

import (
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
)

func cmdStatus(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: status")
	}
	if _, err := os.Stat(c.General.BaseDir); err != nil { //nolint:gosec // base_dir from the validated config
		return fmt.Errorf("status: base_dir: %w", err)
	}
	return status(context.Background(), c, os.Stdout)
}

// status prints what the tasks recorded and the disk plugged in; it never asks the
// remote, which may be slow or down. It names sets and repos but never secrets or URLs.
// A config error of one part is printed in place of that part. A check with nothing to
// tell prints nothing.
func status(ctx context.Context, c *config.Config, w io.Writer) error {
	base := c.General.BaseDir
	action, step, err := running(base)
	var st disk.State
	var copying, copyStep string
	var diskErr error
	if c.Disk != nil {
		st, copying, copyStep, diskErr = runningDisk(ctx, base)
	}
	for _, r := range [][2]string{{action, step}, {copying, copyStep}} {
		if r[0] != "" {
			fmt.Fprintln(w, "running:", r[0])
		}
		if r[1] != "" {
			fmt.Fprintln(w, " ", r[1])
		}
	}
	if action+copying == "" && errors.Join(err, diskErr) == nil {
		fmt.Fprintln(w, "running: nothing")
	}
	if c.RemoteErr != nil {
		configLines(w, "remote", c.RemoteErr)
	} else if err == nil {
		err = statusRemote(c, w, action != "")
	}
	if diskErr == nil { // an unreadable state of one copy does not hide the other
		statusDisk(ctx, c, w, st, copying != "")
	}
	return errors.Join(err, diskErr)
}

func configLines(w io.Writer, part string, err error) {
	fmt.Fprintf(w, "%s: not shown, its config has errors:\n", part)
	for l := range strings.SplitSeq(err.Error(), "\n") {
		fmt.Fprintf(w, "  %s\n", l)
	}
}

// errorLines prints the FAIL lines a task recorded.
func errorLines(w io.Writer, errs string) {
	for l := range strings.Lines(errs) {
		fmt.Fprintf(w, "    %s\n", strings.TrimSuffix(l, "\n"))
	}
}

// result is how a task ended: OK, or its exit code, which the guide explains, in words.
func result(code int) string {
	if code == exitcode.OK {
		return "OK"
	}
	return fmt.Sprintf("exit %d (%s)", code, exitcode.Text(code))
}

// statusDisk prints the disk copy: its last result unless it runs, each disk
// seen and the one plugged in now. Nothing without [disk].
func statusDisk(ctx context.Context, c *config.Config, w io.Writer, st disk.State, runs bool) {
	if c.DiskErr != nil {
		configLines(w, "disk copy", c.DiskErr)
		return
	}
	if c.Disk == nil {
		return
	}
	fmt.Fprintln(w, "disk copy:")
	if !runs || !st.WasCut() { // what runs has no result yet
		line := "  last " + when(st.LastStart)
		switch {
		case st.LastStart.IsZero():
		case st.OnlyScrubLeft():
			line += ": the copy is done, its scrub was cut"
		case st.WasCut():
			line += ", cut before its end"
		default:
			line += fmt.Sprintf(", %s, %s", st.LastFinish.Sub(st.LastStart).Round(time.Second), result(st.LastResult))
		}
		if st.WasCut() && c.Disk.Schedule != "" && st.Retries < c.Schedule.MaxRetries {
			line += "; run-due goes on with it"
		}
		fmt.Fprintln(w, line)
		errorLines(w, st.LastError)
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
			fmt.Fprintf(w, "    %d snapshots, %s to %s; %s of %s free\n", n, r.Snapshots[0], r.Snapshots[n-1], transport.Size(r.Free), transport.Size(r.Size))
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch dev, err := disk.Find(ctx, c.Disk.Label); {
	case errors.Is(err, disk.ErrNone) && c.Disk.Schedule != "" && st.Due(c.Disk.Schedule, time.Now(), c.Schedule.MaxRetries):
		fmt.Fprintln(w, "  plugged in: none; a copy is due and starts when a disk is plugged in")
	case errors.Is(err, disk.ErrNone):
		fmt.Fprintln(w, "  plugged in: none")
	case err != nil:
		fmt.Fprintln(w, "  plugged in: unknown:", firstLine(err))
	default:
		fmt.Fprintf(w, "  plugged in: disk %s (%s)\n", c.Disk.Name(dev.UUID), dev.Path)
	}
}

// partText is what a disk holds of a set or account.
func partText(parts map[string]disk.Part, name string) string {
	p, ok := parts[name]
	if !ok {
		return "no details recorded yet"
	}
	return fmt.Sprintf("copied %s, %d files, %s", when(p.Time), p.Files, transport.Size(p.Bytes))
}

func statusRemote(c *config.Config, w io.Writer, runs bool) error {
	base := c.General.BaseDir
	st, err := schedule.Load(base)
	if err != nil {
		return err
	}
	reports, err := latestReports(base)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "last runs:")
	for i, a := range []string{schedule.Run, schedule.Verify, schedule.Maintenance, "forget", "prune", "drill"} {
		r, s, m := reports.byAction[a], st[a], reports.byAction[schedule.Maintenance]
		if i > 2 && (r.End.IsZero() || m.ExitCode == exitcode.OK && m.End.After(r.End)) {
			continue // by hand, or never: a good maintenance has done the same since
		}
		line := fmt.Sprintf("  %-12s %s", label(a), when(r.Start))
		if !r.End.IsZero() {
			line += fmt.Sprintf(", %s, %s", r.End.Sub(r.Start).Round(time.Second), result(r.ExitCode))
		}
		switch {
		case runs: // the lines above say what
		case s.LastFinish.IsZero() && s.LastStart.After(r.End): // a crash or a power cut leaves no report
			line += fmt.Sprintf("; the one of %s was cut", when(s.LastStart))
		case !s.LastFinish.IsZero() && s.LastResult != exitcode.OK && r.Start.After(s.LastFinish): // r was by hand, maybe of some sets only
			line += fmt.Sprintf("; the scheduled one of %s: %s", when(s.LastStart), result(s.LastResult))
		}
		if !runs && s.NextRetry.After(time.Now()) {
			line += "; run-due tries again at " + when(s.NextRetry)
		} else if !runs && !s.NextRetry.IsZero() {
			line += "; run-due tries again"
		}
		fmt.Fprintln(w, line)
		errorLines(w, r.Error)
	}

	store := seed.Store{BaseDir: base}
	for _, s := range c.RemoteSets() {
		ss, err := store.State(s.Name)
		if err != nil {
			return err
		}
		switch {
		case ss.N == 0:
			fmt.Fprintf(w, "initial backup of set %s: not started\n", s.Name)
		case ss.K < ss.N:
			fmt.Fprintf(w, "initial backup of set %s: %d of %d batches uploaded\n", s.Name, ss.K, ss.N)
		}
	}
	if r := reports.verify; r != nil && r.Verify.Unverified > 0 {
		fmt.Fprintf(w, "unverified packs: %d at %s\n", r.Verify.Unverified, when(r.End))
	}
	if r := reports.quota; r != nil {
		fmt.Fprintf(w, "quota: %s of %s used (%d%%) at %s\n", transport.Size(r.Quota.Used), transport.Size(r.Quota.Limit), percent(r.Quota.Used, r.Quota.Limit), when(r.Start)) // asked before the uploads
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
	}
	return nil
}

// reportSummary holds the newest report per action, the newest with quota data and the last to end with verify data.
type reportSummary struct {
	byAction      map[string]state.Report
	quota, verify *state.Report
}

// latestReports reads logs/runs newest first; an unreadable report is skipped.
func latestReports(base string) (reportSummary, error) {
	s := reportSummary{byAction: map[string]state.Report{}}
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
			s.byAction[r.Action] = *r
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
