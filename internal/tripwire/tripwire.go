// Package tripwire audits the repos at the start of every run and blocks
// forget and prune (BLOCK_DELETES) until a human acknowledges it by touching
// <base_dir>/state/tripwire.ack (ADR-002 §10). It never blocks backups.
package tripwire

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/retention"
	"github.com/NGarate/internxt-offsite/internal/snapshot"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

const (
	futureSlack = time.Hour
	trashWindow = 72 * time.Hour // the tool's own forget/prune trash; Internxt purges it after ~2 days
	dropPct     = 2              // packs and used bytes
	usedDropMin = 50 << 30
	lockMaxSize = 1 << 10 // a restic lock file is ~180 bytes; packs and indexes are usually far larger
)

var (
	hex64RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hex2RE  = regexp.MustCompile(`^[0-9a-f]{2}$`) // data/<xx>
)

// Deps are the audit's inputs. Every field but ExtraTags and Now is required.
type Deps struct {
	Config    *config.Config
	Host      string           // restic --host of every snapshot the tool makes
	ExtraTags []string         // path.Match patterns of tags allowed besides set names (seed tranche tags)
	Now       func() time.Time // nil: time.Now

	Snapshots   func(ctx context.Context, repo string) ([]engine.Snapshot, error)
	Packs       func(ctx context.Context, repo string) (int, error)  // restic list packs count, or the last structural check's
	Usage       func(ctx context.Context) (transport.Usage, error)   // transport.Proxy.ConfigUsage; "-" is an error
	Trash       func(ctx context.Context) (transport.Listing, error) // transport.Proxy.TrashList
	CheckConfig func() error                                         // transport.Proxy.CheckConfig
}

// Result is one audit. Hits and Alerts name sets and paths: local reports only.
type Result struct {
	Hits    []string // reasons this audit found; each blocks deletes
	Alerts  []string // probe failures: alert, do not block
	Blocked bool     // deletes blocked, by this or an unacknowledged earlier audit
	Reasons []string // every reason of the block
}

// block is state/tripwire.json.
type block struct {
	BlockDeletes bool              `json:"block_deletes"`
	Time         time.Time         `json:"time,omitzero"`     // of the newest reason; an ack must be newer
	Reasons      map[string]string `json:"reasons,omitempty"` // by key
	Acked        []string          `json:"acked,omitempty"`   // snapshot/trash keys a human accepted: not reported again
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

// ackable keys name one object; drop keys are not, an ack resets their baselines instead.
func ackable(key string) bool {
	return strings.HasPrefix(key, "snapshot:") || strings.HasPrefix(key, "trash:")
}

// Blocked reports whether deletes are blocked and why, first clearing a block
// that tripwire.ack acknowledges. Unreadable state blocks.
func Blocked(baseDir string) (bool, []string) {
	var b block
	err := state.Read(blockPath(baseDir), &b)
	if err == nil {
		err = clearIfAcked(baseDir, &b)
	}
	if err != nil {
		return true, []string{"tripwire state: " + err.Error()}
	}
	return b.BlockDeletes, sorted(b.Reasons)
}

// clearIfAcked lifts the block when tripwire.ack is newer than its newest reason.
func clearIfAcked(base string, b *block) error {
	if !b.BlockDeletes {
		return nil
	}
	fi, err := os.Stat(ackPath(base))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("tripwire ack: %w", err)
	}
	if !fi.ModTime().After(b.Time) {
		return nil
	}
	// the acknowledged state is the new normal: the next audit re-adopts every baseline
	if err := os.Remove(lastPath(base)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("tripwire ack: %w", err)
	}
	acked := b.Acked
	for k := range b.Reasons {
		if ackable(k) && !slices.Contains(acked, k) {
			acked = append(acked, k)
		}
	}
	slices.Sort(acked)
	*b = block{Acked: acked}
	if err := state.Write(blockPath(base), b); err != nil {
		return err
	}
	if err := os.Remove(ackPath(base)); err != nil {
		return fmt.Errorf("tripwire ack: %w", err)
	}
	return nil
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
	acked      []string
	hits       map[string]string
	alerts     []string
	lastDelete time.Time // the tool's newest forget or prune in any repo
}

// Audit runs every check, records new reasons in state/tripwire.json and the
// new baselines in state/last.json. A probe failure is an alert; an error
// means local state could not be read or written, and deletes must not run.
func Audit(ctx context.Context, d Deps) (Result, error) {
	if d.Config == nil || d.Host == "" || d.Snapshots == nil || d.Packs == nil || d.Usage == nil || d.Trash == nil || d.CheckConfig == nil {
		return Result{}, errors.New("tripwire: config, host and every probe are required")
	}
	base := d.Config.General.BaseDir
	var b block
	if err := state.Read(blockPath(base), &b); err != nil {
		return Result{}, err
	}
	if err := clearIfAcked(base, &b); err != nil {
		return Result{}, err
	}
	now := time.Now
	if d.Now != nil {
		now = d.Now
	}
	a := &audit{Deps: d, now: now().UTC(), acked: b.Acked, hits: map[string]string{}}
	if err := state.Read(lastPath(base), &a.last); err != nil {
		return Result{}, err
	}
	a.next = baseline{Repos: map[string]repoBase{}, Used: a.last.Used, UsedTime: a.last.UsedTime}

	a.proxy()
	for _, repo := range slices.Sorted(maps.Keys(d.Config.Repos)) {
		if err := a.repo(ctx, repo); err != nil {
			return Result{}, err
		}
	}
	a.usage(ctx) // after the repos: they set lastDelete
	a.trash(ctx)

	var res Result
	if b.Reasons == nil {
		b.Reasons = map[string]string{}
	}
	for _, k := range slices.Sorted(maps.Keys(a.hits)) {
		if _, ok := b.Reasons[k]; !ok {
			res.Hits = append(res.Hits, a.hits[k])
			b.BlockDeletes, b.Time = true, a.now
		}
		b.Reasons[k] = a.hits[k]
	}
	if err := state.Write(lastPath(base), a.next); err != nil {
		return Result{}, err
	}
	if err := state.Write(blockPath(base), b); err != nil {
		return Result{}, err
	}
	res.Alerts, res.Blocked, res.Reasons = a.alerts, b.BlockDeletes, sorted(b.Reasons)
	return res, nil
}

func (a *audit) hit(key, reason string) {
	if ackable(key) && slices.Contains(a.acked, key) {
		return
	}
	a.hits[key] = reason
}

func (a *audit) alert(format string, args ...any) {
	a.alerts = append(a.alerts, fmt.Sprintf(format, args...))
}

func (a *audit) proxy() {
	var why []string
	if !a.Config.Proxy.TrashMode {
		why = append(why, "proxy.trash_mode is off: deletes would be permanent")
	}
	if err := a.CheckConfig(); err != nil {
		why = append(why, err.Error())
	}
	if len(why) > 0 {
		a.hit("proxy", "proxy delete mode: "+strings.Join(why, "; "))
	}
}

func (a *audit) repo(ctx context.Context, repo string) error {
	rec, err := retention.ReadRecord(a.Config.General.BaseDir, repo)
	if err != nil {
		return fmt.Errorf("tripwire: repo %s: %w", repo, err)
	}
	ts := []time.Time{a.lastDelete, rec.LastPrune}
	for _, f := range rec.Forgot {
		ts = append(ts, f.Time)
	}
	a.lastDelete = slices.MaxFunc(ts, time.Time.Compare)
	old := a.last.Repos[repo]
	next := old

	if snaps, err := a.Snapshots(ctx, repo); err != nil {
		a.alert("repo %s: snapshot probe failed: %v", repo, err)
	} else {
		next.Snapshots = a.snapshots(repo, snaps, old.Snapshots, rec)
	}

	n, err := a.Packs(ctx, repo)
	switch {
	case err != nil:
		a.alert("repo %s: pack count probe failed: %v", repo, err)
	case old.PacksTime.IsZero() || n >= old.Packs || rec.LastPrune.After(old.PacksTime):
		next.Packs, next.PacksTime = n, a.now
	case (old.Packs-n)*100 > old.Packs*dropPct:
		a.hit("packs:"+repo, fmt.Sprintf("repo %s: pack count dropped from %d to %d outside a prune", repo, old.Packs, n))
	} // a smaller drop keeps the old baseline, so repeated small drops add up
	a.next.Repos[repo] = next
	return nil
}

// snapshots checks each snapshot and the baseline's disappearances; it returns the new baseline.
func (a *audit) snapshots(repo string, snaps []engine.Snapshot, old map[string][]string, rec retention.Record) map[string][]string {
	sets := map[string][]string{} // set name -> path args restic may have been given
	for _, s := range a.Config.Sets {
		if s.Repo == repo {
			sets[s.Name] = s.Paths
		}
	}
	all := map[string]bool{}
	cur := map[string][]string{}
	for _, s := range snaps {
		all[s.ID] = true
		k := ""
		if i := slices.IndexFunc(s.Tags, func(t string) bool { _, ok := sets[t]; return ok }); i >= 0 {
			k = s.Tags[i]
		}
		cur[k] = append(cur[k], s.ID)
		if why := a.foreign(s, sets); len(why) > 0 {
			a.hit("snapshot:"+repo+"/"+s.ID, fmt.Sprintf("repo %s: snapshot %s not made by this tool: %s", repo, short(s.ID), strings.Join(why, "; ")))
		}
	}
	for set, ids := range old {
		gone := 0
		for _, id := range ids {
			if !all[id] && !slices.Contains(rec.Forgot[set].IDs, id) {
				gone++
			}
		}
		if gone > 0 {
			a.hit("snapshots:"+repo+"/"+set, fmt.Sprintf("repo %s: %d of %d recorded snapshots of set %q disappeared outside the tool's forget", repo, gone, len(ids), set))
			cur[set] = ids // keep the baseline until acknowledged
		}
	}
	return cur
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
		} else if !slices.ContainsFunc(a.ExtraTags, func(p string) bool { ok, _ := path.Match(p, t); return ok }) {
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

func (a *audit) usage(ctx context.Context) {
	u, err := a.Usage(ctx)
	old := a.last
	switch {
	case err != nil:
		a.alert("usage probe failed: %v", err)
	case old.UsedTime.IsZero() || u.Used >= old.Used || a.now.Before(a.lastDelete.Add(trashWindow)):
		a.next.Used, a.next.UsedTime = u.Used, a.now
	case old.Used-u.Used > max(old.Used*dropPct/100, usedDropMin):
		a.hit("used", fmt.Sprintf("used space dropped from %.1f to %.1f GiB outside a prune", gib(old.Used), gib(u.Used)))
	}
}

func gib(n int64) float64 { return float64(n) / (1 << 30) }

// trash flags repo-looking trash items outside the window after the tool's own deletes.
//
// shortcut: transport.Item carries no parent folder, so items are judged by name:
// repo folder names, hex object names larger than a lock, and known snapshot IDs.
// A small pack, index or key file in the trash passes as a lock; upgrade when
// transport.Listing carries folderUuid (then ignore only items of the repos' locks/).
func (a *audit) trash(ctx context.Context) {
	l, err := a.Trash(ctx)
	if err != nil {
		a.alert("trash probe failed: %v", err)
		return
	}
	if a.now.Before(a.lastDelete.Add(trashWindow)) {
		return
	}
	folders := []string{"data", "index", "snapshots", "keys"}
	for _, r := range a.Config.Repos {
		folders = append(folders, strings.Split(r.Remote, "/")...)
	}
	known := map[string]bool{}
	for _, r := range a.last.Repos {
		for _, ids := range r.Snapshots {
			for _, id := range ids {
				known[id] = true
			}
		}
	}
	for _, f := range l.Folders {
		if slices.Contains(folders, f.PlainName) || hex2RE.MatchString(f.PlainName) {
			a.hit("trash:"+f.UUID, fmt.Sprintf("trash: repo-looking folder %q (%s)", f.PlainName, f.UUID))
		}
	}
	for _, f := range l.Files {
		if f.Type == "" && (f.PlainName == "config" || known[f.PlainName] || hex64RE.MatchString(f.PlainName) && f.Size > lockMaxSize) {
			a.hit("trash:"+f.UUID, fmt.Sprintf("trash: repo-looking file %s, %d bytes (%s)", short(f.PlainName), f.Size, f.UUID))
		}
	}
}

func short(id string) string { return id[:min(8, len(id))] }

func sorted(m map[string]string) []string {
	var s []string
	for _, k := range slices.Sorted(maps.Keys(m)) {
		s = append(s, m[k])
	}
	return s
}
