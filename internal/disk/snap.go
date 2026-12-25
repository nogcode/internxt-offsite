package disk

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/snapshot"
)

const (
	maxPrune     = 10 // snapshots deleted per run at most: a wrong rule or clock costs at most this many
	minSnapshots = 3  // snapshots never pruned below
)

// ErrDamaged is the failure of every copy to a disk whose last scrub found uncorrectable errors.
var ErrDamaged = errors.New("the last scrub of this disk found uncorrectable errors: dmesg names the damaged files; " +
	"delete them from data/ and from the snapshots holding them, and the next copy rewrites them; " +
	"copies fail until a scrub ends clean, and the disk command scrubs again at once")

// Snapshot makes snap/<date of now>, a read-only snapshot of data. One that
// exists stays, unless replace: it is then of a copy that was not complete.
func Snapshot(ctx context.Context, mp string, now time.Time, replace bool) error {
	day := filepath.Join(mp, "snap", now.Format(time.DateOnly))
	switch _, err := os.Lstat(day); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil || !replace:
		return err
	default:
		if err := (&snapshot.Btrfs{}).Remove(ctx, day); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(day), 0o750); err != nil {
		return err
	}
	_, err := run(ctx, false, "btrfs", "subvolume", "snapshot", "-r", filepath.Join(mp, "data"), day)
	return err
}

// Prune deletes, oldest first, the snapshots the retention does not keep: at
// most maxPrune, never leaving fewer than minSnapshots, and only read-only
// snapshots. It returns the dates deleted.
func Prune(ctx context.Context, mp string, daily, weekly, monthly int) (deleted []string, err error) {
	entries, err := os.ReadDir(filepath.Join(mp, "snap"))
	if err != nil {
		return nil, err
	}
	var snaps []string // ReadDir sorts by name: oldest first
	for _, e := range entries {
		if isDate(e.Name()) {
			snaps = append(snaps, e.Name())
		}
	}
	kept := keep(snaps, daily, weekly, monthly)
	if len(kept) == 0 {
		return nil, errors.New("prune: the retention keeps no snapshot, so none was deleted: check disk.retention")
	}
	var errs []error
	for _, s := range snaps {
		if len(deleted) >= min(maxPrune, len(snaps)-minSnapshots) || ctx.Err() != nil {
			break
		}
		if slices.Contains(kept, s) {
			continue
		}
		if err := (&snapshot.Btrfs{}).Remove(ctx, filepath.Join(mp, "snap", s)); err != nil {
			errs = append(errs, fmt.Errorf("prune: %w", err))
			continue
		}
		deleted = append(deleted, s)
	}
	return deleted, errors.Join(errs...)
}

// keep returns the names to keep, newest first: newest to oldest, a date is
// kept when it is among the first daily dates, or the first one seen of its
// ISO week while fewer than weekly weeks are kept, or of its month while
// fewer than monthly months are. Names that are not dates are left out.
func keep(names []string, daily, weekly, monthly int) []string {
	dates := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return !isDate(n) })
	slices.Sort(dates)
	dates = slices.Compact(dates)
	weeks, months := map[[2]int]bool{}, map[[2]int]bool{}
	var kept []string
	for _, n := range slices.Backward(dates) {
		t, _ := time.Parse(time.DateOnly, n)
		y, w := t.ISOWeek()
		week, month := [2]int{y, w}, [2]int{t.Year(), int(t.Month())}
		k := false
		if daily > 0 {
			daily--
			k = true
		}
		if !weeks[week] && len(weeks) < weekly {
			weeks[week] = true
			k = true
		}
		if !months[month] && len(months) < monthly {
			months[month] = true
			k = true
		}
		if k {
			kept = append(kept, n)
		}
	}
	return kept
}

// isDate reports whether n is a real date written YYYY-MM-DD, nothing else.
func isDate(n string) bool {
	_, err := time.Parse(time.DateOnly, n)
	return err == nil
}

// Scrub reads the whole disk at mp and checks it, going on with a scrub that
// was cut before. damaged says it found uncorrectable errors, in this part or
// an earlier one. When ctx ends the scrub is cancelled.
func Scrub(ctx context.Context, mp string) (damaged bool, err error) {
	if err = scrub(ctx, mp, "resume"); exitCode(err) == 2 { // nothing to go on with
		err = scrub(ctx, mp, "start")
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if exitCode(err) == 3 {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	// a resumed scrub exits 0 whatever the part before the cut found
	out, err := run(ctx, false, "btrfs", "scrub", "status", "-R", mp)
	if err != nil {
		return false, err
	}
	_, n, ok := strings.Cut(string(out), "uncorrectable_errors:")
	if f := strings.Fields(n); ok && len(f) > 0 {
		return f[0] != "0", nil
	}
	return false, errors.New("btrfs scrub status gives no count of uncorrectable errors")
}

// scrub runs btrfs scrub start or resume to its end, or cancels it when ctx ends.
func scrub(ctx context.Context, mp, verb string) (err error) {
	// not killed with ctx: the kernel holds a killed btrfs until the scrub ends, hours later
	bg := context.WithoutCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		_, err = run(bg, true, "btrfs", "scrub", verb, "-B", "-d", mp)
	}()
	select {
	case <-ended:
	case <-ctx.Done():
		for stopped := false; !stopped; {
			_, _ = run(bg, false, "btrfs", "scrub", "cancel", mp) // fails until the kernel has begun the scrub
			select {
			case <-ended:
				stopped = true
			case <-time.After(time.Second):
			}
		}
	}
	return err
}
