package seed

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// Snapshot tags: seed-partial until the last tranche lands, then seed-complete.
const (
	TagPartial  = "seed-partial"
	TagComplete = "seed-complete"
)

// DefaultRate is the upload rate assumed before any measurement or cap: 1 MB/s.
const DefaultRate = 1e6

// orphanWindow bounds the packs a cut backup loses: restic saves its index
// every 10 minutes, so only packs since the last save become orphans.
const orphanWindow = 10 * time.Minute

// ewmaAlpha weighs each new rate sample against the history.
const ewmaAlpha = 0.3

// Store keeps the seed files under <base_dir>/state/seed.
type Store struct{ BaseDir string }

// State is a set's seed progress, state/seed/<set>.json.
type State struct {
	K           int       `json:"k"`           // last tranche that completed with a snapshot
	N           int       `json:"n"`           // tranches in the plan; 0 until planned
	AddedBytes  int64     `json:"added_bytes"` // what tranche K+1 would add (Size)
	SizedAt     time.Time `json:"sized_at,omitzero"`
	OrphanBytes int64     `json:"orphan_bytes"` // estimated uploads lost to cut tranches, until the first prune
}

// Rate is the measured upload rate, state/seed-rate.json.
type Rate struct {
	BytesPerSec float64   `json:"bytes_per_sec"`
	Samples     int       `json:"samples"`
	Updated     time.Time `json:"updated"`
}

func (s Store) dir() string                 { return filepath.Join(state.Dir(s.BaseDir), "seed") }
func (s Store) statePath(set string) string { return filepath.Join(s.dir(), set+".json") }
func (s Store) planPath(set string) string  { return filepath.Join(s.dir(), set+".plan") }
func (s Store) ratePath() string            { return filepath.Join(state.Dir(s.BaseDir), "seed-rate.json") }

// State returns the set's seed state; the zero value before sizing or planning.
func (s Store) State(set string) (State, error) {
	var st State
	return st, state.Read(s.statePath(set), &st)
}

func (s Store) update(set string, fn func(*State) error) error {
	st, err := s.State(set)
	if err != nil {
		return err
	}
	if err := fn(&st); err != nil {
		return err
	}
	return state.Write(s.statePath(set), st)
}

// sizeFor is how long a measured size holds: the dry run reads the whole
// tranche, too much for every night that the quota refuses it.
const sizeFor = 7 * 24 * time.Hour

// Size returns what o, the backup of tranche K+1, would add: a restic dry run,
// whose result is kept for sizeFor or until the tranche lands.
func (s Store) Size(ctx context.Context, e *engine.Engine, set string, o engine.BackupOpts) (int64, error) {
	if st, err := s.State(set); err != nil || time.Since(st.SizedAt) < sizeFor {
		return st.AddedBytes, err
	}
	o.DryRun = true
	sum, err := e.Backup(ctx, o, nil)
	// exit 3 (unreadable files) still sizes: the tranche backups report those files again
	if err != nil && (exitcode.Code(err) != exitcode.Partial || sum == nil) {
		return 0, fmt.Errorf("batch size of set %s: %w", set, err)
	}
	if sum == nil {
		return 0, fmt.Errorf("batch size of set %s: restic printed no summary", set)
	}
	return sum.DataAdded, s.update(set, func(st *State) error {
		st.AddedBytes, st.SizedAt = sum.DataAdded, time.Now().UTC()
		return nil
	})
}

// Plan returns the set's stored plan, or builds one for paths with tranches
// of target at rate bytes/s, stores it and records N. A stored plan for other
// paths is an error: restic would not find the parent snapshot anyway.
func (s Store) Plan(ctx context.Context, set string, paths []string, target time.Duration, rate float64) (*Plan, error) {
	var p Plan
	if err := state.Read(s.planPath(set), &p); err != nil {
		return nil, err
	}
	if p.Tranches != nil {
		if err := s.stale(set, p, paths); err != nil {
			return nil, err
		}
		// a crash between writing the plan and recording N would otherwise make every Commit fail
		return &p, s.update(set, func(st *State) error { st.N = p.N(); return nil })
	}
	np, err := Build(ctx, paths, int64(math.Max(target.Seconds()*rate, 1)))
	if err != nil {
		return nil, err
	}
	if err := state.Write(s.planPath(set), np); err != nil {
		return nil, err
	}
	// a new plan restarts at tranche 1: K counted the old plan's tranches (landed ones dedup)
	return np, s.update(set, func(st *State) error {
		st.K, st.N, st.AddedBytes, st.SizedAt = 0, np.N(), 0, time.Time{}
		return nil
	})
}

// stale is the error for a stored plan built for other paths than the set's.
func (s Store) stale(set string, p Plan, paths []string) error {
	if slices.Equal(p.Paths, paths) {
		return nil
	}
	return fmt.Errorf("the paths of set %s changed after its initial backup was planned (%q then, %q now); delete %s to plan it again",
		set, p.Paths, paths, s.planPath(set))
}

// Excludes writes the exclude file for a backup of paths, tranches 1..k of
// set, state/seed/<set>.exclude, and returns its path. Pass it besides the
// set's own exclude file. k = State.K is the daily incremental, K+1 the next
// tranche. A plan for other paths is an error: a new path would go up whole.
func (s Store) Excludes(set string, k int, paths []string) (string, error) {
	var p Plan
	if err := state.Read(s.planPath(set), &p); err != nil {
		return "", err
	}
	if p.Tranches == nil {
		return "", fmt.Errorf("initial backup of set %s: no plan", set)
	}
	if err := s.stale(set, p, paths); err != nil {
		return "", err
	}
	dirs, err := p.Excludes(k)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "# generated by internxt-offsite: batches of the initial backup after %d of %d\n", min(k, p.N()), p.N())
	for _, d := range dirs {
		b.WriteString(pattern(d) + "\n")
	}
	path := filepath.Join(s.dir(), set+".exclude")
	return path, state.WriteFile(path, []byte(b.String()))
}

// Commit records that tranche k landed with a snapshot.
func (s Store) Commit(set string, k int) error {
	return s.update(set, func(st *State) error {
		if k < st.K || k > st.N {
			return fmt.Errorf("initial backup of set %s: batch %d outside %d..%d", set, k, st.K, st.N)
		}
		st.K, st.AddedBytes, st.SizedAt = k, 0, time.Time{}
		return nil
	})
}

// Complete reports whether every tranche of set has landed.
func (s Store) Complete(set string) (bool, error) {
	st, err := s.State(set)
	return st.N > 0 && st.K >= st.N, err
}

// Tag is the snapshot tag for a backup of tranches 1..k of n.
func Tag(k, n int) string {
	if k >= n {
		return TagComplete
	}
	return TagPartial
}

// Rate returns the upload rate for estimates: the measured average, else the
// timetable cap in effect at now, else DefaultRate; never above that cap.
// shortcut: uses the cap at now for the whole window; integrate the timetable
// over the window if a config ever lowers the cap mid-window.
func (s Store) Rate(timetable string, now time.Time) (float64, error) {
	var r Rate
	if err := state.Read(s.ratePath(), &r); err != nil {
		return 0, err
	}
	limit, err := config.UploadRate(timetable, now)
	if err != nil {
		return 0, err
	}
	rate := r.BytesPerSec
	if rate <= 0 {
		rate = limit
	}
	if rate <= 0 {
		rate = DefaultRate
	}
	if limit > 0 {
		rate = math.Min(rate, limit)
	}
	return rate, nil
}

// Observe folds a finished tranche backup (data_added over d) into the
// measured rate as an EWMA. Samples under one pack or a minute are skipped:
// they measure scanning, not upload.
func (s Store) Observe(sum *engine.Summary, d time.Duration) error {
	if sum == nil || sum.DataAdded < engine.PackMiB<<20 || d < time.Minute {
		return nil
	}
	var r Rate
	if err := state.Read(s.ratePath(), &r); err != nil {
		return err
	}
	sample := float64(sum.DataAdded) / d.Seconds()
	if r.Samples == 0 || r.BytesPerSec <= 0 {
		r.BytesPerSec = sample
	} else {
		r.BytesPerSec = ewmaAlpha*sample + (1-ewmaAlpha)*r.BytesPerSec
	}
	r.Samples++
	r.Updated = time.Now().UTC()
	return state.Write(s.ratePath(), r)
}

// minStart is the least window a tranche starts with: a backup cut before
// restic's first index save (orphanWindow) keeps nothing.
const minStart = 3 * orphanWindow

// Admit reports whether a tranche estimated to take estimate may start with
// left in the window. It need not fit: the window end cuts it and the next run
// goes on from the last index save, so no upload time is left unused and a
// wrong estimate costs nothing. Below minStart only one that fits starts.
func Admit(estimate, left time.Duration) bool { return estimate <= left || left >= minStart }

// Cut records the orphan estimate of a tranche backup interrupted after its
// last progress line: the packs since restic's last index save, at most
// orphanWindow of upload at rate bytes/s. It returns the estimate.
func (s Store) Cut(set string, last engine.Status, rate float64) (int64, error) {
	if rate <= 0 {
		return 0, errors.New("paused batch: rate must be positive")
	}
	up := rate * math.Min(float64(last.SecondsElapsed), orphanWindow.Seconds())
	lost := int64(math.Min(up, float64(last.BytesDone)))
	return lost, s.update(set, func(st *State) error { st.OrphanBytes += lost; return nil })
}
