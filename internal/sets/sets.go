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

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/hooks"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/snapshot"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// never are entry names no set backs up, wherever they appear below a set path.
var never = []string{"@eaDir", "#recycle", "@snapshot", snapshot.Dir}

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

// ResolveRemote is Resolve for the remote copy: it leaves out the sets without a
// repo, and a name among them is an error.
func ResolveRemote(c *config.Config, names ...string) ([]config.Set, error) {
	all, err := Resolve(c, names...)
	errs := []error{err}
	for _, s := range all {
		if s.Repo == "" && len(names) > 0 {
			errs = append(errs, fmt.Errorf("set %q goes only to the disk: it has no repo", s.Name))
		}
	}
	return slices.DeleteFunc(all, func(s config.Set) bool { return s.Repo == "" }), errors.Join(errs...)
}

// Stats is the pre-backup walk of a set's paths.
type Stats struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

// Runner prepares and finishes sets. Snap's zero value uses the system btrfs.
type Runner struct {
	BaseDir string
	Snap    snapshot.Btrfs
	// Copy is "" for the remote. "disk" gives each set its own snapshot slot and
	// stats, <set>.disk, and writes no restic exclude file.
	Copy string
	// DryRun checks and counts the live paths: no hooks, no snapshot, no stats recorded.
	DryRun bool
}

// hookWait is how long a set waits for the other copy to finish its hooks.
const hookWait = time.Hour

// Prepared is a set ready for restic. Pass it to Finish exactly once.
type Prepared struct {
	Paths       []string // restic path arguments: fixed snapshot paths, or the live paths
	ExcludeFile string   // generated under state; pass it as --exclude-file
	Stats       Stats    // recorded by Finish when the backup succeeds

	set      config.Set
	cleanup  func() error
	postDone bool
	lock     *schedule.Lock // held from before pre to after post, for a set with hooks
	err      error          // post hook failure after the snapshot, or a missed sanity band; the backup still runs
}

// Prepare runs the pre hook, snapshots the set's paths and checks the sanity
// band; a missed band is kept for Finish. On error it has already run the post
// hook and deleted the snapshot, and the error concerns this set only.
// A set with hooks first waits for the other copy to be done with them.
func (r *Runner) Prepare(ctx context.Context, s config.Set) (*Prepared, error) {
	if r.DryRun {
		s.PreHook, s.PostHook, s.Snapshot = "", "", ""
	}
	p := &Prepared{set: s, cleanup: func() error { return nil }}
	resolved, ms, err := r.plan(ctx, s)
	if err != nil {
		return nil, err
	}
	if s.PreHook != "" || s.PostHook != "" {
		p.lock, err = schedule.Hold(ctx, r.BaseDir, "set-"+s.Name, hookWait)
		if errors.Is(err, schedule.ErrBusy) {
			err = fmt.Errorf("the other copy is running this set's hooks; waited %s, skipped this time", hookWait)
		}
		if err != nil {
			return nil, err // pre did not run, so neither does post
		}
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
		for _, n := range append(slices.Clip(config.SystemNever), base) {
			if config.Within(resolved, n) || config.Within(n, resolved) {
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
	ms, err := r.Snap.Plan(ctx, r.name(s.Name), s.Paths)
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
		// an hours-long upload: stop for seconds, snapshot, start.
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
	if p.Stats.Files == 0 { // how an unmounted share looks: nothing to back up
		return errors.New("the source is empty, not backed up: is the share mounted?")
	}
	// a missed band does not skip the backup: older snapshots stay, and the set failing afterwards is the alert
	p.err = errors.Join(p.err, checkSanity(p.set.Sanity, p.Stats, last))
	if r.Copy == "" {
		p.ExcludeFile, err = r.writeExcludes(p.set, p.Paths)
	}
	return err
}

// Finish runs the post hook unless it already ran, deletes the snapshots and,
// when backupErr is nil, records the stats as the set's last success. It
// returns what Prepare kept: a shrink is so reported once, against the last backup. It keeps
// going after ctx is done (SIGTERM): post restarts what pre stopped.
func (r *Runner) Finish(ctx context.Context, p *Prepared, backupErr error) error {
	ctx = context.WithoutCancel(ctx)
	errs := []error{p.err}
	if !p.postDone {
		errs = append(errs, r.post(ctx, p, backupErr))
	}
	errs = append(errs, p.cleanup())
	if backupErr == nil && !r.DryRun {
		errs = append(errs, state.Write(r.statsPath(p.set.Name), p.Stats))
	}
	return errors.Join(errs...)
}

func (r *Runner) statsPath(set string) string {
	return filepath.Join(state.Dir(r.BaseDir), "set-"+r.name(set)+".json")
}

// name is the set's snapshot slot and stats name for this copy.
func (r *Runner) name(set string) string {
	if r.Copy == "" {
		return set
	}
	return set + "." + r.Copy
}

func (r *Runner) post(ctx context.Context, p *Prepared, result error) error {
	p.postDone = true
	res := "ok"
	if result != nil {
		res = "fail"
	}
	err := r.hook(ctx, p, "post", p.set.PostHook, "HOOK_RESULT="+res)
	if p.lock != nil {
		_ = p.lock.Close()
		p.lock = nil
	}
	return err
}

func (r *Runner) hook(ctx context.Context, p *Prepared, name, rel string, env ...string) error {
	if rel == "" {
		return nil
	}
	env = append([]string{
		"SET_NAME=" + p.set.Name,
		"SNAPSHOT_PATH=" + strings.Join(p.Paths, ":"), // pre: where the snapshot will be
		"SET_PATHS=" + strings.Join(p.set.Paths, ":"), // the live paths: the pre hook runs before the snapshot exists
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
			return st, fmt.Errorf("count files: %w", err)
		}
	}
	return st, nil
}

// checkSanity compares a walk with the band and the last success.
func checkSanity(s config.Sanity, cur, last Stats) error {
	var errs []error
	if cur.Files < int64(s.MinFiles) {
		errs = append(errs, fmt.Errorf("smaller than expected: %d files, min_files is %d (this does not stop the backup)", cur.Files, s.MinFiles))
	}
	if cur.Bytes < s.MinBytes {
		errs = append(errs, fmt.Errorf("smaller than expected: %d bytes, min_bytes is %d (this does not stop the backup)", cur.Bytes, s.MinBytes))
	}
	for _, m := range []struct {
		name      string
		cur, last int64
	}{{"files", cur.Files, last.Files}, {"bytes", cur.Bytes, last.Bytes}} {
		if s.MaxShrinkPct > 0 && m.last > 0 && (m.last-m.cur)*100 > int64(s.MaxShrinkPct)*m.last {
			errs = append(errs, fmt.Errorf("smaller than expected: %s shrank from %d to %d since the last success, max_shrink_pct is %d (this does not stop the backup)",
				m.name, m.last, m.cur, s.MaxShrinkPct))
		}
	}
	return errors.Join(errs...)
}

// writeExcludes writes the never patterns plus the set's exclude_file, with
// absolute patterns moved from the configured paths to the backed-up ones and
// the other lines anchored below them.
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
	// Escaped: a [ or $ in a folder's name is not a pattern or a variable.
	esc := make([]string, len(paths))
	for i, p := range paths {
		esc[i] = strings.ReplaceAll(engine.EscapePattern(p), "$", "$$")
	}
	for _, p := range esc {
		b.WriteString(p + "/**/" + snapshot.Dir + "\n")
	}
	if s.ExcludeFile != "" {
		data, err := os.ReadFile(filepath.Join(r.BaseDir, s.ExcludeFile))
		if err != nil {
			return "", fmt.Errorf("exclude_file: %w", err)
		}
		for line := range strings.Lines(string(data)) {
			pat := strings.TrimSpace(mapPattern(strings.TrimRight(line, "\r\n"), s.Paths, esc))
			neg := ""
			if strings.HasPrefix(pat, "!") {
				neg, pat = "!", pat[1:]
			}
			// A leading $VAR stays as written: restic expands it later, and an unset one
			// would leave <path>/**/, which excludes the whole set.
			if pat == "" || strings.HasPrefix(pat, "#") || strings.HasPrefix(pat, "/") || strings.HasPrefix(pat, "$") {
				b.WriteString(neg + pat + "\n")
				continue
			}
			// Anchored too: a bare name also matches a directory above the set's path
			// and restic would save the set empty.
			for _, p := range esc {
				b.WriteString(neg + p + "/**/" + pat + "\n")
			}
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
		if config.Within(pat, p) && (best < 0 || len(p) > len(from[best])) { //nolint:gosec // best is a past index of from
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

// RsyncExcludes returns the rsync --exclude arguments for a copy of s.Paths[i]
// as <path>/: the never names, then the exclude_file lines. It accepts only the
// lines rsync reads as restic does, so the two copies hold the same files: a
// name with * and no /, or an absolute path without wildcards, which applies
// to the path it lies under. Any other line is an error naming it.
func RsyncExcludes(baseDir string, s config.Set, i int) ([]string, error) {
	var args []string
	for _, n := range never {
		args = append(args, "--exclude="+n)
	}
	if s.ExcludeFile == "" {
		return args, nil
	}
	data, err := os.ReadFile(filepath.Join(baseDir, s.ExcludeFile)) //nolint:gosec // exclude_file is checked to stay under base_dir
	if err != nil {
		return nil, fmt.Errorf("exclude_file: %w", err)
	}
	var errs []error
	for n, line := range strings.Split(string(data), "\n") {
		pat := strings.TrimSpace(line)
		path := filepath.Clean(pat)
		switch {
		case pat == "" || strings.HasPrefix(pat, "#"):
		case !strings.ContainsAny(pat, "/?[]\\!$") && !strings.Contains(pat, "**") && !strings.HasPrefix(pat, "+ ") && !strings.HasPrefix(pat, "- "):
			args = append(args, "--exclude="+pat) // a name, anywhere below the path
		case strings.HasPrefix(pat, "/") && !strings.ContainsAny(pat, "*?[]\\!$") && path != s.Paths[i]:
			if config.Within(path, s.Paths[i]) { // anchored at the top of the copy
				args = append(args, "--exclude="+strings.TrimPrefix(path, s.Paths[i]))
			}
		default:
			errs = append(errs, fmt.Errorf("%s line %d: %q: the disk copy takes only a name with * and no /, or an absolute path without wildcards below a set path", s.ExcludeFile, n+1, pat))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return args, nil
}

// Drift returns the top-level entries of the drift roots that no set path,
// never entry or unmonitored_paths path covers. An entry counts as covered when it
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
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			p := filepath.Join(root, e.Name())
			if !slices.Contains(never, e.Name()) &&
				!slices.ContainsFunc(covered, func(c string) bool { return config.Within(p, c) || config.Within(c, p) }) {
				found = append(found, p)
			}
		}
	}
	return found, errors.Join(errs...)
}
