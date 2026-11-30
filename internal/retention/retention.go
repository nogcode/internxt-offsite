// Package retention forgets snapshots by policy and prunes delete-only. It is
// the only user of the engine's mutating profile (ADR-002 §8).
package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/state"
)

// MaxRemovePct is the share of a set's kept snapshots one forget may lose unconfirmed.
const MaxRemovePct = 25

// KeepTag: a snapshot tagged pre-upgrade by hand is always kept (ADR-002 §8).
const KeepTag = "pre-upgrade"

// HighUnusedPct is the unused space above which the quarterly report asks for
// one bounded "prune --max-repack-size 20G" by hand.
const HighUnusedPct = 15

// errUnverified refuses a repo's forget and prune until its last structural
// check and its last read-data subset passed: rclone deletes for good.
var errUnverified = errors.New("nothing is deleted until a structural check and a read-data subset have passed")

// Guard is checked before every forget or prune.
type Guard struct {
	// SeedComplete false refuses: seed snapshots are the next tranche's parents,
	// and prune would delete the unindexed packs of interrupted tranches.
	SeedComplete bool
	// Blocked is the tripwire (BLOCK_DELETES), true also when its state is unreadable; nil refuses.
	Blocked func() bool
	// Verified returns why repo's last structural check or read-data subset is not green, nil when both are; nil refuses.
	Verified func(repo string) error
}

func (g Guard) check(repo string) error {
	if !g.SeedComplete {
		return errors.New("retention: refused during the seed: no forget or prune until every set is seed-complete")
	}
	if g.Blocked == nil || g.Verified == nil {
		return errors.New("retention: refused: no tripwire or verification check given")
	}
	if g.Blocked() {
		return &exitcode.Error{Code: exitcode.Tripwire, Err: errors.New("retention: deletes blocked by the tripwire; investigate, then acknowledge it")}
	}
	if err := g.Verified(repo); err != nil {
		return fmt.Errorf("retention: repo %s refused: %w: %w", repo, errUnverified, err)
	}
	return nil
}

// Record is <base_dir>/state/retention-<repo>.json. The tripwire reads it to
// tell the tool's own deletes from foreign ones.
type Record struct {
	LastPrune time.Time         `json:"last_prune,omitzero"` // start of the last prune: the used space may lag it by hours (rclone about)
	Forgot    map[string]Forgot `json:"forgot,omitempty"`    // by set: the last forget
}

type Forgot struct {
	Time time.Time `json:"time"`
	IDs  []string  `json:"ids"`            // snapshot IDs removed
	Kept int       `json:"kept,omitempty"` // snapshots left: the next forget's baseline
}

func recordPath(baseDir, repo string) string {
	return filepath.Join(state.Dir(baseDir), "retention-"+repo+".json")
}

// ReadRecord returns the repo's record; a missing file is an empty record.
func ReadRecord(baseDir, repo string) (Record, error) {
	var r Record
	return r, state.Read(recordPath(baseDir, repo), &r)
}

func update(baseDir, repo string, fn func(*Record)) error {
	r, err := ReadRecord(baseDir, repo)
	if err != nil {
		return err
	}
	fn(&r)
	return state.Write(recordPath(baseDir, repo), r)
}

// ForgetResult is one set's forget, or what it would have removed when refused.
type ForgetResult struct {
	Set     string
	Total   int      // snapshots of the set before
	Removed []string // snapshot IDs
}

// Forget applies the set's retention (def when it has none), grouped by host
// and paths. A dry run comes first; then exactly the snapshots it listed are
// forgotten, so the MaxRemovePct check covers what is deleted. Over it the
// forget runs only if confirm (nil: refuse) returns true.
func Forget(ctx context.Context, e *engine.Engine, baseDir string, s config.Set, def config.Keep, g Guard, confirm func(s config.Set, removed, kept int) bool) (*ForgetResult, error) {
	if err := g.check(s.Repo); err != nil {
		return nil, err
	}
	if err := e.Unlock(ctx); err != nil {
		return nil, fmt.Errorf("retention: set %s: %w", s.Name, err)
	}
	k := def
	if s.Retention != nil {
		k = *s.Retention
	}
	rec, err := ReadRecord(baseDir, s.Repo)
	if err != nil {
		return nil, fmt.Errorf("retention: set %s: %w", s.Name, err)
	}
	out, err := e.Forget(ctx, "--dry-run", "--json", "--group-by", "host,paths", "--tag", s.Name,
		"--keep-daily", strconv.Itoa(k.Daily), "--keep-weekly", strconv.Itoa(k.Weekly),
		"--keep-monthly", strconv.Itoa(k.Monthly), "--keep-yearly", strconv.Itoa(k.Yearly), "--keep-tag", KeepTag)
	if err != nil {
		return nil, fmt.Errorf("retention: set %s: %w", s.Name, err)
	}
	res, err := plan(s.Name, out)
	if err != nil {
		return nil, err
	}
	kept, last := res.Total-len(res.Removed), rec.Forgot[s.Name].Kept
	if len(res.Removed) == 0 { // still the baseline: a first forget that removes nothing must not leave the next one "first"
		return res, update(baseDir, s.Repo, func(r *Record) {
			if r.Forgot == nil {
				r.Forgot = map[string]Forgot{}
			}
			f := r.Forgot[s.Name]
			f.Kept = kept
			r.Forgot[s.Name] = f
		})
	}
	if refused(res.Total, kept, last) {
		if confirm == nil {
			return res, fmt.Errorf("retention: set %s: forget would remove %d of %d snapshots, keeping %d (the last forget kept %d), more than %d%% lost; rerun with --force at a terminal if that is intended",
				s.Name, len(res.Removed), res.Total, kept, last, MaxRemovePct)
		}
		if !confirm(s, len(res.Removed), kept) {
			return res, fmt.Errorf("retention: set %s: forget of %d of %d snapshots not confirmed; set skipped", s.Name, len(res.Removed), res.Total)
		}
	}
	// recorded first: a crash mid-forget then excuses deletes that did not happen, never the reverse
	if err := update(baseDir, s.Repo, func(r *Record) {
		if r.Forgot == nil {
			r.Forgot = map[string]Forgot{}
		}
		r.Forgot[s.Name] = Forgot{Time: time.Now().UTC(), IDs: res.Removed, Kept: kept}
	}); err != nil {
		return res, fmt.Errorf("retention: set %s: %w", s.Name, err)
	}
	if _, err := e.Forget(ctx, append([]string{"--"}, res.Removed...)...); err != nil {
		return res, fmt.Errorf("retention: set %s: %w", s.Name, err)
	}
	return res, nil
}

// refused reports whether a forget leaving kept of total snapshots needs confirming:
// it loses more than MaxRemovePct of what the last forget kept. A monthly forget
// of daily snapshots always removes about half of the total, so the total is
// the base only for a set's first forget (last 0).
func refused(total, kept, last int) bool {
	if last == 0 {
		return (total-kept)*100 > total*MaxRemovePct
	}
	return kept*100 < last*(100-MaxRemovePct)
}

// plan parses restic forget --dry-run --json; restic prints nothing when no snapshot matches.
func plan(set string, out []byte) (*ForgetResult, error) {
	res := &ForgetResult{Set: set}
	if len(out) == 0 {
		return res, nil
	}
	type snap struct {
		ID string `json:"id"`
	}
	var groups []struct {
		Keep   []snap `json:"keep"`
		Remove []snap `json:"remove"`
	}
	if err := json.Unmarshal(out, &groups); err != nil {
		return nil, fmt.Errorf("retention: set %s: parse forget json: %w", set, err)
	}
	for _, g := range groups {
		res.Total += len(g.Keep) + len(g.Remove)
		for _, s := range g.Remove {
			if s.ID == "" {
				return nil, fmt.Errorf("retention: set %s: forget json lists a snapshot without id", set)
			}
			res.Removed = append(res.Removed, s.ID)
		}
	}
	return res, nil
}

// Prune removes stale locks, then prunes with restic --max-repack-size
// maxRepack: "0" deletes only fully unused packs and never downloads or
// re-uploads; a bound (by hand, after a high Unused) repacks up to it.
func Prune(ctx context.Context, e *engine.Engine, baseDir, repo, maxRepack string, g Guard) error {
	if err := g.check(repo); err != nil {
		return err
	}
	if err := e.Unlock(ctx); err != nil {
		return fmt.Errorf("retention: repo %s: %w", repo, err)
	}
	if err := update(baseDir, repo, func(r *Record) { r.LastPrune = time.Now().UTC() }); err != nil {
		return fmt.Errorf("retention: repo %s: %w", repo, err)
	}
	if _, err := e.Prune(ctx, "--max-repack-size", maxRepack); err != nil {
		return fmt.Errorf("retention: repo %s: %w", repo, err)
	}
	return nil
}

var unusedRE = regexp.MustCompile(`(?m)^unused size after prune: .*\(([0-9.]+)% of remaining size\)`)

// Unused runs a delete-only prune dry run and returns the unused space that
// prune cannot reclaim, as a % of the repo; high is pct > HighUnusedPct.
// It deletes nothing, so neither the seed nor the tripwire gates it.
func Unused(ctx context.Context, e *engine.Engine) (pct float64, high bool, err error) {
	out, err := e.Prune(ctx, "--dry-run", "--max-repack-size", "0")
	if err != nil {
		return 0, false, fmt.Errorf("retention: unused space: %w", err)
	}
	return parseUnused(out)
}

func parseUnused(out []byte) (float64, bool, error) {
	m := unusedRE.FindSubmatch(out)
	if m == nil {
		return 0, false, errors.New(`retention: unused space: no "unused size after prune" line in restic prune output`)
	}
	pct, err := strconv.ParseFloat(string(m[1]), 64)
	if err != nil {
		return 0, false, fmt.Errorf("retention: unused space: %w", err)
	}
	return pct, pct > HighUnusedPct, nil
}
