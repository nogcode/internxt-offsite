package disk

import (
	"path/filepath"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/robfig/cron/v3"
)

// State is state/disk.json: the last disk copy, and each disk seen.
type State struct {
	LastStart  time.Time         `json:"last_start"`
	LastFinish time.Time         `json:"last_finish"`
	LastResult int               `json:"last_result"` // exit code
	LastError  string            `json:"last_error,omitempty"`
	Cut        bool              `json:"cut,omitempty"`     // the last copy or its scrub was cut short: run-due goes on with it
	Retries    int               `json:"retries,omitempty"` // copies since the scheduled one that was cut
	Disks      map[string]Record `json:"disks,omitempty"`   // by filesystem UUID
}

// Record is what is known of one rotated disk.
type Record struct {
	LastCopy  time.Time `json:"last_copy"` // last clean copy
	LastScrub time.Time `json:"last_scrub"`
	Damaged   bool      `json:"damaged,omitempty"` // the last scrub found uncorrectable errors

	Sets      map[string]Part `json:"sets,omitempty"`      // by set name
	Accounts  map[string]Part `json:"accounts,omitempty"`  // by cloud account, as in the config
	Snapshots []string        `json:"snapshots,omitempty"` // dates, oldest first
	Free      int64           `json:"free,omitempty"`      // bytes, of Size
	Size      int64           `json:"size,omitempty"`
}

// Part is the last copy without errors of one set or cloud account to a disk.
type Part struct {
	Time  time.Time `json:"time"`
	Files int64     `json:"files"`
	Bytes int64     `json:"bytes"`
}

// WasCut reports whether the last copy was cut, also by a crash, which leaves it without a finish.
func (s State) WasCut() bool { return s.Cut || s.LastFinish.Before(s.LastStart) }

// OnlyScrubLeft reports whether the last copy is whole on the disk and only its scrub was cut, or still runs.
func (s State) OnlyScrubLeft() bool {
	return s.Cut && s.LastResult == exitcode.OK && !s.LastFinish.Before(s.LastStart)
}

// Due reports whether run-due copies at now: a time of the cron expression has
// passed since the last start, or the last copy was cut and has retries left.
func (s State) Due(expr string, now time.Time, maxRetries int) bool {
	return s.slotPassed(expr, now) || s.WasCut() && s.Retries < maxRetries
}

// Begin marks the start of a copy at now, counting it as a retry when it goes on with one that was cut.
func (s *State) Begin(expr string, now time.Time) {
	if s.WasCut() && !s.slotPassed(expr, now) {
		s.Retries++
	} else {
		s.Retries = 0
	}
	s.LastStart, s.LastError = now, ""
}

func (s State) slotPassed(expr string, now time.Time) bool {
	sched, err := cron.ParseStandard(expr) // "": only by hand
	return err == nil && !sched.Next(s.LastStart).After(now)
}

// ScrubDue reports whether the disk needs a scrub: monthly; while damaged,
// weekly, and at once when the copy is run by hand, which is how a repaired
// disk gets its clean scrub.
func (r Record) ScrubDue(now time.Time, byHand bool) bool {
	every := 30 * 24 * time.Hour
	if r.Damaged {
		every = 7 * 24 * time.Hour
	}
	return r.Damaged && byHand || now.Sub(r.LastScrub) > every
}

func statePath(baseDir string) string { return filepath.Join(state.Dir(baseDir), "disk.json") }

// ReadState reads state/disk.json; a missing file gives the zero State.
func ReadState(baseDir string) (State, error) {
	var s State
	err := state.Read(statePath(baseDir), &s)
	return s, err
}

// Save writes s to state/disk.json.
func (s State) Save(baseDir string) error { return state.Write(statePath(baseDir), s) }
