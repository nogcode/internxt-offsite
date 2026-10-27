// Package sets resolves backup sets and prepares each one for restic: hooks,
// snapshot, sanity band and excludes; it also checks classification drift.
package sets

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/hooks"
	"github.com/NGarate/internxt-offsite/internal/snapshot"
	"github.com/NGarate/internxt-offsite/internal/state"
)

// never are entry names no set backs up, wherever they appear below a set path.
var never = []string{"@eaDir", "#recycle", "@snapshot", snapshot.Dir}

// systemNever mirrors config's lexical never list; Prepare re-checks it with symlinks resolved.
var systemNever = []string{"/", "/etc", "/usr", "/root"}

// Resolve returns the sets named (all when none are), sorted by order then name.
func Resolve(c *config.Config, names ...string) ([]config.Set, error) {
	sets := slices.Clone(c.Sets)
	slices.SortStableFunc(sets, func(a, b config.Set) int {
		return cmp.Or(cmp.Compare(a.Order, b.Order), strings.Compare(a.Name, b.Name))
	})
	if len(names) == 0 {
		return sets, nil
	}
	var errs []error
	for _, n := range names {
		if !slices.ContainsFunc(sets, func(s config.Set) bool { return s.Name == n }) {
			errs = append(errs, fmt.Errorf("unknown set %q", n))
		}
	}
	return slices.DeleteFunc(sets, func(s config.Set) bool { return !slices.Contains(names, s.Name) }), errors.Join(errs...)
}

// Stats is the pre-backup walk of a set's paths.
type Stats struct {
	Files int64     `json:"files"`
	Bytes int64     `json:"bytes"`
	Time  time.Time `json:"time,omitzero"` // of the backup that succeeded with these stats
}

// Runner prepares and finishes sets. Snap's zero value uses the system btrfs.
type Runner struct {
	BaseDir string
	Snap    snapshot.Btrfs
}

// Prepared is a set ready for restic. Pass it to Finish exactly once.
type Prepared struct {
	Paths       []string // restic path arguments: fixed snapshot paths, or the live paths
	ExcludeFile string   // generated under state; pass it as --exclude-file
	Stats       Stats    // recorded by Finish when the backup succeeds

	set      config.Set
	cleanup  func() error
	postDone bool
	err      error // post hook failure after the snapshot; the backup still runs
}

// Prepare runs the pre hook, snapshots the set's paths and checks the sanity
// band. On error it has already run the post hook and deleted the snapshot,
// and the error concerns this set only.
func (r *Runner) Prepare(ctx context.Context, s config.Set) (*Prepared, error) {
	p := &Prepared{set: s, cleanup: func() error { return nil }}
	resolved, ms, err := r.plan(ctx, s)
	if err != nil {
		return nil, err
	}
	p.Paths = resolved // restic stores a symlink argument as the link, not its target
	if ms != nil {
		p.Paths = make([]string, len(ms))
		for i, m := range ms {
			p.Paths[i] = m.Path
		}
	}
	if err := r.prepare(ctx, p, ms); err != nil {
		return nil, errors.Join(err, r.Finish(ctx, p, err))
	}
	return p, nil
}

// plan resolves the paths, checks them and maps them to snapshots before any hook stops a service.
func (r *Runner) plan(ctx context.Context, s config.Set) ([]string, []snapshot.Mapping, error) {
	base, err := filepath.EvalSymlinks(r.BaseDir)
	if err != nil {
		return nil, nil, fmt.Errorf("base_dir: %w", err)
	}
	paths := make([]string, len(s.Paths))
	for i, p := range s.Paths {
		resolved, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, nil, fmt.Errorf("path: %w", err)
		}
		for _, n := range append(systemNever, base) {
			if within(resolved, n) || within(n, resolved) {
				return nil, nil, fmt.Errorf("path %s resolves to %s, which overlaps never-backed-up %s", p, resolved, n)
			}
		}
		paths[i] = resolved
	}
	if err := os.MkdirAll(state.Dir(r.BaseDir), 0o700); err != nil { // hooks keep markers there
		return nil, nil, fmt.Errorf("state dir: %w", err)
	}
	if s.Snapshot != "btrfs" {
		return paths, nil, nil
	}
	ms, err := r.Snap.Plan(ctx, s.Name, s.Paths)
	return paths, ms, err
}

func (r *Runner) prepare(ctx context.Context, p *Prepared, ms []snapshot.Mapping) error {
	if err := r.hook(ctx, p, "pre", p.set.PreHook); err != nil {
		return err
	}
	if ms != nil {
		cleanup, err := r.Snap.Take(ctx, ms)
		if err != nil {
			return err
		}
		p.cleanup = cleanup
		// The snapshot froze the sources: release what pre stopped now, not after
		// an hours-long upload (ADR-002: "stop for seconds, snapshot, start").
		// Uncancellable: post is marked done, so a SIGTERM must not kill it half way.
		p.err = r.post(context.WithoutCancel(ctx), p, nil)
	}
	var last Stats
	if err := state.Read(r.statsPath(p.set.Name), &last); err != nil {
		return err
	}
	var err error
	if p.Stats, err = walk(ctx, p.Paths); err != nil {
		return err
	}
	if err := checkSanity(p.set.Sanity, p.Stats, last); err != nil {
		return err
	}
	p.ExcludeFile, err = r.writeExcludes(p.set, p.Paths)
	return err
}

// Finish runs the post hook unless it already ran, deletes the snapshots and,
// when backupErr is nil, records the stats as the set's last success. It keeps
// going after ctx is done (SIGTERM): post restarts what pre stopped.
func (r *Runner) Finish(ctx context.Context, p *Prepared, backupErr error) error {
	ctx = context.WithoutCancel(ctx)
	errs := []error{p.err}
	if !p.postDone {
		errs = append(errs, r.post(ctx, p, backupErr))
	}
	errs = append(errs, p.cleanup())
	if backupErr == nil {
		st := p.Stats
		st.Time = time.Now().UTC()
		errs = append(errs, state.Write(r.statsPath(p.set.Name), st))
	}
	return errors.Join(errs...)
}

func (r *Runner) statsPath(set string) string {
	return filepath.Join(state.Dir(r.BaseDir), "set-"+set+".json")
}

func (r *Runner) post(ctx context.Context, p *Prepared, result error) error {
	p.postDone = true
	res := "ok"
	if result != nil {
		res = "fail"
	}
	return r.hook(ctx, p, "post", p.set.PostHook, "HOOK_RESULT="+res)
}

func (r *Runner) hook(ctx context.Context, p *Prepared, name, rel string, env ...string) error {
	if rel == "" {
		return nil
	}
	env = append([]string{
		"SET_NAME=" + p.set.Name,
		"SNAPSHOT_PATH=" + strings.Join(p.Paths, ":"), // pre: where the snapshot will be
		"BASE_DIR=" + r.BaseDir,
		"STATE_DIR=" + state.Dir(r.BaseDir),
	}, env...)
	out, err := hooks.Run(ctx, r.BaseDir, filepath.Join(r.BaseDir, rel), time.Duration(p.set.HookTimeout), env...)
	if err != nil && out != "" {
		return fmt.Errorf("%s %w; output:\n%s", name, err, out)
	}
	if err != nil {
		return fmt.Errorf("%s %w", name, err)
	}
	return nil
}

// walk counts the entries and regular-file bytes restic will see, skipping never entries.
func walk(ctx context.Context, paths []string) (Stats, error) {
	var st Stats
	for _, root := range paths {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p != root && errors.Is(err, fs.ErrNotExist) {
					return nil // vanished from a live source
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if p != root && slices.Contains(never, d.Name()) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			fi, err := d.Info() // lstat
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			st.Files++
			if fi.Mode().IsRegular() {
				st.Bytes += fi.Size()
			}
			return nil
		})
		if err != nil {
			return st, fmt.Errorf("sanity walk: %w", err)
		}
	}
	return st, nil
}

// checkSanity compares a walk with the band and the last success. An empty
// source always fails: it is how an unmounted share looks.
func checkSanity(s config.Sanity, cur, last Stats) error {
	var errs []error
	if cur.Files == 0 {
		errs = append(errs, errors.New("sanity: source is empty"))
	}
	if cur.Files < int64(s.MinFiles) {
		errs = append(errs, fmt.Errorf("sanity: %d files, min_files is %d", cur.Files, s.MinFiles))
	}
	if cur.Bytes < s.MinBytes {
		errs = append(errs, fmt.Errorf("sanity: %d bytes, min_bytes is %d", cur.Bytes, s.MinBytes))
	}
	for _, m := range []struct {
		name      string
		cur, last int64
	}{{"files", cur.Files, last.Files}, {"bytes", cur.Bytes, last.Bytes}} {
		if s.MaxShrinkPct > 0 && m.last > 0 && (m.last-m.cur)*100 > int64(s.MaxShrinkPct)*m.last {
			errs = append(errs, fmt.Errorf("sanity: %s shrank from %d to %d since the last success, max_shrink_pct is %d",
				m.name, m.last, m.cur, s.MaxShrinkPct))
		}
	}
	return errors.Join(errs...)
}

// writeExcludes writes the never patterns plus the set's exclude_file, with
// absolute patterns moved from the configured paths to the backed-up ones.
func (r *Runner) writeExcludes(s config.Set, paths []string) (string, error) {
	var b strings.Builder
	b.WriteString("# generated by internxt-offsite; edit the set's exclude_file instead\n")
	for _, n := range never {
		if n != snapshot.Dir {
			b.WriteString(strings.Replace(n, "#", "[#]", 1) + "\n") // a leading # is a restic comment
		}
	}
	// Anchored below each path: a bare pattern also matches the snapshot path itself
	// (<mnt>/.offsite-snap/<set>/<i>) and would exclude the whole set.
	// shortcut: paths with glob metacharacters are not escaped, like mapPattern; escape them if a share name has any.
	for _, p := range paths {
		b.WriteString(p + "/**/" + snapshot.Dir + "\n")
	}
	if s.ExcludeFile != "" {
		data, err := os.ReadFile(filepath.Join(r.BaseDir, s.ExcludeFile))
		if err != nil {
			return "", fmt.Errorf("exclude_file: %w", err)
		}
		for line := range strings.Lines(string(data)) {
			b.WriteString(mapPattern(strings.TrimRight(line, "\r\n"), s.Paths, paths) + "\n")
		}
	}
	p := filepath.Join(state.Dir(r.BaseDir), "exclude-"+s.Name+".txt")
	return p, state.WriteFile(p, []byte(b.String()))
}

// mapPattern rewrites an absolute pattern below from[i] to the same place below to[i].
func mapPattern(line string, from, to []string) string {
	pat := strings.TrimSpace(line)
	neg := strings.HasPrefix(pat, "!")
	pat = strings.TrimPrefix(pat, "!")
	best := -1
	for i, p := range from {
		if within(pat, p) && (best < 0 || len(p) > len(from[best])) { //nolint:gosec // best is a past index of from
			best = i
		}
	}
	if best < 0 {
		return line
	}
	pat = to[best] + pat[len(from[best]):]
	if neg {
		pat = "!" + pat
	}
	return pat
}

// Drift returns the top-level entries of the drift roots that no set path,
// never entry or drift_ignore path covers. An entry counts as covered when it
// is inside such a path or holds one. The caller alerts and ends with exit 3.
func Drift(c *config.Config) ([]string, error) {
	covered := append([]string{c.General.BaseDir}, c.General.DriftIgnore...)
	for _, s := range c.Sets {
		covered = append(covered, s.Paths...)
	}
	var found []string
	var errs []error
	for _, root := range c.General.DriftRoots {
		entries, err := os.ReadDir(root)
		if err != nil {
			errs = append(errs, fmt.Errorf("drift: %w", err))
			continue
		}
		for _, e := range entries {
			p := filepath.Join(root, e.Name())
			if !slices.Contains(never, e.Name()) &&
				!slices.ContainsFunc(covered, func(c string) bool { return within(p, c) || within(c, p) }) {
				found = append(found, p)
			}
		}
	}
	return found, errors.Join(errs...)
}

// within reports whether p is root or below it; "/" contains only itself here, as in config.
func within(p, root string) bool {
	return p == root || strings.HasPrefix(p, root+"/")
}
