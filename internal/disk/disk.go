// Package disk copies to the rotated disk: a Btrfs disk found by its label,
// mounted only while the copy runs, with read-only snapshots of its data.
// Tools are run by name from PATH.
package disk

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

var (
	// ErrNone means no device carries the label.
	ErrNone = errors.New("no disk with the label is connected")
	// ErrSeveral means more than one device carries the label.
	ErrSeveral = errors.New("more than one disk with the label is connected: leave only one")
)

// lowPriority prefixes the long copies and the scrub: they would take the NAS's CPU otherwise.
var lowPriority = []string{"nice", "-n", "10", "ionice", "-c", "2", "-n", "7"}

// run runs name, after lowPriority when low, and returns its stdout. Its
// error carries the last lines of stderr.
func run(ctx context.Context, low bool, name string, args ...string) ([]byte, error) {
	argv := append([]string{name}, args...)
	if low {
		argv = append(slices.Clone(lowPriority), argv...)
	}
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // fixed tools, args built here
	cmd.Stderr = &stderr
	// SIGTERM, not SIGKILL: rsync then stops its children, which would hold the mount
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 30 * time.Second // then SIGKILL; a child left holding the pipes must not hang the action
	out, err := cmd.Output()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return out, fmt.Errorf("%s: %w: %s", name, err, strings.Join(lines[max(0, len(lines)-10):], "\n"))
	}
	return out, nil
}

// exitCode is err's exit status, or -1 when the tool did not exit by itself.
func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// Device is the device carrying the label.
type Device struct {
	Path  string // what gets mounted: /dev/sdb1
	UUID  string // the filesystem's, which tells rotated disks apart
	Whole string // kernel name of the whole disk (sdb); "" when it is neither a disk nor a partition
}

// Find returns the one device carrying label, or ErrNone or ErrSeveral.
func Find(ctx context.Context, label string) (Device, error) {
	out, err := run(ctx, false, "lsblk", "-J", "-l", "-p", "-o", "NAME,LABEL,UUID,TYPE,PKNAME")
	if err != nil {
		return Device{}, err
	}
	var list struct {
		Blockdevices []struct{ Name, Label, UUID, Type, Pkname string }
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return Device{}, fmt.Errorf("lsblk: %w", err)
	}
	found := map[string]Device{} // a device with two parents is listed twice
	for _, b := range list.Blockdevices {
		if b.Label != label {
			continue
		}
		d := Device{Path: b.Name, UUID: b.UUID}
		switch b.Type {
		case "disk":
			d.Whole = filepath.Base(b.Name)
		case "part":
			d.Whole = filepath.Base(b.Pkname)
		}
		found[b.Name] = d
	}
	switch len(found) {
	case 0:
		return Device{}, fmt.Errorf("%w (label %s)", ErrNone, label)
	case 1:
		for _, d := range found {
			return d, nil
		}
	}
	return Device{}, fmt.Errorf("%w (label %s)", ErrSeveral, label)
}

// Mount mounts dev at mp unless something is mounted there, then checks that
// mp shows dev's Btrfs filesystem. mounted says dev is mounted at mp, by this
// call or from before: the caller unmounts then, also when err is not nil.
// Nothing is written on the disk before the check passes; then create makes
// the data subvolume if it is missing.
func Mount(ctx context.Context, dev Device, mp string, create bool) (mounted bool, err error) {
	cur, err := mountedAt(ctx, mp)
	if err != nil {
		return false, err
	}
	if cur == "" {
		if err := os.MkdirAll(mp, 0o750); err != nil {
			return false, err
		}
		if _, err := run(ctx, false, "mount", "-t", "btrfs", "-o", "noatime,nosuid,nodev", dev.Path, mp); err != nil {
			return false, err
		}
		mounted = true
		if cur, err = mountedAt(ctx, mp); err != nil {
			return mounted, err
		}
	}
	if cur != "btrfs "+dev.UUID {
		return mounted, fmt.Errorf("%s shows %q, not the Btrfs filesystem %s of %s: nothing was written", mp, cur, dev.UUID, dev.Path)
	}
	mounted = true // found mounted too: a failed unmount would leave the disk mounted for good
	data := filepath.Join(mp, "data")
	if _, err := os.Stat(data); create && errors.Is(err, fs.ErrNotExist) {
		_, err = run(ctx, false, "btrfs", "subvolume", "create", data)
		return mounted, err
	}
	return mounted, nil
}

// mountedAt returns "<fstype> <uuid>" of what is mounted at mp, "" for nothing.
func mountedAt(ctx context.Context, mp string) (string, error) {
	out, err := run(ctx, false, "findmnt", "-n", "-r", "-o", "FSTYPE,UUID", "--mountpoint", mp)
	if exitCode(err) == 1 && len(out) == 0 {
		return "", nil
	}
	return strings.TrimSpace(string(out)), err
}

// Unmount unmounts mp.
func Unmount(ctx context.Context, mp string) error {
	_, err := run(ctx, false, "umount", mp)
	return err
}

// Eject flushes the disk, unmounts it from mp if it is there, and detaches
// it from the kernel, so it can be pulled out.
func Eject(ctx context.Context, dev Device, mp string) error {
	if dev.Whole == "" {
		return fmt.Errorf("%s is neither a disk nor a partition of one: it cannot be ejected", dev.Path)
	}
	syscall.Sync()
	cur, err := mountedAt(ctx, mp)
	if err != nil {
		return err
	}
	if cur == "btrfs "+dev.UUID {
		if err := Unmount(ctx, mp); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join("/sys/block", dev.Whole, "device", "delete"), []byte("1"), 0)
}

// Free returns the free bytes of the filesystem at mp, and its size.
func Free(mp string) (free, size int64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(mp, &st); err != nil {
		return 0, 0, fmt.Errorf("free space of %s: %w", mp, err)
	}
	if st.Blocks == 0 {
		return 0, 0, fmt.Errorf("free space of %s: the filesystem reports no size", mp)
	}
	return int64(st.Bavail) * st.Bsize, int64(st.Blocks) * st.Bsize, nil //nolint:gosec // a disk has fewer bytes
}

// RestoreText is RESTORE.txt at the top of the disk, and the disk part of the recovery kit.
const RestoreText = `This disk holds plain copies of the NAS folders and cloud accounts, made by
internxt-offsite. Nothing is encrypted: any Linux machine can read it.

  data/                         the latest copy
  data/nas/<path on the NAS>/   each NAS folder
  data/cloud/<account>/<folder>/  each cloud account
  snap/YYYY-MM-DD/              read-only snapshots of data/, one a day

To restore, on any Linux machine with Btrfs support:
  mount -o ro /dev/sdX1 /mnt
  rsync -aHAX --numeric-ids '--filter=-x security.*' /mnt/snap/<date>/nas/<path>/ <destination>/
Pick the newest date before the loss; cp works too.

If ransomware or an intruder is suspected, do not plug this disk into the
NAS: mount it read-only on another machine.
`

// WriteRestore writes RESTORE.txt at the top of the disk at mp if it differs.
func WriteRestore(mp string) error {
	p := filepath.Join(mp, "RESTORE.txt")
	if b, err := os.ReadFile(p); err == nil && string(b) == RestoreText { //nolint:gosec // path built here
		return nil
	}
	return os.WriteFile(p, []byte(RestoreText), 0o644) //nolint:gosec // meant to be read by anyone holding the disk
}
