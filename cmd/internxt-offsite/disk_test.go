package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
)

// diskFixture is a config whose [disk] copies the set data and the account
// acct: to a disk on a Btrfs TMPDIR: lsblk, findmnt, mount, umount and rclone
// are fakes, btrfs is real but for scrub and delete.
func diskFixture(t *testing.T) *config.Config {
	t.Helper()
	btrfs, err := exec.LookPath("btrfs")
	var fs syscall.Statfs_t
	if err != nil || syscall.Statfs(os.TempDir(), &fs) != nil || fs.Type != 0x9123683e {
		t.Skip("needs btrfs and a TMPDIR on Btrfs")
	}
	base, src, mp, fakes := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Cleanup(func() { // a user may not delete a read-only snapshot
		ms, _ := filepath.Glob(filepath.Join(mp, "snap", "*"))
		for _, m := range ms {
			_ = exec.Command(btrfs, "property", "set", m, "ro", "false").Run()
		}
	})
	scripts := map[string]string{
		filepath.Join(fakes, "lsblk"):   `echo '{"blockdevices":[{"name":"/dev/sdz1","label":"offline","uuid":"u1","type":"part","pkname":"/dev/sdz"}]}'`,
		filepath.Join(fakes, "findmnt"): `[ -e ` + fakes + `/mounted ] && echo btrfs u1 || exit 1`,
		filepath.Join(fakes, "mount"):   `touch ` + fakes + `/mounted`,
		filepath.Join(fakes, "umount"):  `rm ` + fakes + `/mounted`,
		filepath.Join(fakes, "btrfs"): `case "$1 $2" in "scrub start") exit 0;; "subvolume delete") ` + btrfs +
			` property set "$3" ro false && exec rm -rf "$3";; esac; exec ` + btrfs + ` "$@"`,
		filepath.Join(base, "bin", "rclone"): `case "$3" in lsf) [ "$6" = empty: ] || echo file;; sync) echo "$4" >> ` + base + `/synced;; esac`,
	}
	for p, script := range scripts {
		mustDo(t, os.MkdirAll(filepath.Dir(p), 0o700))
		mustDo(t, os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o700)) //nolint:gosec // test fakes
	}
	t.Setenv("PATH", fakes+":"+os.Getenv("PATH"))
	mustDo(t, os.WriteFile(filepath.Join(src, "a"), []byte("a"), 0o600))
	mustDo(t, os.WriteFile(filepath.Join(src, "b.tmp"), []byte("b"), 0o600))
	mustDo(t, os.WriteFile(filepath.Join(base, "x.exclude"), []byte("*.tmp\n"), 0o600))
	c := config.Default()
	c.General.BaseDir = base
	c.Notify.Type = "none"
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{src}, ExcludeFile: "x.exclude"}}
	c.Disk = &config.Disk{
		Label: "offline", MountPoint: mp, Sets: []string{"data"}, CloudAccounts: []string{"acct:"},
		Schedule: "0 1 * * *", Retention: config.Keep{Daily: 1},
	}
	return c
}

func mustDo(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

var testDev = disk.Device{Path: "/dev/sdz1", UUID: "u1"}

func TestDiskCopy(t *testing.T) {
	c := diskFixture(t)
	ctx, d, mp, base, src := context.Background(), c.Disk, c.Disk.MountPoint, c.General.BaseDir, c.Sets[0].Paths[0]
	var out bytes.Buffer
	copyTo := func(dryRun bool, want int) {
		t.Helper()
		out.Reset()
		if code := diskAction(ctx, c, &out, testDev, dryRun, false); code != want || strings.Contains(out.String(), "unmount") {
			t.Fatalf("exit %d, want %d:\n%s", code, want, out.String())
		}
	}
	snaps := func() int { ms, _ := filepath.Glob(filepath.Join(mp, "snap", "*")); return len(ms) }

	// a dry run on a new disk writes nothing
	copyTo(true, exitcode.OK)
	if ls, _ := os.ReadDir(mp); len(ls) != 0 {
		t.Fatalf("dry run wrote %v", ls)
	}
	mustDo(t, os.Remove(filepath.Join(base, "synced"))) // the fake rclone logs dry runs too

	// an account that lists nothing fails and is not synced; the rest is copied and snapshotted
	d.CloudAccounts = []string{"acct:", "empty:"}
	copyTo(false, exitcode.Partial)
	synced, _ := os.ReadFile(filepath.Join(base, "synced")) //nolint:gosec // test file
	ro, _ := exec.Command("btrfs", "property", "get", "-ts", filepath.Join(mp, "snap", time.Now().Format(time.DateOnly)), "ro").Output()
	if string(synced) != "acct:\n" || strings.TrimSpace(string(ro)) != "ro=true" || snaps() != 1 {
		t.Fatalf("synced %q, snapshot %q, %d snapshots", synced, ro, snaps())
	}
	if _, err := os.Stat(filepath.Join(mp, "data", "nas", src, "a")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(mp, "data", "nas", src, "b.tmp")); err == nil {
		t.Fatal("the excluded file was copied")
	}

	// a failing set: exit 3 and no prune
	d.CloudAccounts = d.CloudAccounts[:1]
	for i := 1; i <= 4; i++ {
		mustDo(t, disk.Snapshot(ctx, mp, time.Now().AddDate(0, 0, -i)))
	}
	c.Sets = append(c.Sets, config.Set{Name: "gone", Repo: "main", Paths: []string{filepath.Join(src, "gone")}})
	d.Sets = []string{"data", "gone"}
	copyTo(false, exitcode.Partial)
	if snaps() != 5 {
		t.Fatalf("%d snapshots after a failure, want 5", snaps())
	}

	// a clean run copies nothing new, prunes down to 3 and unmounts a disk a failed unmount left mounted
	d.Sets = d.Sets[:1]
	mounted := filepath.Join(strings.SplitN(os.Getenv("PATH"), ":", 2)[0], "mounted")
	mustDo(t, os.WriteFile(mounted, nil, 0o600))
	copyTo(false, exitcode.OK)
	if _, err := os.Stat(mounted); err == nil {
		t.Fatal("a disk found mounted was left mounted")
	}
	st, err := disk.ReadState(base)
	if !strings.Contains(out.String(), "1 files, 0 written, 0 deleted") || snaps() != 3 ||
		err != nil || st.LastResult != 0 || st.Disks["u1"].LastCopy.IsZero() || st.Disks["u1"].LastScrub.IsZero() {
		t.Fatalf("%d snapshots, state %+v %v\n%s", snaps(), st, err, out.String())
	}
}

// After SIGTERM mid-copy the disk is unmounted, the state saved and the finish ping sent.
func TestDiskCopySignal(t *testing.T) {
	c := diskFixture(t)
	fakes := strings.SplitN(os.Getenv("PATH"), ":", 2)[0]
	mustDo(t, os.WriteFile(filepath.Join(fakes, "rsync"), []byte("#!/bin/sh\ntouch "+fakes+"/copying\nexec sleep 30\n"), 0o700)) //nolint:gosec // test fake
	n := &fakeNotifier{}
	saved := newDiskNotifier
	t.Cleanup(func() { newDiskNotifier = saved })
	newDiskNotifier = func(config.Notify, string, string) (notify.Notifier, error) { return n, nil }
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			if _, err := os.Stat(filepath.Join(fakes, "copying")); err == nil {
				cancel()
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	var out bytes.Buffer
	code := diskAction(ctx, c, &out, testDev, false, false)
	st, err := disk.ReadState(c.General.BaseDir)
	_, merr := os.Stat(filepath.Join(fakes, "mounted"))
	if code != exitcode.Fail || merr == nil || err != nil || st.LastFinish.IsZero() || st.LastResult != code ||
		len(n.calls) != 2 || !strings.HasPrefix(n.calls[1], fmt.Sprintf("disk %d ", code)) {
		t.Fatalf("exit %d, mounted %v, state %+v %v, pings %q\n%s", code, merr == nil, st, err, n.calls, out.String())
	}
}

// run-due runs each copy whatever the other one does.
func TestRunDueDisk(t *testing.T) {
	saved := tickActions
	t.Cleanup(func() { tickActions = saved })
	var ran int
	tickActions = fakeActions(func(string) func(context.Context, *env) int {
		return func(context.Context, *env) int { ran++; return 0 }
	})
	for _, tc := range []struct {
		hold                 string // lock held elsewhere
		remoteErr, diskErr   error
		wantRemote, wantDisk bool
		wantCode             int
	}{
		{"run", nil, nil, false, true, 0},
		{"disk", nil, nil, true, false, 0},
		{"", nil, errors.New("disk.label: bad"), true, false, 0},
		{"", errors.New("repos: bad"), nil, false, true, exitcode.Usage},
	} {
		c := diskFixture(t)
		c.RemoteErr, c.DiskErr = tc.remoteErr, tc.diskErr
		if tc.hold != "" {
			l, err := schedule.Hold(context.Background(), c.General.BaseDir, tc.hold, 0)
			mustDo(t, err)
			defer l.Close()
		}
		ran = 0
		var out bytes.Buffer
		err := runDue(context.Background(), c, &out)
		_, serr := os.Stat(filepath.Join(c.Disk.MountPoint, "snap", time.Now().Format(time.DateOnly)))
		if (ran > 0) != tc.wantRemote || (serr == nil) != tc.wantDisk || exitcode.Code(err) != tc.wantCode {
			t.Errorf("%+v: remote ran %d, disk copied %v, err %v\n%s", tc, ran, serr == nil, err, out.String())
		}
	}
}
