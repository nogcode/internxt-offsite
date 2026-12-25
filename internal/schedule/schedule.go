// Package schedule decides what tick runs (cron slots with one collapsed
// catch-up, retries after aborts, the seed window) and holds the action locks.
package schedule

import (
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// Action names, also the keys of schedule.json. Due returns them in this priority order.
const (
	Run         = "run"
	Verify      = "verify"
	Maintenance = "maintenance"
)

const (
	retryDelay   = 30 * time.Minute
	windowMargin = time.Hour // seed tranches stop 1 h before the next run (04:30 -> 03:30)
	futureSlack  = 24 * time.Hour
)

// Action is one thing tick must run now.
type Action struct {
	Name        string
	Connections int  // rclone transfers for this attempt
	Retry       bool // a retry of the last attempt, not a new scheduled slot
}

// ActionState is the last attempt of an action and its pending retry.
type ActionState struct {
	LastStart        time.Time `json:"last_start,omitzero"`
	LastFinish       time.Time `json:"last_finish,omitzero"` // zero: it was cut, or it is running
	LastResult       int       `json:"last_result"`
	NextRetry        time.Time `json:"next_retry,omitzero"`
	RetryConnections int       `json:"retry_connections,omitzero"`
	Aborts           int       `json:"aborts,omitzero"` // starts since the scheduled one, which counts
	LockRetried      bool      `json:"lock_retried,omitzero"`
}

// State is <base_dir>/state/schedule.json, keyed by action name.
type State map[string]ActionState

// Path returns the schedule state file for base_dir.
func Path(baseDir string) string { return filepath.Join(state.Dir(baseDir), "schedule.json") }

// Load reads the schedule state; a missing file is an empty state.
func Load(baseDir string) (State, error) {
	st := State{}
	if err := state.Read(Path(baseDir), &st); err != nil {
		return nil, err
	}
	if st == nil { // the file held "null"
		st = State{}
	}
	return st, nil
}

// Save writes the schedule state atomically (0600).
func Save(baseDir string, st State) error { return state.Write(Path(baseDir), st) }

// Due returns the actions to run at now, in priority order run > verify >
// maintenance. Call it under the tick lock, run the actions one after the
// other and Record each. An action is due once when a scheduled slot passed
// since its last start (missed slots collapse into one catch-up), or when its
// retry time passed. Maintenance deletes: it is never due while seeding, and
// the first one waits for a slot after a backup, where the others start at once.
func Due(now time.Time, c *config.Config, st State, seeding bool) ([]Action, error) {
	var due []Action
	for _, a := range []struct{ name, key, expr string }{
		{Run, "backup", c.Schedule.Run},
		{Verify, "verify", c.Schedule.Verify},
		{Maintenance, "maintenance", c.Schedule.Maintenance},
	} {
		if a.name == Maintenance && seeding {
			continue
		}
		sched, err := cron.ParseStandard(a.expr)
		if err != nil {
			return nil, fmt.Errorf("schedule.%s: %w", a.key, err)
		}
		s := st[a.name]
		last := s.LastStart
		if a.name == Maintenance && last.IsZero() {
			if last = st[Run].LastStart; last.IsZero() {
				continue
			}
		}
		switch {
		case slotPassed(sched, last, now):
			due = append(due, Action{Name: a.name, Connections: c.Bandwidth.Connections})
		case !s.NextRetry.IsZero() && !now.Before(s.NextRetry):
			due = append(due, Action{Name: a.name, Connections: s.RetryConnections, Retry: true})
		}
	}
	return due, nil
}

// slotPassed reports whether a scheduled time lies in (last, now].
// shortcut: a slot inside a DST gap is skipped and one inside the repeated
// hour fires twice (robfig/cron); fine for the 04:30 default, revisit if a
// schedule between 02:00 and 03:00 local is ever needed.
func slotPassed(sched cron.Schedule, last, now time.Time) bool {
	// recorded under a clock far ahead: as never run, else nothing is due until then. Up to a day
	// ahead is kept: the seed run records its verify at the window end (≤ 23 h ahead).
	if last.After(now.Add(futureSlack)) {
		last = time.Time{}
	}
	n := sched.Next(last.In(now.Location())) // cron works in the time's zone; JSON decodes a fixed offset, wrong across DST
	return !n.IsZero() && !n.After(now)      // zero: the expression never fires
}

// Begin stores that a (from Due) starts, as it must read if nothing is stored
// after it because of a crash, a reboot or a signal: due again at once, until
// maxRetries retries of the slot.
func Begin(st State, a Action, start time.Time, maxRetries int) {
	s := st[a.Name]
	if !a.Retry { // a new slot gets a fresh retry budget
		s.Aborts, s.LockRetried = 0, false
	}
	s.Aborts++
	s.LastStart, s.LastFinish = start, time.Time{}
	s.NextRetry, s.RetryConnections = time.Time{}, 0
	if s.Aborts <= maxRetries {
		s.NextRetry, s.RetryConnections = start, a.Connections
	}
	st[a.Name] = s
}

// Record stores how the attempt of a from Begin ended and plans the retry:
// after exitcode.Transport, or when fatal (a set hit restic exit 1,
// which run reports as exitcode.Partial), one 30 min later with one connection
// less (min 1), until maxRetries in the slot; after exitcode.Locked one retry 30
// min later. Anything else, exitcode.Partial included, waits for the next slot.
func Record(st State, a Action, start, finish time.Time, code int, fatal bool, maxRetries int) {
	s := st[a.Name]
	s.LastStart, s.LastFinish, s.LastResult = start, finish, code
	s.NextRetry, s.RetryConnections = time.Time{}, 0
	switch {
	case code == exitcode.Transport || fatal:
		if s.Aborts <= maxRetries {
			s.NextRetry, s.RetryConnections = finish.Add(retryDelay), max(1, a.Connections-1)
		}
	case code == exitcode.Locked:
		if !s.LockRetried && s.Aborts <= maxRetries {
			s.LockRetried = true
			s.NextRetry, s.RetryConnections = finish.Add(retryDelay), a.Connections
		}
	}
	st[a.Name] = s
}

// WindowEnd is when a seed run started at now must stop admitting tranches:
// the next scheduled run minus 1 h. It may lie before now (window closed).
func WindowEnd(now time.Time, c *config.Config) (time.Time, error) {
	sched, err := cron.ParseStandard(c.Schedule.Run)
	if err != nil {
		return time.Time{}, fmt.Errorf("schedule.backup: %w", err)
	}
	n := sched.Next(now)
	if n.IsZero() {
		return time.Time{}, errors.New("schedule.backup: expression never fires")
	}
	return n.Add(-windowMargin), nil
}
