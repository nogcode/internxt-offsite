// Package verify proves what reached Internxt: read-back of every uploaded
// file (sha256 == name), restic's structural check, the weekly data-subset
// rotation and the restore drill (ADR-002 §9). Nothing here deletes remote data.
package verify

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

// ErrMismatch means a remote file's sha256 is not its name: corruption or
// truncation on the remote. It is critical; the file is never deleted here.
var ErrMismatch = errors.New("read-back: sha256 differs from the file name")

// ErrLag means packs stayed unverified longer than verify.seed_lag_weeks.
var ErrLag = errors.New("read-back: packs unverified longer than verify.seed_lag_weeks")

// Critical reports whether err must be notified as critical (a read-back mismatch).
func Critical(err error) bool { return errors.Is(err, ErrMismatch) }

const week = 7 * 24 * time.Hour

var (
	idRE   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	authRE = regexp.MustCompile(transport.AuthPattern)
)

// Repo verifies one repo. New fills every field; tests may override them.
type Repo struct {
	Name     string
	Engine   *engine.Engine // restic for list, check, snapshots and restore; its Rclone and Env for downloads
	Remote   string         // rclone path of the repo, "inxt:<repos.remote>"
	BaseDir  string
	StateDir string
	Verify   config.Verify
}

func New(c *config.Config, repo string) (*Repo, error) {
	e, err := engine.New(c, repo)
	if err != nil {
		return nil, fmt.Errorf("verify: %w", err)
	}
	return &Repo{
		Name:     repo,
		Engine:   e,
		Remote:   "inxt:" + c.Repos[repo].Remote,
		BaseDir:  c.General.BaseDir,
		StateDir: state.Dir(c.General.BaseDir),
		Verify:   c.Verify,
	}, nil
}

// rclone runs rclone with the engine's environment (RCLONE_CONFIG) and its
// bandwidth and rate limits. A failure is a transport error unless rclone
// reports the object missing (exit 3 or 4) or a rejected login (exitcode.Auth).
func (r *Repo) rclone(ctx context.Context, stdout io.Writer, args ...string) error {
	return r.rcloneIn(ctx, nil, stdout, args...)
}

func (r *Repo) rcloneIn(ctx context.Context, stdin io.Reader, stdout io.Writer, args ...string) error {
	e := r.Engine
	// same limits as the engine's serve restic: Internxt rate-limits, and downloads share the line
	args = append(args, "--bwlimit", e.BWLimit, "--timeout", "15m", "--contimeout", "1m",
		"--low-level-retries", "10", "--tpslimit", "3", "--tpslimit-burst", "3")
	cmd := exec.CommandContext(ctx, e.Rclone, args...) //nolint:gosec // fixed binary, args built here
	cmd.Env = e.Env
	cmd.Stdin = stdin
	cmd.Stdout = stdout
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.WaitDelay = time.Minute
	err := cmd.Run()
	if err == nil {
		return nil
	}
	msg := strings.TrimSpace(stderr.String())
	if len(msg) > 4<<10 {
		msg = msg[len(msg)-4<<10:]
	}
	var ee *exec.ExitError
	if ctx.Err() == nil && errors.As(err, &ee) && (ee.ExitCode() == 3 || ee.ExitCode() == 4) {
		return &exitcode.Error{Code: exitcode.Fail, Err: fmt.Errorf("rclone %s: %w\n%s", args[0], err, msg)}
	}
	if m := authRE.FindString(msg); m != "" {
		return &exitcode.Error{Code: exitcode.Auth, Err: fmt.Errorf("rclone %s: %s: %w\n%s", args[0], transport.AuthHint(m, e.Rclone, e.Env), err, msg)}
	}
	return &exitcode.Error{Code: exitcode.Transport, Err: fmt.Errorf("rclone %s: %w\n%s", args[0], err, msg)}
}

// Pack is one file under data/ as rclone lists it.
type Pack struct {
	ID   string
	Size int64     // size as rclone lsjson lists it
	Time time.Time // upload time
}

// Packs lists data/, oldest first. It reads the same listing as "restic list
// packs", plus the sizes and times the seed budget and lag need.
// shortcut: Time is the remote's modification time, assumed to be the upload time; track first-seen locally if the backend ever reports source mtimes.
func (r *Repo) Packs(ctx context.Context) ([]Pack, error) {
	var out bytes.Buffer
	if err := r.rclone(ctx, &out, "lsjson", "-R", "--files-only", "--no-mimetype", r.Remote+"/data"); err != nil {
		return nil, fmt.Errorf("list packs of %s: %w", r.Name, err)
	}
	var items []struct {
		Path    string
		Size    int64
		ModTime time.Time
	}
	if err := json.Unmarshal(out.Bytes(), &items); err != nil {
		return nil, fmt.Errorf("list packs of %s: %w", r.Name, err)
	}
	var packs []Pack
	for _, it := range items {
		id := filepath.Base(it.Path)
		if idRE.MatchString(id) && it.Path == id[:2]+"/"+id {
			packs = append(packs, Pack{ID: id, Size: it.Size, Time: it.ModTime})
		}
	}
	slices.SortFunc(packs, func(a, b Pack) int { return cmp.Or(a.Time.Compare(b.Time), strings.Compare(a.ID, b.ID)) })
	return packs, nil
}

func (r *Repo) verifiedPath() string {
	return filepath.Join(r.StateDir, "verified-packs-"+r.Name+".txt")
}

// metaPath lists the index and snapshot IDs already read back: only new ones are read (ADR-002 §9).
func (r *Repo) metaPath() string {
	return filepath.Join(r.StateDir, "verified-meta-"+r.Name+".txt")
}

func (r *Repo) sweptPath() string { return filepath.Join(r.StateDir, "read-back-swept-"+r.Name) }

// Swept reports whether a read-back after the seed's last tranche left nothing
// unverified (MarkSwept). Until then the read-back stays the budgeted sweep, so
// the backlog of the seed is not downloaded in one run.
func (r *Repo) Swept() (bool, error) {
	_, err := os.Stat(r.sweptPath())
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func (r *Repo) MarkSwept() error { return state.WriteFile(r.sweptPath(), nil) }

// ClearSwept removes the mark, if any: a set added to a swept repo seeds again,
// and its backlog must go through the budgeted sweep too.
func (r *Repo) ClearSwept() error {
	if err := os.Remove(r.sweptPath()); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// unverified returns the packs not in state/verified-packs-<repo>.txt, oldest first.
func (r *Repo) unverified(ctx context.Context) ([]Pack, []Pack, error) {
	packs, err := r.Packs(ctx)
	if err != nil {
		return nil, nil, err
	}
	done, err := readIDs(r.verifiedPath())
	if err != nil {
		return nil, nil, err
	}
	return packs, slices.DeleteFunc(slices.Clone(packs), func(p Pack) bool { return done[p.ID] }), nil
}

// SeedComplete reports whether every listed pack has been read back; seed-complete requires it.
func (r *Repo) SeedComplete(ctx context.Context) (bool, error) {
	_, todo, err := r.unverified(ctx)
	return len(todo) == 0, err
}

// ReadBackResult is what one ReadBack did.
type ReadBackResult struct {
	Packs      int       // packs read back
	Bytes      int64     // their listed bytes
	Meta       int       // index and snapshot files read back
	Unverified int       // packs still unverified afterwards
	Oldest     time.Time // upload time of the oldest of them; zero when none
	Mismatches []string  // repo-relative paths whose sha256 is not their name
}

// ReadBack downloads every unverified pack, or during the seed the oldest
// ones up to the daily budget, plus every index and snapshot file not read
// back before, and checks sha256 == name. Verified IDs are appended to the state files at once.
// It keeps going past a mismatch and then returns ErrMismatch (exit 1,
// Critical); ErrLag joins it when a pack is unverified past seed_lag_weeks.
// shortcut: the seed budget applies per call; the daily run calls it once a day.
func (r *Repo) ReadBack(ctx context.Context, seed bool, now time.Time) (*ReadBackResult, error) {
	packs, unverified, err := r.unverified(ctx)
	if err != nil {
		return nil, err
	}
	todo := unverified
	res := &ReadBackResult{}
	if seed {
		perDay, err := r.Verify.SeedDailyBytes()
		if err != nil {
			return nil, fmt.Errorf("verify.seed_daily_gb: %w", err)
		}
		todo = pick(unverified, cmp.Or(perDay, avgUpload(packs, now)))
	}
	f, err := openAppend(r.verifiedPath())
	if err != nil {
		return nil, err
	}
	defer f.Close()
	metaDone, err := readIDs(r.metaPath())
	if err != nil {
		return nil, err
	}
	fm, err := openAppend(r.metaPath())
	if err != nil {
		return nil, err
	}
	defer fm.Close()
	done := map[string]bool{}
	pack := map[string]Pack{}
	var paths []string // packs, then index and snapshot files not read back before
	for _, p := range todo {
		path := "data/" + p.ID[:2] + "/" + p.ID
		pack[path] = p
		paths = append(paths, path)
	}
	rec := func(path string, ok bool) error {
		id := filepath.Base(path)
		p, isPack := pack[path]
		if !isPack {
			res.Meta++
		}
		switch {
		case !ok:
			res.Mismatches = append(res.Mismatches, path)
		case !isPack:
			if _, err := fm.WriteString(id + "\n"); err != nil {
				return fmt.Errorf("verified meta: %w", err)
			}
		default:
			if _, err := f.WriteString(id + "\n"); err != nil {
				return fmt.Errorf("verified packs: %w", err)
			}
			if err := f.Sync(); err != nil { // a recorded ID is never read back again
				return fmt.Errorf("verified packs: %w", err)
			}
			done[id] = true
			res.Packs++
			res.Bytes += p.Size
		}
		return nil
	}
	// a transport failure stops the reads; mismatches found before it are still reported
	readErr := func() error {
		for _, kind := range []string{"index", "snapshots"} {
			ids, err := r.Engine.List(ctx, kind)
			if err != nil {
				return fmt.Errorf("read-back %s: %w", r.Name, err)
			}
			for _, id := range ids {
				if !metaDone[id] {
					paths = append(paths, kind+"/"+id)
				}
			}
		}
		left, err := r.hashsum(ctx, paths, rec)
		if err != nil {
			return err
		}
		for _, path := range left {
			ok, err := r.matches(ctx, path, filepath.Base(path))
			if err != nil {
				return err
			}
			if err := rec(path, ok); err != nil {
				return err
			}
		}
		return nil
	}()
	slices.Sort(res.Mismatches) // hashsum reports them as its downloads finish
	errs := []error{readErr}
	if len(res.Mismatches) > 0 {
		errs = append(errs, &exitcode.Error{Code: exitcode.Fail,
			Err: fmt.Errorf("repo %s: %w: %s", r.Name, ErrMismatch, strings.Join(res.Mismatches, ", "))})
	}
	lagged := 0
	for _, p := range unverified {
		if done[p.ID] {
			continue
		}
		if res.Oldest.IsZero() {
			res.Oldest = p.Time
		}
		res.Unverified++
		if now.Sub(p.Time) > time.Duration(r.Verify.SeedLagWeeks)*week {
			lagged++
		}
	}
	if lagged > 0 {
		errs = append(errs, &exitcode.Error{Code: exitcode.Fail,
			Err: fmt.Errorf("repo %s: %w: %d pack(s), oldest uploaded %s", r.Name, ErrLag, lagged, res.Oldest.Format(time.DateOnly))})
	}
	return res, errors.Join(errs...)
}

// pick returns the oldest packs whose sizes fit budget, and always at least
// one so a sweep moves even when one pack exceeds the budget.
func pick(packs []Pack, budget int64) []Pack {
	var sum int64
	for i, p := range packs {
		if sum += p.Size; i > 0 && sum > budget {
			return packs[:i]
		}
	}
	return packs
}

// avgUpload is the daily average of the bytes of the packs uploaded in the 7 days before now.
func avgUpload(packs []Pack, now time.Time) int64 {
	var sum int64
	for _, p := range packs {
		if now.Sub(p.Time) < week {
			sum += p.Size
		}
	}
	return sum / 7
}

// hashsum downloads paths in one rclone process, 4 at a time, and calls rec(path,
// sha256 == name) as each one finishes. One process instead of one rclone cat per
// file spares a start and a path lookup per file (bench 2026-11-28: ~6 s per pack).
// It returns the paths rclone gave no sum for, to read one by one with matches:
// rclone skips a missing file silently, and only matches tells truncation from a
// dropped connection.
func (r *Repo) hashsum(ctx context.Context, paths []string, rec func(path string, ok bool) error) ([]string, error) {
	if len(paths) == 0 {
		return nil, nil
	}
	want := map[string]bool{}
	for _, p := range paths {
		want[p] = true
	}
	var recErr error
	out := &lines{line: func(l string) error {
		sum, path, _ := strings.Cut(l, "  ")
		if !idRE.MatchString(sum) || !want[path] {
			return nil
		}
		delete(want, path)
		recErr = rec(path, sum == filepath.Base(path))
		return recErr
	}}
	// rclone's own failure is not returned: matches reads what it left and classifies the error
	_ = r.rcloneIn(ctx, strings.NewReader(strings.Join(paths, "\n")+"\n"), out,
		"hashsum", "sha256", "--download", "--checkers", "4", "--files-from", "-", r.Remote)
	if recErr != nil {
		return nil, recErr
	}
	return slices.DeleteFunc(paths, func(p string) bool { return !want[p] }), nil
}

// lines is a Writer that calls line with each complete line written to it.
type lines struct {
	buf  []byte
	line func(string) error
}

func (l *lines) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		err := l.line(string(l.buf[:i]))
		l.buf = l.buf[i+1:]
		if err != nil {
			return 0, err
		}
	}
}

// matches streams the remote file at path through sha256 and compares it with id.
// A body that ends before its declared length is read once more: a connection
// that dropped mid-read also ends it early. Ending early again at the same byte is a
// truncated file (a mismatch); anything else is the transport's failure.
func (r *Repo) matches(ctx context.Context, path, id string) (bool, error) {
	short := int64(-1) // bytes before the first early end
	for {
		h := &counted{Hash: sha256.New()}
		err := r.rclone(ctx, h, "cat", r.Remote+"/"+path)
		switch {
		case err == nil:
			return hex.EncodeToString(h.Sum(nil)) == id, nil
		case ctx.Err() == nil && strings.Contains(err.Error(), "unexpected EOF") && h.n == short:
			return false, nil
		case ctx.Err() == nil && strings.Contains(err.Error(), "unexpected EOF") && short < 0:
			short = h.n
			continue
		}
		return false, fmt.Errorf("read-back %s %s: %w", r.Name, path, err)
	}
}

// counted is a hash that counts the bytes written to it.
type counted struct {
	hash.Hash
	n int64
}

func (c *counted) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return c.Hash.Write(p)
}

// readIDs reads one ID per line; a missing file is empty and a torn last line is ignored.
func readIDs(path string) (map[string]bool, error) {
	f, err := os.Open(path) //nolint:gosec // path is built from base_dir
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("verified packs: %w", err)
	}
	defer f.Close()
	ids := map[string]bool{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if idRE.Match(sc.Bytes()) {
			ids[sc.Text()] = true
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("verified packs: %w", err)
	}
	return ids, nil
}

// openAppend opens path for appending (0600), creating its directory 0700.
func openAppend(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600) //nolint:gosec // path is built from base_dir
	if err != nil {
		return nil, fmt.Errorf("state: %w", err)
	}
	return f, nil
}

// Check runs restic check --with-cache: metadata consistency, not content.
// It goes through the append-only profile; its exclusive lock works there
// because serve restic --append-only still lets restic delete its own lock.
// The outcome goes to state/check-<repo>.json for Green.
func (r *Repo) Check(ctx context.Context) error {
	_, err := r.Engine.Check(ctx, "--with-cache")
	if err != nil {
		err = fmt.Errorf("check %s: %w", r.Name, err)
	}
	if werr := state.Write(r.checkPath(), checked{Time: time.Now().UTC(), OK: err == nil}); werr != nil {
		return errors.Join(err, werr)
	}
	return err
}

// checked is state/check-<repo>.json: the repo's last structural check.
type checked struct {
	Time time.Time `json:"time"`
	OK   bool      `json:"ok"`
}

func (r *Repo) checkPath() string { return filepath.Join(r.StateDir, "check-"+r.Name+".json") }

// Green returns nil when the repo's last structural check and its last
// read-data subset (state/verify-subsets.tsv) both passed, else why not;
// none recorded is not green.
func (r *Repo) Green() error {
	var c checked
	if err := state.Read(r.checkPath(), &c); err != nil {
		return err
	}
	switch {
	case c.Time.IsZero():
		return errors.New("no structural check recorded")
	case !c.OK:
		return fmt.Errorf("the last structural check failed (%s)", c.Time.Format(time.RFC3339))
	}
	es, err := readEntries(r.subsetsPath())
	if err != nil {
		return err
	}
	for _, e := range slices.Backward(es) {
		if e.repo != r.Name {
			continue
		}
		if !e.ok {
			return fmt.Errorf("the last read-data subset %d/%d failed (%s)", e.n, e.t, e.at.Format(time.RFC3339))
		}
		return nil
	}
	return errors.New("no read-data subset recorded")
}
