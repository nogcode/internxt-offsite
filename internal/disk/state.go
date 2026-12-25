package disk

import (
	"path/filepath"
	"time"

	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/robfig/cron/v3"
)

// State is state/disk.json: the last disk copy, and each disk seen.
type State struct {
	LastStart  time.Time         `json:"last_start"`
	LastFinish time.Time         `json:"last_finish"`
	LastResult int               `json:"last_result"` // exit code
	LastError  string            `json:"last_error,omitempty"`
	Cut        bool              `json:"cut,omitempty"`   // the last copy or its scrub was cut short: run-due goes on with it
	Tries      int               `json:"tries,omitempty"` // copies since the last one that was not cut
	Disks      map[string]Record `json:"disks,omitempty"` // by filesystem UUID
}

// Record is what is known of one rotated disk.
type Record struct {
	LastCopy  time.Time `json:"last_copy"` // last clean copy
	LastScrub time.Time `json:"last_scrub"`
	Damaged   bool      `json:"damaged,omitempty"` // the last scrub found uncorrectable errors
}

// maxTries is how many copies in a row run-due starts after a cut without
// waiting for the schedule: one that always takes the NAS down must not loop.
const maxTries = 4

// WasCut reports whether the last copy was cut, also by a crash, which leaves it without a finish.
func (s State) WasCut() bool { return s.Cut || s.LastFinish.Before(s.LastStart) }

// Due reports whether run-due copies at now: a time of sched has passed since
// the last start, or the last copy was cut and has tries left.
func (s State) Due(sched cron.Schedule, now time.Time) bool {
	return !sched.Next(s.LastStart).After(now) || s.WasCut() && s.Tries < maxTries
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
