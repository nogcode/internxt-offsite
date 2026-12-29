package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

const (
	progressEvery = time.Minute      // between writes of the file
	progressSpan  = 10 * time.Minute // the rate averages about this long
)

// progress is state/progress.json: what the action under way is doing, for
// status, which takes no lock. The file is removed when the action ends.
type progress struct {
	Action  string    `json:"action"`
	PID     int       `json:"pid"`
	Start   time.Time `json:"start"`
	Step    string    `json:"step,omitempty"`
	Done    int64     `json:"done_bytes"`
	Total   int64     `json:"total_bytes"` // 0: the step has no figures
	Rate    float64   `json:"bytes_per_sec"`
	Updated time.Time `json:"updated"`
}

func progressPath(base string) string { return filepath.Join(state.Dir(base), "progress.json") }

// saveProgress writes the file, or removes it when no action is under way. It
// only feeds the display, so a failure must not cost the backup.
func (e *env) saveProgress() {
	if e.prog.Action == "" {
		_ = os.Remove(progressPath(e.c.General.BaseDir))
		return
	}
	_ = state.Write(progressPath(e.c.General.BaseDir), e.prog)
}

// step names what the action does now; the func it returns takes the step's bytes so far.
func (e *env) step(name string) func(done, total int64) {
	if e.prog.Action == "" { // outside a session
		return func(int64, int64) {}
	}
	p := &e.prog
	p.Step, p.Done, p.Total, p.Rate, p.Updated = name, 0, 0, 0, time.Now()
	e.saveProgress()
	return func(done, total int64) {
		now := time.Now()
		d := now.Sub(p.Updated)
		if d < progressEvery {
			return
		}
		rate := float64(done-p.Done) / d.Seconds()
		if p.Rate > 0 {
			rate = p.Rate + min(1, d.Seconds()/progressSpan.Seconds())*(rate-p.Rate)
		}
		p.Done, p.Total, p.Rate, p.Updated = done, total, rate, now
		e.saveProgress()
	}
}

// running describes the action under way, e.g. "backup since 2026-12-16 04:30",
// and its current step; both are "" when nothing runs.
// shortcut: a killed run's PID may belong to another process after a reboot; compare start times if that ever misleads.
func running(base string) (action, step string, err error) {
	var p progress
	if err := state.Read(progressPath(base), &p); err != nil {
		return "", "", err
	}
	if p.PID <= 0 || errors.Is(syscall.Kill(p.PID, 0), syscall.ESRCH) {
		return "", "", nil
	}
	action = label(p.Action) + " since " + when(p.Start)
	if p.Step == "" {
		return action, "", nil
	}
	line := p.Step
	if p.Total > 0 {
		line += fmt.Sprintf(": %d%% of %s, %.1f MB/s", percent(p.Done, p.Total), transport.Size(p.Total), p.Rate/1e6)
		if left := p.Total - p.Done; p.Rate > 0 && left > 0 {
			line += ", done about " + when(p.Updated.Add(time.Duration(float64(left)/p.Rate*float64(time.Second))))
		}
	}
	return action, fmt.Sprintf("%s (at %s)", line, when(p.Updated)), nil
}

// runningDisk is running for the disk copy, which keeps no progress: its lock and its state tell.
func runningDisk(ctx context.Context, base string) (st disk.State, action, step string, err error) {
	if st, err = disk.ReadState(base); err != nil {
		return st, "", "", err
	}
	l, err := schedule.Hold(ctx, base, "disk", 0)
	switch {
	case err == nil:
		return st, "", "", l.Close()
	case !errors.Is(err, schedule.ErrBusy):
		return st, "", "", err
	case !st.WasCut(): // a dry run, or the seconds before and after a copy
		return st, "disk copy", "", nil
	case st.OnlyScrubLeft():
		step = "the copy is done, now the scrub: reading the whole disk to check it"
	}
	return st, "disk copy since " + when(st.LastStart), step, nil
}

// label is the name people see for an action; state and reports keep the stored ones.
func label(action string) string {
	switch action {
	case schedule.Run:
		return "backup"
	case "drill":
		return "restore-test"
	}
	return action
}

// when prints a time for the operator.
func when(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// acquire takes the run lock; when another task holds it, the error says which one.
func acquire(base string) (*schedule.Lock, error) {
	lock, err := schedule.Acquire(base)
	if exitcode.Code(err) != exitcode.Locked {
		return lock, err
	}
	action, step, perr := running(base)
	if perr != nil || action == "" { // restore and escrow keep no progress
		return nil, err
	}
	if step != "" {
		step = "\n  now: " + step
	}
	return nil, &exitcode.Error{Code: exitcode.Locked, Err: fmt.Errorf(
		"another task is still running, so this one did nothing: %s%s\n  try again when it ends; \"status\" shows its progress", action, step)}
}
