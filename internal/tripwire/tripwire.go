// Package tripwire audits the repos at the start of every run and blocks
// forget and prune (BLOCK_DELETES) until a human acknowledges it by touching
// <base_dir>/state/tripwire.ack. It never blocks backups.
//
// rclone deletes for good, so the audit looks for what is already gone: the
// primary check is that every recorded snapshot and the pack count are still
// there, plus foreign snapshots; a drop of the used space is the slow signal.
package tripwire

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/retention"
	"github.com/nogcode/internxt-offsite/internal/snapshot"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

const (
	futureSlack = time.Hour
	usedLag     = 72 * time.Hour // rclone about shows a delete only hours later: used may still drop this long after the tool's own forget or prune
	dropPct     = 2              // packs and used bytes
	usedDropMin = 50 << 30
)

// Deps are the audit's inputs. Every field but ExtraTags and Now is required.
type Deps struct {
	Config    *config.Config
	Host      string           // restic --host of every snapshot the tool makes
	ExtraTags []string         // tags allowed besides set names
	Now       func() time.Time // nil: time.Now

	Snapshots func(ctx context.Context, repo string) ([]engine.Snapshot, error)
	Packs     func(ctx context.Context, repo string) (int, error) // restic list packs count, or the last structural check's
	Usage     func(ctx context.Context) (transport.Usage, error)  // transport.Remote.Usage
}

// Result is one audit. Hits and Alerts name sets and paths: local reports only.
type Result struct {
	Hits       []string // reasons this audit found; each blocks deletes
	Alerts     []string // probe failures: alert, do not block
	Incomplete error    // the first snapshot or pack listing that failed: whether everything recorded is still there is unknown
	Blocked    bool     // deletes blocked, by this or an unacknowledged earlier audit
	Reasons    []string // every reason of the block
}

// block is state/tripwire.json.
type block struct {
	BlockDeletes bool              `json:"block_deletes"`
	Time         time.Time         `json:"time,omitzero"`     // of the newest reason; an ack must be newer
	Reasons      map[string]string `json:"reasons,omitempty"` // by key
	Sizes        map[string]int64  `json:"sizes,omitempty"`   // largest loss alerted, by key: a larger one alerts again
	Acked        []string          `json:"acked,omitempty"`   // snapshot keys a human accepted: not reported again
}

// baseline is state/last.json: what the audit expects to find again.
type baseline struct {
	Repos    map[string]repoBase `json:"repos,omitempty"`
	Used     int64               `json:"used_bytes,omitempty"`
	UsedTime time.Time           `json:"used_time,omitzero"`
}

type repoBase struct {
	Snapshots map[string][]string `json:"snapshots,omitempty"` // IDs by set tag; "" holds snapshots without one
	Packs     int                 `json:"packs,omitempty"`
	PacksTime time.Time           `json:"packs_time,omitzero"`
}

func blockPath(base string) string { return filepath.Join(state.Dir(base), "tripwire.json") }
func lastPath(base string) string  { return filepath.Join(state.Dir(base), "last.json") }
func ackPath(base string) string   { return filepath.Join(state.Dir(base), "tripwire.ack") }

// ackable keys name one foreign snapshot; drop keys are not, an ack resets their baselines instead.
func ackable(key string) bool { return strings.HasPrefix(key, "snapshot:") }

// Peek reports whether deletes are blocked and why. It only reads: ackPending
// reports an ack that the next Audit applies. Unreadable state blocks.
func Peek(baseDir string) (blocked bool, reasons []string, ackPending bool) {
	var b block
	if err := state.Read(blockPath(baseDir), &b); err != nil {
		return true, []string{"deletion check state: " + err.Error()}, false
	}
	ackPending, err := ackNewer(baseDir, &b)
	reasons = sorted(b.Reasons)
	if err != nil {
		reasons = append(reasons, err.Error())
	}
	return b.BlockDeletes, reasons, ackPending
}

// ackNewer reports whether a block is set and tripwire.ack is newer than its newest reason.
func ackNewer(base string, b *block) (bool, error) {
	if !b.BlockDeletes {
		return false, nil
	}
	fi, err := os.Stat(ackPath(base))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("deletion check ack: %w", err)
	}
	return fi.ModTime().After(b.Time), nil
}

// Record adds snapshot ids the tool just made for set in repo to the baseline,
// so one deleted before the next audit is still noticed. The tool's own forget
// and prune need no Record: the audit reads them from retention's state.
func Record(baseDir, repo, set string, ids ...string) error {
	var last baseline
	if err := state.Read(lastPath(baseDir), &last); err != nil {
		return err
	}
	if last.Repos == nil {
		last.Repos = map[string]repoBase{}
	}
	r := last.Repos[repo]
	if r.Snapshots == nil {
		r.Snapshots = map[string][]string{}
	}
	for _, id := range ids {
		if !slices.Contains(r.Snapshots[set], id) {
			r.Snapshots[set] = append(r.Snapshots[set], id)
		}
	}
	last.Repos[repo] = r
	return state.Write(lastPath(baseDir), last)
}

type audit struct {
	Deps
	now        time.Time
	last, next baseline
	seen       baseline // what this audit found, nothing kept from last: the baseline an ack adopts
	acked      []string
	hits       map[string]string
	sizes      map[string]int64
	alerts     []string
	incomplete error
	lastDelete time.Time // the tool's newest forget or prune in any repo
}

// Audit runs every check, records new reasons in state/tripwire.json and the
// new baselines in state/last.json. A probe failure is an alert; an error
// means local state could not be read or written, and deletes must not run.
// It alone applies tripwire.ack, and the caller holds the run lock.
func Audit(ctx context.Context, d Deps) (Result, error) {
	if d.Config == nil || d.Host == "" || d.Snapshots == nil || d.Packs == nil || d.Usage == nil {
		return Result{}, errors.New("deletion check: config, host and every probe are required")
	}
	base := d.Config.General.BaseDir
	var b block
	if err := state.Read(blockPath(base), &b); err != nil {
		return Result{}, err
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	a := &audit{Deps: d, now: now().UTC(), acked: b.Acked, hits: map[string]string{}, sizes: map[string]int64{}}
	if err := state.Read(lastPath(base), &a.last); err != nil {
		return Result{}, err
	}
	a.next = baseline{Repos: map[string]repoBase{}, Used: a.last.Used, UsedTime: a.last.UsedTime}
	a.seen = baseline{Repos: map[string]repoBase{}}

	for _, repo := range slices.Sorted(maps.Keys(d.Config.Repos)) {
		if err := a.repo(ctx, repo); err != nil {
			return Result{}, err
		}
	}
	a.usage(ctx) // after the repos: they set lastDelete

	var res Result
	if b.Reasons == nil {
		b.Reasons = map[string]string{}
	}
	if b.Sizes == nil {
		b.Sizes = map[string]int64{}
	}
	for _, k := range slices.Sorted(maps.Keys(a.hits)) {
		if a.sizes[k] > b.Sizes[k] {
			res.Hits = append(res.Hits, a.hits[k])
			b.BlockDeletes, b.Time, b.Sizes[k] = true, a.now, a.sizes[k]
		}
		b.Reasons[k] = a.hits[k]
	}
	// The ack is applied only here, after probing against the old baselines, and
	// only by a complete audit that found nothing larger than what was alerted:
	// applied before the probes, it would adopt a loss nobody was told about.
	acked := false
	if len(res.Hits) == 0 && a.incomplete == nil {
		var err error
		if acked, err = ackNewer(base, &b); err != nil {
			return Result{}, err
		}
	}
	if acked {
		for k := range b.Reasons {
			if ackable(k) && !slices.Contains(b.Acked, k) {
				b.Acked = append(b.Acked, k)
			}
		}
		slices.Sort(b.Acked)
		// the acknowledged state is the new normal: what this audit saw is the baseline
		b, a.next = block{Acked: b.Acked}, a.seen
	}
	if err := state.Write(lastPath(base), a.next); err != nil {
		return Result{}, err
	}
	if err := state.Write(blockPath(base), b); err != nil {
		return Result{}, err
	}
	if acked {
		if err := os.Remove(ackPath(base)); err != nil {
			return Result{}, fmt.Errorf("deletion check ack: %w", err)
		}
	}
	res.Alerts, res.Incomplete, res.Blocked, res.Reasons = a.alerts, a.incomplete, b.BlockDeletes, sorted(b.Reasons)
	return res, nil
}

func (a *audit) hit(key, reason string, size int64) {
	if ackable(key) && slices.Contains(a.acked, key) {
		return
	}
	a.hits[key], a.sizes[key] = reason, size
}

func (a *audit) alert(format string, args ...any) {
	a.alerts = append(a.alerts, fmt.Sprintf(format, args...))
}

func (a *audit) repo(ctx context.Context, repo string) error {
	rec, err := retention.ReadRecord(a.Config.General.BaseDir, repo)
	if err != nil {
		return fmt.Errorf("deletion check: repo %s: %w", repo, err)
	}
	// a future-dated record (clock jump, edited state) would excuse every later loss
	if rec.LastPrune.After(a.now.Add(futureSlack)) {
		a.alert("repo %s: the prune record has a future date (%s) and was ignored: check the NAS clock", repo, rec.LastPrune.UTC().Format(time.RFC3339))
		rec.LastPrune = time.Time{}
	}
	for set, f := range rec.Forgot {
		if f.Time.After(a.now.Add(futureSlack)) {
			a.alert("repo %s: the forget record of set %q has a future date (%s) and was ignored: check the NAS clock", repo, set, f.Time.UTC().Format(time.RFC3339))
			delete(rec.Forgot, set)
		}
	}
	ts := []time.Time{a.lastDelete, rec.LastPrune}
	for _, f := range rec.Forgot {
		ts = append(ts, f.Time)
	}
	a.lastDelete = slices.MaxFunc(ts, time.Time.Compare)
	old := a.last.Repos[repo]
	next := old
	var seen repoBase

	// a failed listing keeps the old baseline, so the next audit still compares against it
	if snaps, err := a.Snapshots(ctx, repo); err != nil {
		a.alert("repo %s: could not list the snapshots: %v", repo, err)
		a.incomplete = cmp.Or(a.incomplete, err)
	} else {
		next.Snapshots, seen.Snapshots = a.snapshots(repo, snaps, old.Snapshots, rec)
	}

	n, err := a.Packs(ctx, repo)
	if err == nil {
		seen.Packs, seen.PacksTime = n, a.now
	}
	switch {
	case err != nil:
		a.alert("repo %s: could not count the packs: %v", repo, err)
		a.incomplete = cmp.Or(a.incomplete, err)
	case old.PacksTime.IsZero() || n >= old.Packs || rec.LastPrune.After(old.PacksTime):
		next.Packs, next.PacksTime = n, a.now
	case (old.Packs-n)*100 > old.Packs*dropPct:
		a.hit("packs:"+repo, fmt.Sprintf("repo %s: packs fell from %d to %d and this tool did not delete them", repo, old.Packs, n), int64(old.Packs-n))
	} // a smaller drop keeps the old baseline, so repeated small drops add up
	a.next.Repos[repo], a.seen.Repos[repo] = next, seen
	return nil
}

// snapshots checks each snapshot and the baseline's disappearances; it returns
// the new baseline and the snapshots it found, by set.
func (a *audit) snapshots(repo string, snaps []engine.Snapshot, old map[string][]string, rec retention.Record) (next, cur map[string][]string) {
	sets := map[string][]string{} // set name -> path args restic may have been given
	for _, s := range a.Config.Sets {
		if s.Repo == repo {
			sets[s.Name] = s.Paths
		}
	}
	all := map[string]bool{}
	cur = map[string][]string{}
	for _, s := range snaps {
		all[s.ID] = true
		k := ""
		if i := slices.IndexFunc(s.Tags, func(t string) bool { _, ok := sets[t]; return ok }); i >= 0 {
			k = s.Tags[i]
		}
		cur[k] = append(cur[k], s.ID)
		if why := a.foreign(s, sets); len(why) > 0 {
			a.hit("snapshot:"+repo+"/"+s.ID, fmt.Sprintf("repo %s: snapshot %s does not match this config: %s (was a set renamed, removed or changed? If not, find out who made it)", repo, engine.ShortID(s.ID), strings.Join(why, "; ")), 1)
		}
	}
	next = maps.Clone(cur)
	for set, ids := range old {
		gone := 0
		for _, id := range ids {
			if !all[id] && !slices.Contains(rec.Forgot[set].IDs, id) {
				gone++
			}
		}
		if gone > 0 {
			a.hit("snapshots:"+repo+"/"+set, fmt.Sprintf("repo %s: %d of %d recorded snapshots of set %q are missing and this tool did not delete them", repo, gone, len(ids), set), int64(gone))
			next[set] = ids // keep the baseline until acknowledged
		}
	}
	return next, cur
}

func (a *audit) foreign(s engine.Snapshot, sets map[string][]string) []string {
	var why []string
	if s.Time.After(a.now.Add(futureSlack)) {
		why = append(why, "dated "+s.Time.UTC().Format(time.RFC3339)+", in the future")
	}
	if s.Hostname != a.Host {
		why = append(why, fmt.Sprintf("host %q", s.Hostname))
	}
	var own []string
	for _, t := range s.Tags {
		if _, ok := sets[t]; ok {
			own = append(own, t)
		} else if !slices.Contains(a.ExtraTags, t) {
			why = append(why, fmt.Sprintf("unknown tag %q", t))
		}
	}
	switch {
	case len(own) != 1:
		why = append(why, fmt.Sprintf("%d set tags, want 1", len(own)))
	case !pathsOK(own[0], sets[own[0]], s.Paths):
		why = append(why, fmt.Sprintf("paths %q are not set %s's", s.Paths, own[0]))
	}
	return why
}

// pathsOK reports whether every path is one restic gets for the set: a
// configured path (as written or resolved) or its snapshot location.
func pathsOK(set string, conf, paths []string) bool {
	if len(paths) == 0 {
		return false
	}
	for _, p := range paths {
		ok := false
		for i, c := range conf {
			src, err := filepath.EvalSymlinks(c)
			if err != nil {
				src = c // a missing source still matches as written
			}
			if p == c || p == src || snapPathOK(set, i, src, p) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// snapPathOK matches p against snapshot.Btrfs.Plan's <mnt>/.offsite-snap/<set>/<i>/<rel>,
// where src is <mnt>/.../<rel>.
func snapPathOK(set string, i int, src, p string) bool {
	mnt, rel, ok := strings.Cut(p, "/"+snapshot.Dir+"/"+set+"/"+strconv.Itoa(i))
	if !ok || (rel != "" && rel[0] != '/') {
		return false
	}
	mnt = cmp.Or(mnt, "/")
	return (src == mnt || strings.HasPrefix(src, strings.TrimSuffix(mnt, "/")+"/")) && strings.HasSuffix(src, rel)
}

// usage is the slow signal: used drops hours after a delete, so a drop is only
// a hit once usedLag has passed since the tool's own last forget or prune.
func (a *audit) usage(ctx context.Context) {
	u, err := a.Usage(ctx)
	old := a.last
	if err == nil {
		a.seen.Used, a.seen.UsedTime = u.Used, a.now
	}
	switch {
	case err != nil:
		a.alert("could not read the used space: %v", err)
	case old.UsedTime.IsZero() || u.Used >= old.Used || a.now.Before(a.lastDelete.Add(usedLag)):
		a.next.Used, a.next.UsedTime = u.Used, a.now
	case old.Used-u.Used > max(old.Used*dropPct/100, usedDropMin):
		a.hit("used", fmt.Sprintf("used space fell by %s, from %s to %s, and no prune of this tool explains it", transport.Size(old.Used-u.Used), transport.Size(old.Used), transport.Size(u.Used)), old.Used-u.Used)
	}
}

func sorted(m map[string]string) []string {
	var s []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		s = append(s, m[k])
	}
	return s
}
