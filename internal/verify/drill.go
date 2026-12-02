package verify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/snapshot"
)

// errDrill means a restored file differs from its unchanged source file.
var errDrill = errors.New("drill: restored content differs from the source")

// errEscrow means the remote config or keys differ from the escrow copy.
var errEscrow = errors.New("drill: repo config or keys differ from the escrow copy")

// DrillResult is the drill of one set.
type DrillResult struct {
	Set        string
	Snapshot   string
	Compared   int      // restored files equal to their unchanged source
	Skipped    int      // source changed since the snapshot, or the file is not in it (excluded, newer)
	Mismatches []string // source paths whose restored content differs
}

// sample is a source file and where restic stores it.
type sample struct {
	src, restic string
	size        int64
}

// Drill restores verify.drill_files random files (at most verify.drill_bytes)
// of the latest snapshot of each set of this repo into <base_dir>/restore/.drill,
// compares each with its source file when the source's size and mtime equal
// the restored ones (restic restores the snapshot's mtime), and deletes the
// scratch dir. Files are sampled from the live source, so ones that are not
// in the snapshot count as skipped.
// shortcut: engine.Restore has no --verify; the sha256 comparison with the source covers it for unchanged files. Add --verify to Engine.Restore when the integrators touch it.
func (r *Repo) Drill(ctx context.Context, sets []config.Set) ([]DrillResult, error) {
	// a fixed name no set can take (set names have no dot), so a drill killed hard leaves at most one sample behind
	scratch := filepath.Join(r.BaseDir, "restore", ".drill")
	if err := os.RemoveAll(scratch); err != nil {
		return nil, fmt.Errorf("drill: %w", err)
	}
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		return nil, fmt.Errorf("drill: %w", err)
	}
	defer os.RemoveAll(scratch)
	var res []DrillResult
	var errs []error
	for _, s := range sets {
		if s.Repo != r.Name {
			continue
		}
		d, err := r.drillSet(ctx, s, filepath.Join(scratch, s.Name))
		if err != nil {
			errs = append(errs, fmt.Errorf("drill set %s: %w", s.Name, err))
			if ctx.Err() != nil || exitcode.Code(err) == exitcode.Transport {
				break
			}
			continue
		}
		res = append(res, *d)
		if len(d.Mismatches) > 0 {
			errs = append(errs, &exitcode.Error{
				Code: exitcode.Fail,
				Err:  fmt.Errorf("set %s: %w: %s", s.Name, errDrill, strings.Join(d.Mismatches, ", ")),
			})
		}
	}
	return res, errors.Join(errs...)
}

func (r *Repo) drillSet(ctx context.Context, s config.Set, target string) (*DrillResult, error) {
	snaps, err := r.Engine.Snapshots(ctx, "--tag", s.Name)
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 {
		return nil, errors.New("no snapshot")
	}
	latest := slices.MaxFunc(snaps, func(a, b engine.Snapshot) int { return a.Time.Compare(b.Time) })
	roots, err := resticPaths(ctx, s)
	if err != nil {
		return nil, err
	}
	for _, rt := range roots {
		if !slices.Contains(latest.Paths, rt[1]) {
			return nil, fmt.Errorf("snapshot %s does not hold %s: set paths changed since", latest.ID, rt[1])
		}
	}
	files, err := sampleFiles(ctx, roots, r.Verify.DrillFiles, r.Verify.DrillBytes)
	if err != nil {
		return nil, err
	}
	d := &DrillResult{Set: s.Name, Snapshot: latest.ID}
	if len(files) == 0 {
		return d, nil
	}
	include := make([]string, len(files))
	for i, f := range files {
		include[i] = escapePattern(f.restic)
	}
	if err := r.Engine.Restore(ctx, latest.ID, target, include...); err != nil {
		return nil, err
	}
	for _, f := range files {
		same, compared, err := compareFile(f.src, filepath.Join(target, f.restic))
		switch {
		case err != nil:
			return nil, err
		case !compared:
			d.Skipped++
		case same:
			d.Compared++
		default:
			d.Mismatches = append(d.Mismatches, f.src)
		}
	}
	return d, nil
}

// resticPaths pairs each set path (symlinks resolved) with the path restic
// stored it under: its fixed snapshot location for a btrfs set, else itself.
func resticPaths(ctx context.Context, s config.Set) ([][2]string, error) {
	if s.Snapshot == "btrfs" {
		var b snapshot.Btrfs
		ms, err := b.Plan(ctx, s.Name, s.Paths)
		if err != nil {
			return nil, err
		}
		roots := make([][2]string, len(ms))
		for i, m := range ms {
			roots[i] = [2]string{m.Src, m.Path}
		}
		return roots, nil
	}
	roots := make([][2]string, len(s.Paths))
	for i, p := range s.Paths {
		src, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, fmt.Errorf("path: %w", err)
		}
		roots[i] = [2]string{src, src}
	}
	return roots, nil
}

// sampleFiles picks up to n random regular files of at most maxBytes in
// total below the source roots (reservoir sampling over one walk).
// shortcut: the set's excludes are not applied, so excluded files are drawn and then skipped; apply state/exclude-<set>.txt if skips crowd out compares.
func sampleFiles(ctx context.Context, roots [][2]string, n int, maxBytes int64) ([]sample, error) {
	var res []sample
	seen := 0
	for _, rt := range roots {
		err := filepath.WalkDir(rt[0], func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p != rt[0] && errors.Is(err, fs.ErrNotExist) {
					return nil // vanished from a live source
				}
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if d.IsDir() && d.Name() == snapshot.Dir {
				return fs.SkipDir
			}
			if !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if err != nil || fi.Size() > maxBytes {
				return nil //nolint:nilerr // vanished or too big for the cap: not a candidate
			}
			sm := sample{src: p, restic: rt[1] + strings.TrimPrefix(p, rt[0]), size: fi.Size()}
			seen++
			if len(res) < n {
				res = append(res, sm)
			} else if i := rand.IntN(seen); i < n { //nolint:gosec // sampling, not security
				res[i] = sm
			}
			return nil
		})
		if err != nil {
			return nil, fmt.Errorf("drill sample: %w", err)
		}
	}
	rand.Shuffle(len(res), func(i, j int) { res[i], res[j] = res[j], res[i] }) //nolint:gosec // sampling, not security
	var total int64
	return slices.DeleteFunc(res, func(s sample) bool {
		if total+s.size > maxBytes {
			return true
		}
		total += s.size
		return false
	}), nil
}

// escapePattern quotes restic pattern metacharacters so the include matches
// only path. It works on bytes: a name that is not UTF-8 must pass through as it is.
func escapePattern(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

// compareFile reports whether restored equals src. compared is false, and
// the file is skipped, when either is missing or src's size or mtime changed
// since the snapshot.
func compareFile(src, restored string) (same, compared bool, err error) {
	rf, err := os.Lstat(restored)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("drill: %w", err)
	}
	sf, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("drill: %w", err)
	}
	if !sf.Mode().IsRegular() || sf.Size() != rf.Size() || !sf.ModTime().Equal(rf.ModTime()) {
		return false, false, nil
	}
	a, err := fileSum(src)
	if err != nil {
		return false, false, err
	}
	b, err := fileSum(restored)
	if err != nil {
		return false, false, err
	}
	return a == b, true, nil
}

func fileSum(path string) ([32]byte, error) {
	var sum [32]byte
	f, err := os.Open(path) //nolint:gosec // drill paths are built from the set and scratch dir
	if err != nil {
		return sum, fmt.Errorf("drill: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return sum, fmt.Errorf("drill: %w", err)
	}
	copy(sum[:], h.Sum(nil))
	return sum, nil
}

// CompareEscrow compares the remote config and keys/* byte for byte with the
// escrow copies in state/escrow/<repo>/config and state/escrow/<repo>/keys/<id>.
// It returns false without error when that directory does not exist.
func (r *Repo) CompareEscrow(ctx context.Context) (bool, error) {
	dir := filepath.Join(r.StateDir, "escrow", r.Name)
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	local := map[string][]byte{}
	cfg, err := os.ReadFile(filepath.Join(dir, "config")) //nolint:gosec // path is built from base_dir
	if err != nil {
		return false, fmt.Errorf("escrow %s: %w", r.Name, err)
	}
	local["config"] = cfg
	keys, err := os.ReadDir(filepath.Join(dir, "keys"))
	if err != nil {
		return false, fmt.Errorf("escrow %s: %w", r.Name, err)
	}
	for _, k := range keys {
		b, err := os.ReadFile(filepath.Join(dir, "keys", k.Name())) //nolint:gosec // entry of the escrow dir
		if err != nil {
			return false, fmt.Errorf("escrow %s: %w", r.Name, err)
		}
		local["keys/"+k.Name()] = b
	}
	ids, err := r.Engine.List(ctx, "keys")
	if err != nil {
		return false, fmt.Errorf("escrow %s: %w", r.Name, err)
	}
	remote := []string{"config"}
	for _, id := range ids {
		remote = append(remote, "keys/"+id)
	}
	var diffs []string
	for _, p := range remote {
		want, ok := local[p]
		if !ok {
			diffs = append(diffs, p+" (not in escrow)")
			continue
		}
		delete(local, p)
		var got bytes.Buffer
		if err := r.Rclone(ctx, nil, &got, "cat", r.Remote+"/"+p); err != nil {
			return false, fmt.Errorf("escrow %s: %w", r.Name, err)
		}
		if !bytes.Equal(got.Bytes(), want) {
			diffs = append(diffs, p+" (differs)")
		}
	}
	for _, p := range slices.Sorted(maps.Keys(local)) {
		diffs = append(diffs, p+" (missing remotely)")
	}
	if len(diffs) > 0 {
		return true, &exitcode.Error{
			Code: exitcode.Fail,
			Err:  fmt.Errorf("repo %s: %w: %s", r.Name, errEscrow, strings.Join(diffs, ", ")),
		}
	}
	return true, nil
}
