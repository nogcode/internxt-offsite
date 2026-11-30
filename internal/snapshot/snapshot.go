// Package snapshot takes Btrfs read-only snapshots of set paths at fixed locations.
//
// A snapshot must live on the source's filesystem, and base_dir may be on
// another volume, so snapshots go to <mount point>/.offsite-snap/<set>/<i>
// not to <base_dir>/snap. The location is fixed per set path
// because restic finds the parent snapshot by host and paths.
package snapshot

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Dir is the snapshot directory name at the root of each source volume.
const Dir = ".offsite-snap"

const subvolRootIno = 256 // BTRFS_FIRST_FREE_OBJECTID: inode of every subvolume root

// Btrfs snapshots set paths with the btrfs CLI. The zero value is ready to use.
type Btrfs struct {
	Bin       string // btrfs binary; "btrfs" from PATH when empty
	MountInfo string // /proc/self/mountinfo when empty
}

// Mapping is one set path and where its snapshot goes.
type Mapping struct {
	Src    string // source path, symlinks resolved
	Subvol string // subvolume holding Src
	Snap   string // fixed snapshot location
	Path   string // what restic backs up: Src's place inside Snap
}

// Plan maps each path of set to its fixed snapshot location without creating
// anything. It fails when a path is not on Btrfs, or nested subvolumes or
// other filesystems lie below it, which a snapshot would show as empty
// directories.
func (b *Btrfs) Plan(ctx context.Context, set string, paths []string) ([]Mapping, error) {
	mounts, err := os.ReadFile(cmp.Or(b.MountInfo, "/proc/self/mountinfo"))
	if err != nil {
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	ms := make([]Mapping, len(paths))
	for i, p := range paths {
		src, err := filepath.EvalSymlinks(p)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", p, err)
		}
		mnt, root, fstype, below := mountOf(string(mounts), src)
		if fstype != "btrfs" {
			return nil, fmt.Errorf("snapshot %s: on %q filesystem at %s, not btrfs", p, fstype, mnt)
		}
		subvol, err := subvolRoot(src, mnt)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", p, err)
		}
		nested, err := b.nested(ctx, subvol)
		if err != nil {
			return nil, err
		}
		nested = slices.DeleteFunc(nested, func(n string) bool { return outside(n, root, mnt, src) })
		if len(nested) > 0 {
			return nil, fmt.Errorf("snapshot %s: subvolume %s has nested subvolumes %s; a snapshot would back them up empty: make each its own set path on a separate subvolume or a plain directory",
				p, subvol, strings.Join(nested, ", "))
		}
		if len(below) > 0 {
			return nil, fmt.Errorf("snapshot %s: mounts below it at %s; a snapshot would back them up empty: back each mount up in its own set",
				p, strings.Join(below, ", "))
		}
		snap := filepath.Join(mnt, Dir, set, strconv.Itoa(i))
		rel, _ := filepath.Rel(subvol, src) // src is below subvol
		ms[i] = Mapping{Src: src, Subvol: subvol, Snap: snap, Path: filepath.Join(snap, rel)}
	}
	return ms, nil
}

// Take snapshots every mapping read-only, first deleting a leftover from a
// killed run at the same location. The returned cleanup deletes the snapshots
// even after ctx is cancelled (SIGTERM), so callers defer it.
func (b *Btrfs) Take(ctx context.Context, ms []Mapping) (cleanup func() error, err error) {
	cleanup = func() error {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		var errs []error
		for _, m := range ms {
			errs = append(errs, b.remove(ctx, m.Snap))
		}
		return errors.Join(errs...)
	}
	for _, m := range ms {
		err := b.remove(ctx, m.Snap)
		if err == nil {
			err = os.MkdirAll(filepath.Dir(m.Snap), 0o700)
		}
		if err == nil {
			err = b.run(ctx, "subvolume", "snapshot", "-r", m.Subvol, m.Snap)
		}
		if err != nil {
			return nil, errors.Join(fmt.Errorf("snapshot: %w", err), cleanup())
		}
	}
	return cleanup, nil
}

// remove deletes the snapshot at snap if it exists. It refuses anything that
// is not a subvolume root reached without symlinks: a planted link must not
// turn the leftover cleanup into deleting a real share.
func (b *Btrfs) remove(ctx context.Context, snap string) error {
	fi, err := os.Lstat(snap)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("snapshot cleanup: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(snap)
	if err != nil {
		return fmt.Errorf("snapshot cleanup: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if resolved != snap || !fi.IsDir() || !ok || st.Ino != subvolRootIno {
		return fmt.Errorf("snapshot cleanup: %s is not a snapshot (symlink or plain directory); remove it by hand", snap)
	}
	// Take always snapshots read-only: a writable subvolume here was put there by someone else
	out, err := exec.CommandContext(ctx, cmp.Or(b.Bin, "btrfs"), "property", "get", "-ts", snap, "ro").Output() //nolint:gosec // fixed binary
	if err != nil || strings.TrimSpace(string(out)) != "ro=true" {
		return fmt.Errorf("snapshot cleanup: %s is not a read-only snapshot (%v); remove it by hand", snap, cmp.Or(err, errors.New(strings.TrimSpace(string(out)))))
	}
	return b.run(ctx, "subvolume", "delete", snap)
}

func (b *Btrfs) run(ctx context.Context, args ...string) error {
	out, err := exec.CommandContext(ctx, cmp.Or(b.Bin, "btrfs"), args...).CombinedOutput() //nolint:gosec // fixed binary, args built here
	if err != nil {
		return fmt.Errorf("btrfs %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// nested lists the subvolumes directly below subvol, ignoring this tool's snapshots.
func (b *Btrfs) nested(ctx context.Context, subvol string) ([]string, error) {
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, cmp.Or(b.Bin, "btrfs"), "subvolume", "list", "-o", subvol) //nolint:gosec // fixed binary
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("btrfs subvolume list -o %s: %w: %s", subvol, err, strings.TrimSpace(stderr.String()))
	}
	return parseList(string(out)), nil
}

// outside reports whether the nested subvolume btrfs lists as listed, a path
// from the top of the filesystem, is found on disk outside src: a volume's
// root subvolume holds system subvolumes that are in no snapshot of a folder
// beside them. root is what mnt shows of the filesystem. One that cannot be
// placed counts as below src.
func outside(listed, root, mnt, src string) bool {
	rel, err := filepath.Rel(root, "/"+listed)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	p := filepath.Join(mnt, rel)
	var st syscall.Stat_t
	return syscall.Stat(p, &st) == nil && st.Ino == subvolRootIno && !within(p, src)
}

// parseList extracts the paths from "ID 257 gen 9 top level 5 path a/b" lines.
func parseList(out string) []string {
	var paths []string
	for line := range strings.Lines(out) {
		_, p, ok := strings.Cut(strings.TrimRight(line, "\n"), " path ")
		if ok && !slices.Contains(strings.Split(p, "/"), Dir) {
			paths = append(paths, p)
		}
	}
	return paths
}

// mountOf returns the mount point holding path, the root of that mount within
// its filesystem and its type, and the mount points below path, from mountinfo text.
func mountOf(mountinfo, path string) (mnt, root, fstype string, below []string) {
	sc := bufio.NewScanner(strings.NewReader(mountinfo))
	for sc.Scan() {
		pre, post, ok := strings.Cut(sc.Text(), " - ")
		f, g := strings.Fields(pre), strings.Fields(post)
		if !ok || len(f) < 5 || len(g) < 1 {
			continue
		}
		mp := unescape.Replace(f[4])
		// later lines mount over earlier ones at the same point
		if within(path, mp) && len(mp) >= len(mnt) {
			mnt, root, fstype, below = mp, unescape.Replace(f[3]), g[0], nil // a mount here hides the earlier ones below it
		} else if within(mp, path) {
			below = append(below, mp)
		}
	}
	return mnt, root, fstype, below
}

var unescape = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)

// subvolRoot walks up from path to the root of its subvolume, never above mnt.
func subvolRoot(path, mnt string) (string, error) {
	for d := path; ; d = filepath.Dir(d) {
		var st syscall.Stat_t
		if err := syscall.Stat(d, &st); err != nil {
			return "", fmt.Errorf("stat %s: %w", d, err)
		}
		if st.Ino == subvolRootIno {
			return d, nil
		}
		if d == mnt || d == "/" {
			return "", fmt.Errorf("no btrfs subvolume root between %s and %s", path, mnt)
		}
	}
}

func within(p, root string) bool {
	return p == root || root == "/" || strings.HasPrefix(p, root+"/")
}
