package disk

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ErrInterrupted means the copy was stopped by a signal: the action stops.
var ErrInterrupted = errors.New("interrupted")

const (
	massShare = 4   // more than a quarter of the files rewritten or deleted is a mass change
	massMin   = 100 // and at least this many
	maxDelete = 1000
)

// Stats are rsync's counts of regular files for one copy.
type Stats struct {
	Files       int64 // in the source
	Created     int64 // new on the disk
	Deleted     int64 // deleted from the disk
	Transferred int64 // written: new or changed
	Bytes       int64 // of the files in the source
}

// MassChange is an error when the copy rewrote or deleted more than a
// quarter of the files already on the disk, and at least massMin. A first
// copy to an empty destination changes none of them, so it never counts.
func (s Stats) MassChange() error {
	before := s.Files - s.Created + s.Deleted
	changed := max(s.Transferred-s.Created, 0) + s.Deleted
	if changed < massMin || changed*massShare <= before {
		return nil
	}
	return fmt.Errorf("%d of the %d files on the disk were rewritten or deleted, more than a quarter: "+
		"ransomware or a mistake at the source looks like this; no old snapshot was deleted, check the source before the next copy", changed, before)
}

// Rsync copies src, a folder or a file, to dst. excludes are rsync
// arguments. dryRun copies nothing and counts the same. Files vanishing
// while copying (exit 24) are fine; a signal gives ErrInterrupted.
func Rsync(ctx context.Context, src, dst string, excludes []string, dryRun bool) (Stats, error) {
	fi, err := os.Stat(src)
	if err != nil {
		return Stats{}, err
	}
	if fi.IsDir() {
		src, dst = src+"/", dst+"/"
	}
	// sr: on both sides. --delete-excluded leaves a rule without them out of the receiver, which then
	// tries to remove the label a kernel with SMACK puts on each new file, and fails (exit 23)
	args := []string{"-aHAX", "--numeric-ids", "--delete", "--delete-excluded", "--filter=-xsr security.*", "--stats", "--no-h"}
	args = append(args, excludes...)
	if dryRun {
		args = append(args, "-n")
	} else if err := os.MkdirAll(filepath.Dir(dst), 0o750); err != nil {
		return Stats{}, err
	}
	out, err := run(ctx, true, "rsync", append(args, src, dst)...)
	st := parseStats(out)
	switch {
	case err == nil || exitCode(err) == 24:
		return st, nil
	case ctx.Err() != nil || exitCode(err) == 20:
		return st, fmt.Errorf("%w: %w", ErrInterrupted, err)
	}
	return st, err
}

// parseStats reads the lines of rsync --stats --no-h it needs.
func parseStats(out []byte) Stats {
	var s Stats
	num := func(v string) int64 {
		f := strings.Fields(v)
		if len(f) == 0 {
			return 0
		}
		n, _ := strconv.ParseInt(strings.TrimRight(f[0], ",)"), 10, 64)
		return n
	}
	reg := func(v string) int64 { // "1502 (reg: 1500, dir: 2)"; "0" has no parentheses
		_, r, _ := strings.Cut(v, "reg: ")
		return num(r)
	}
	for line := range strings.Lines(string(out)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), ": ")
		switch k {
		case "Number of files":
			s.Files = reg(v)
		case "Number of created files":
			s.Created = reg(v)
		case "Number of deleted files":
			s.Deleted = reg(v)
		case "Number of regular files transferred":
			s.Transferred = num(v)
		case "Total file size":
			s.Bytes = num(v)
		}
	}
	return s
}

// Cloud syncs account ("name:" or "name:Folder") to dst with the rclone
// binary and its config conf, excluding exclude. An account
// that lists nothing is not synced: that would empty its copy.
func Cloud(ctx context.Context, rclone, conf, account, dst string, exclude []string, dryRun bool) error {
	if err := Listed(ctx, rclone, conf, account); err != nil {
		return err
	}
	args := []string{"--config", conf, "sync", account, dst, "--max-delete", strconv.Itoa(maxDelete)}
	for _, e := range exclude {
		args = append(args, "--exclude", e)
	}
	// first without writing: --max-delete alone stops after 1000 deletes, and each copy would make 1000 more.
	// -q keeps the reason among the last lines of stderr
	_, err := run(ctx, true, rclone, append(slices.Clone(args), "--dry-run", "-q")...)
	if err == nil && !dryRun {
		_, err = run(ctx, true, rclone, args...)
	}
	if err != nil && strings.Contains(err.Error(), "max-delete threshold reached") {
		return fmt.Errorf("%s: the sync would delete more than %d files, so it stopped: check the account, then sync it by hand with the rclone command: %w", account, maxDelete, err)
	}
	return err
}

// Count returns the regular files below dir and their bytes.
func Count(ctx context.Context, dir string) (files, bytes int64, err error) {
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err = cmp.Or(err, ctx.Err()); err != nil || !d.Type().IsRegular() {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			files++
			bytes += fi.Size()
		}
		return err
	})
	return files, bytes, err
}

// Listed is an error when account lists nothing: it is then not synced, since
// a sync from an empty listing would empty its copy.
func Listed(ctx context.Context, rclone, conf, account string) error {
	out, err := run(ctx, false, rclone, "--config", conf, "lsf", "--max-depth", "1", account)
	if err == nil && len(bytes.TrimSpace(out)) == 0 {
		err = fmt.Errorf("%s lists nothing, so it is not synced: a sync from an empty listing would empty its copy", account)
	}
	return err
}
