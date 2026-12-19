package disk

import (
	"path/filepath"
	"time"

	"github.com/nogcode/internxt-offsite/internal/state"
)

// State is state/disk.json: the last disk copy, and each disk seen.
type State struct {
	LastStart  time.Time         `json:"last_start"`
	LastFinish time.Time         `json:"last_finish"`
	LastResult int               `json:"last_result"` // exit code
	LastError  string            `json:"last_error,omitempty"`
	Disks      map[string]Record `json:"disks,omitempty"` // by filesystem UUID
}

// Record is what is known of one rotated disk.
type Record struct {
	LastCopy  time.Time `json:"last_copy"` // last clean copy
	LastScrub time.Time `json:"last_scrub"`
	Damaged   bool      `json:"damaged,omitempty"` // the last scrub found uncorrectable errors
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
