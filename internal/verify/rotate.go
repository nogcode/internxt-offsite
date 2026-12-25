package verify

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// errCoverage means a data subset has gone more than T weeks without a pass.
var errCoverage = errors.New("some data was not reread within the cycle")

// subset returns this week's subset n of T: a week counter since the epoch that never wraps.
func subset(now time.Time, t int) int {
	return int(now.Unix()/int64(week/time.Second)%int64(t)) + 1
}

// T is the number of subsets the repo's data is read in: 1 for a verify.full_reread_repos repo.
func (r *Repo) T() int {
	if slices.Contains(r.Verify.FullRead, r.Name) {
		return 1
	}
	return r.Verify.SubsetT
}

// entry is one line of state/verify-subsets.tsv: repo, n/T, RFC 3339 time, ok|fail.
type entry struct {
	repo string
	n, t int
	at   time.Time
	ok   bool
}

func (r *Repo) subsetsPath() string { return filepath.Join(r.StateDir, "verify-subsets.tsv") }

func readEntries(path string) ([]entry, error) {
	f, err := os.Open(path) //nolint:gosec // path is built from base_dir
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("verify subsets: %w", err)
	}
	defer f.Close()
	var es []entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if e, ok := parseEntry(sc.Text()); ok {
			es = append(es, e)
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("verify subsets: %w", err)
	}
	return es, nil
}

// parseEntry rejects anything malformed, such as a line torn by a crash.
func parseEntry(line string) (entry, bool) {
	f := strings.Split(line, "\t")
	if len(f) != 4 || (f[3] != "ok" && f[3] != "fail") {
		return entry{}, false
	}
	var e entry
	if n, err := fmt.Sscanf(f[1], "%d/%d", &e.n, &e.t); n != 2 || err != nil || e.n < 1 || e.n > e.t {
		return entry{}, false
	}
	at, err := time.Parse(time.RFC3339, f[2])
	if err != nil {
		return entry{}, false
	}
	e.repo, e.at, e.ok = f[0], at, f[3] == "ok"
	return e, true
}

// next is the subset to check: the failed one again when the last attempt
// failed, else the one after the last pass (the cursor advances only on
// success, so a failed or skipped week delays the cycle instead of skipping a
// subset). The epoch-week counter only picks the start of a cycle with this T.
func next(es []entry, repo string, t int, now time.Time) int {
	for _, e := range slices.Backward(es) {
		if e.repo == repo && e.t == t {
			if !e.ok {
				return e.n
			}
			return e.n%t + 1
		}
	}
	return subset(now, t)
}

// coverageWeeks is the most whole weeks any subset 1..t of repo has gone
// without a pass. A subset never passed counts from the first attempt with
// this T (changing T restarts the cycle); without attempts it is -1.
func coverageWeeks(es []entry, repo string, t int, now time.Time) int {
	var start time.Time
	last := make([]time.Time, t+1)
	for _, e := range es {
		if e.repo != repo || e.t != t {
			continue
		}
		if start.IsZero() {
			start = e.at
		}
		if e.ok && e.at.After(last[e.n]) {
			last[e.n] = e.at
		}
	}
	if start.IsZero() {
		return -1
	}
	oldest := now
	for _, at := range last[1:] {
		if at.IsZero() {
			at = start
		}
		if at.Before(oldest) {
			oldest = at
		}
	}
	return int(now.Sub(oldest) / week)
}

// CoverageWeeks is the coverage age metric: the most weeks any data subset
// of the repo has gone without a passing check, or -1 before the first one.
func (r *Repo) CoverageWeeks(now time.Time) (int, error) {
	es, err := readEntries(r.subsetsPath())
	return coverageWeeks(es, r.Name, r.T(), now), err
}

// Rotate runs the data check of a verify: check --read-data for a full_reread_repos repo,
// else --read-data-subset n/T with n from next. Never --with-cache: restic
// would read the tree packs from its cache instead of from Internxt. It logs
// the attempt to state/verify-subsets.tsv and returns the "n/T" it checked.
// errCoverage joins the result when the coverage age exceeds T weeks.
func (r *Repo) Rotate(ctx context.Context, now time.Time) (string, error) {
	t := r.T()
	es, err := readEntries(r.subsetsPath())
	if err != nil {
		return "", err
	}
	n := next(es, r.Name, t, now)
	label := fmt.Sprintf("%d/%d", n, t)
	args := []string{"--read-data"}
	if t > 1 {
		args = []string{"--read-data-subset", label}
	}
	_, checkErr := r.Engine.Check(ctx, args...)
	if checkErr != nil {
		checkErr = fmt.Errorf("reread %s %s: %w", r.Name, label, checkErr)
	}
	if cut(ctx, checkErr) {
		return label, checkErr
	}
	result := "ok"
	if checkErr != nil {
		result = "fail"
	}
	f, err := openAppend(r.subsetsPath())
	if err != nil {
		return label, errors.Join(checkErr, err)
	}
	_, werr := fmt.Fprintf(f, "%s\t%s\t%s\t%s\n", r.Name, label, now.UTC().Format(time.RFC3339), result)
	werr = errors.Join(werr, f.Sync(), f.Close())
	if werr != nil {
		return label, errors.Join(checkErr, fmt.Errorf("verify subsets: %w", werr))
	}
	es = append(es, entry{repo: r.Name, n: n, t: t, at: now.UTC().Truncate(time.Second), ok: checkErr == nil})
	if w := coverageWeeks(es, r.Name, t, now); w > t {
		checkErr = errors.Join(checkErr, &exitcode.Error{
			Code: exitcode.Fail,
			Err:  fmt.Errorf("repo %s: %w (%d weeks, limit %d)", r.Name, errCoverage, w, t),
		})
	}
	return label, checkErr
}
