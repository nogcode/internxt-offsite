package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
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

var testDev = disk.Device{Path: "/dev/sdz1", UUID: "u1"}

// diskFixture is a config whose [disk] copies the set data and the account
// acct: to a disk on a Btrfs TMPDIR, and the dir of its fakes: lsblk, findmnt,
// mount, umount and rclone are fakes, btrfs is real but for scrub and delete.
// The file mounted in that dir exists while the disk is mounted, and
// base_dir/synced lists the accounts synced with a limit on deletes. A sync of
// over: would pass that limit; with the FIFO syncing a sync does not end, and
// with scrubbing a scrub does not until it is cancelled.
func diskFixture(t *testing.T) (c *config.Config, fakes string) {
	t.Helper()
	btrfs, err := exec.LookPath("btrfs")
	var fs syscall.Statfs_t
	if err != nil || syscall.Statfs(os.TempDir(), &fs) != nil || fs.Type != 0x9123683e {
		t.Skip("needs btrfs and a TMPDIR on Btrfs")
	}
	src, mp := t.TempDir(), t.TempDir()
	c, fakes = testConfig(t), t.TempDir()
	base := c.General.BaseDir
	t.Cleanup(func() { // a user may not delete a read-only snapshot
		ms, _ := filepath.Glob(filepath.Join(mp, "snap", "*"))
		for _, m := range ms {
			_ = exec.Command(btrfs, "property", "set", m, "ro", "false").Run()
		}
	})
	script(t, fakes, "lsblk", `echo '{"blockdevices":[{"name":"/dev/sdz1","label":"offline","uuid":"u1","type":"part","pkname":"/dev/sdz"}]}'`)
	script(t, fakes, "findmnt", `[ -e `+fakes+`/mounted ] && echo btrfs u1 || exit 1`)
	script(t, fakes, "mount", `touch `+fakes+`/mounted`)
	script(t, fakes, "umount", `rm `+fakes+`/mounted`)
	script(t, fakes, "btrfs", `case "$1 $2" in "scrub resume") exit 2;; "scrub status") echo "uncorrectable_errors: 0";; "scrub start") [ -e `+fakes+`/damaged ] && exit 3; [ -p `+fakes+`/scrubbing ] || exit 0; echo > `+fakes+`/scrubbing; while [ -p `+fakes+`/scrubbing ]; do sleep 0.05; done; exit 1;; "scrub cancel") exec rm `+fakes+`/scrubbing;; "subvolume delete") `+btrfs+
		` property set "$3" ro false && exec rm -rf "$3";; esac; exec `+btrfs+` "$@"`)
	script(t, filepath.Join(base, "bin"), "rclone", `case "$*" in *" sync over: "*--dry-run*) exit 7;; *--dry-run*) ;; *" lsf "*empty:) ;; *" lsf "*) echo file;; *" sync "*" --max-delete "*) mkdir -p "$5"; echo 12345 > "$5/file"; [ -p `+fakes+`/syncing ] && { echo > `+fakes+`/syncing; exec sleep 60; }; echo "$4" >> `+base+`/synced;; esac`)
	t.Setenv("PATH", fakes+":"+os.Getenv("PATH"))
	mustDo(t, os.WriteFile(filepath.Join(src, "a"), []byte("a"), 0o600))
	mustDo(t, os.WriteFile(filepath.Join(src, "b.tmp"), []byte("b"), 0o600))
	mustDo(t, os.WriteFile(filepath.Join(base, "x.exclude"), []byte("*.tmp\n"), 0o600))
	c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{src}, ExcludeFile: "x.exclude"}}
	c.Disk = &config.Disk{
		Label: "offline", MountPoint: mp, Sets: []string{"data"}, CloudAccounts: []string{"acct:"},
		Schedule: "0 1 * * *", Retention: config.Keep{Daily: 1},
	}
	return c, fakes
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// snapshots are the paths of the disk's day snapshots, oldest first.
func snapshots(c *config.Config) []string {
	ms, _ := filepath.Glob(filepath.Join(c.Disk.MountPoint, "snap", "*"))
	return ms
}

func TestDiskDryRunWritesNothing(t *testing.T) {
	c, _ := diskFixture(t)
	if code := diskAction(context.Background(), c, io.Discard, testDev, true, false); code != exitcode.OK {
		t.Fatalf("exit %d", code)
	}
	if ls, _ := os.ReadDir(c.Disk.MountPoint); len(ls) != 0 {
		t.Errorf("wrote %v", ls)
	}
	if exists(filepath.Join(c.General.BaseDir, "synced")) || exists(filepath.Join(c.General.BaseDir, "state", "disk.json")) {
		t.Error("synced an account or recorded a copy")
	}
}

func TestDiskCopy(t *testing.T) {
	c, fakes := diskFixture(t)
	mustDo(t, os.WriteFile(filepath.Join(fakes, "mounted"), nil, 0o600)) // left mounted by a failed unmount
	if code := diskAction(context.Background(), c, io.Discard, testDev, false, false); code != exitcode.OK {
		t.Fatalf("exit %d", code)
	}
	copied := filepath.Join(c.Disk.MountPoint, "data", "nas", c.Sets[0].Paths[0])
	if !exists(filepath.Join(copied, "a")) || exists(filepath.Join(copied, "b.tmp")) {
		t.Error("a was not copied, or the excluded b.tmp was")
	}
	if synced, _ := os.ReadFile(filepath.Join(c.General.BaseDir, "synced")); string(synced) != "acct:\n" {
		t.Errorf("synced %q", synced)
	}
	snaps := snapshots(c)
	if len(snaps) != 1 {
		t.Fatalf("snapshots %q", snaps)
	}
	if ro, err := exec.Command("btrfs", "property", "get", "-ts", snaps[0], "ro").Output(); strings.TrimSpace(string(ro)) != "ro=true" {
		t.Errorf("the snapshot is not read-only: %q %v", ro, err)
	}
	st, err := disk.ReadState(c.General.BaseDir)
	if err != nil || st.LastFinish.IsZero() || st.LastResult != exitcode.OK || st.Disks["u1"].LastCopy.IsZero() || st.Disks["u1"].LastScrub.IsZero() {
		t.Errorf("state %+v, %v", st, err)
	}
	rec := st.Disks["u1"]
	if set, acct := rec.Sets["data"], rec.Accounts["acct:"]; set.Files != 1 || set.Bytes != 1 || set.Time.IsZero() || acct.Files != 1 || acct.Bytes != 6 || acct.Time.IsZero() || len(rec.Snapshots) != 1 {
		t.Errorf("what the disk holds: %+v", rec)
	}
	if exists(filepath.Join(fakes, "mounted")) {
		t.Error("the disk was left mounted")
	}
	// a set that fails keeps what the last copy without errors held
	mustDo(t, os.Rename(c.Sets[0].Paths[0], c.Sets[0].Paths[0]+".gone"))
	if code := diskAction(context.Background(), c, io.Discard, testDev, false, false); code != exitcode.Partial {
		t.Fatalf("a missing source: exit %d", code)
	}
	if st, err = disk.ReadState(c.General.BaseDir); err != nil || st.Disks["u1"].Sets["data"] != rec.Sets["data"] || !st.Disks["u1"].Accounts["acct:"].Time.After(rec.Accounts["acct:"].Time) {
		t.Errorf("after a set failed: %+v, %v", st.Disks["u1"], err)
	}
}

// Nothing is synced from an account that lists nothing or lost too many files.
func TestDiskSyncsNoAccountThatWouldEmptyItsCopy(t *testing.T) {
	c, fakes := diskFixture(t)
	c.Disk.CloudAccounts = []string{"empty:", "over:", "acct:"}
	code := diskAction(context.Background(), c, io.Discard, testDev, false, false)
	synced, _ := os.ReadFile(filepath.Join(c.General.BaseDir, "synced"))
	if code != exitcode.Partial || string(synced) != "acct:\n" || len(snapshots(c)) != 1 {
		t.Errorf("exit %d, synced %q, snapshots %q", code, synced, snapshots(c))
	}
	st, err := disk.ReadState(c.General.BaseDir)
	if err != nil || st.LastResult != code || !st.Disks["u1"].LastCopy.IsZero() {
		t.Errorf("recorded as a clean copy: %+v, %v", st, err)
	}
	if exists(filepath.Join(fakes, "mounted")) {
		t.Error("the disk was left mounted")
	}
}

func TestDiskPrunesOnlyAfterACleanCopy(t *testing.T) {
	c, _ := diskFixture(t)
	ctx := context.Background()
	rewrite := func(body string) { // 100 files, the least that counts as a mass change
		for i := range 100 {
			mustDo(t, os.WriteFile(filepath.Join(c.Sets[0].Paths[0], strconv.Itoa(i)), []byte(body), 0o600))
		}
	}
	rewrite("mine")
	if code := diskAction(ctx, c, io.Discard, testDev, false, false); code != exitcode.OK {
		t.Fatalf("exit %d", code)
	}
	for day := 1; day <= 4; day++ {
		mustDo(t, disk.Snapshot(ctx, c.Disk.MountPoint, time.Date(2020, 1, day, 0, 0, 0, 0, time.UTC)))
	}
	before := snapshots(c)

	c.Sets = append(c.Sets, config.Set{Name: "gone", Repo: "main", Paths: []string{filepath.Join(c.General.BaseDir, "gone")}})
	c.Disk.Sets = []string{"data", "gone"}
	if code := diskAction(ctx, c, io.Discard, testDev, false, false); code != exitcode.Partial {
		t.Fatalf("a missing source: exit %d", code)
	}

	c.Disk.Sets = []string{"data"}
	rewrite("encrypted")
	if code := diskAction(ctx, c, io.Discard, testDev, false, false); code != exitcode.Partial {
		t.Fatalf("every file rewritten, as ransomware does: exit %d", code)
	}
	for _, s := range before {
		if !exists(s) {
			t.Errorf("%s was deleted after a failed copy", s)
		}
	}

	if code := diskAction(ctx, c, io.Discard, testDev, false, false); code != exitcode.OK {
		t.Fatalf("exit %d", code)
	}
	if exists(before[0]) || !exists(before[len(before)-1]) {
		t.Errorf("after a clean copy: %q", snapshots(c))
	}
}

func TestDiskDamageFailsEveryCopyUntilACleanScrub(t *testing.T) {
	c, fakes := diskFixture(t)
	damaged := filepath.Join(fakes, "damaged")
	mustDo(t, os.WriteFile(damaged, nil, 0o600))
	for _, step := range []struct {
		name   string
		byHand bool // scrubs a damaged disk again at once
		want   int
	}{{"the scrub finds damage", false, exitcode.Partial}, {"the next copy", false, exitcode.Partial}, {"by hand, repaired", true, exitcode.OK}} {
		if step.byHand {
			mustDo(t, os.Remove(damaged))
		}
		if code := diskAction(context.Background(), c, io.Discard, testDev, false, step.byHand); code != step.want {
			t.Errorf("%s: exit %d, want %d", step.name, code, step.want)
		}
	}
}

// After SIGTERM mid-copy the disk is unmounted, the state saved and the finish ping sent.
func TestDiskCopySignal(t *testing.T) {
	c, fakes := diskFixture(t)
	copying := filepath.Join(fakes, "copying")
	script(t, fakes, "rsync", "echo > "+copying+"\nexec sleep 60")
	n := &fakeNotifier{}
	saved := newDiskNotifier
	t.Cleanup(func() { newDiskNotifier = saved })
	newDiskNotifier = func(config.Notify, string, string) (notify.Notifier, error) { return n, nil }
	ctx, cancel := context.WithCancel(context.Background())
	onWrite(t, copying, cancel)

	code := diskAction(ctx, c, io.Discard, testDev, false, false)
	if code != exitcode.Fail || exists(filepath.Join(fakes, "mounted")) {
		t.Errorf("exit %d, mounted %v", code, exists(filepath.Join(fakes, "mounted")))
	}
	if st, err := disk.ReadState(c.General.BaseDir); err != nil || st.LastFinish.IsZero() || st.LastResult != code {
		t.Errorf("state %+v, %v", st, err)
	}
	if len(n.calls) != 2 || n.calls[1] != (ping{notify.CheckDisk, n.calls[0].rid, code}) {
		t.Errorf("pings %+v", n.calls)
	}
}

// run-due finishes what was cut, without waiting for the schedule but not for ever, and never repeats what failed.
func TestRunDueGoesOnWithACutDiskCopy(t *testing.T) {
	c, fakes := diskFixture(t)
	base := c.General.BaseDir
	c.Disk.Schedule, c.Schedule.MaxRetries = "0 0 1 1 *", 2
	// the remote may be slow or down: the disk half fits the alerts without asking it
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}
	mustDo(t, os.MkdirAll(filepath.Join(base, "secrets"), 0o700))
	mustDo(t, os.WriteFile(filepath.Join(base, notify.KeyFile), []byte("k\n"), 0o600))
	savedSync, savedDone, savedNotifier := syncChecks, seedDone, newDiskNotifier
	t.Cleanup(func() { syncChecks, seedDone, newDiskNotifier = savedSync, savedDone, savedNotifier })
	syncChecks = func(context.Context, string, *config.Config, map[string]notify.Times) error { return nil }
	seedDone = func(context.Context, *config.Config) (bool, error) {
		t.Error("the disk half asked the remote")
		return false, nil
	}
	newDiskNotifier = func(config.Notify, string, string) (notify.Notifier, error) { return &fakeNotifier{}, nil }
	tickOnce := func(ctx context.Context) (st disk.State, ran bool) {
		t.Helper()
		before, err := disk.ReadState(base)
		mustDo(t, err)
		_ = tickDisk(ctx, c, io.Discard, time.Now())
		st, err = disk.ReadState(base)
		mustDo(t, err)
		return st, !st.LastStart.Equal(before.LastStart)
	}

	ctx, cancel := context.WithCancel(t.Context())
	onWrite(t, filepath.Join(fakes, "syncing"), cancel)
	st, ran := tickOnce(ctx)
	if rec := st.Disks["u1"]; !ran || !st.Cut || !rec.LastCopy.IsZero() || len(snapshots(c)) != 0 {
		t.Fatalf("cut in an account: ran %v, %+v", ran, st)
	}

	mustDo(t, os.Remove(filepath.Join(fakes, "syncing")))
	ctx, cancel = context.WithCancel(t.Context())
	onWrite(t, filepath.Join(fakes, "scrubbing"), cancel)
	st, ran = tickOnce(ctx)
	if rec := st.Disks["u1"]; !ran || !st.Cut || st.LastResult != exitcode.OK || rec.LastCopy.IsZero() || !rec.LastScrub.IsZero() {
		t.Fatalf("a scrub cut after the copy: ran %v, %+v", ran, st)
	}

	st, ran = tickOnce(t.Context())
	if !ran || st.Cut || st.Disks["u1"].LastScrub.IsZero() {
		t.Fatalf("the rest of the scrub: ran %v, %+v", ran, st)
	}
	if _, ran = tickOnce(t.Context()); ran {
		t.Error("a complete copy ran again")
	}

	st.LastFinish = time.Time{} // as a crash leaves it
	mustDo(t, st.Save(base))
	if _, ran = tickOnce(t.Context()); ran {
		t.Error("a third retry of two")
	}
	c.Schedule.MaxRetries = 3
	c.Disk.CloudAccounts = []string{"empty:"}
	if st, ran = tickOnce(t.Context()); !ran || st.LastResult != exitcode.Partial {
		t.Fatalf("a failed copy: ran %v, %+v", ran, st)
	}
	if _, ran = tickOnce(t.Context()); ran {
		t.Error("a failed copy ran again before its time")
	}
}

func TestRunDueRunsEachCopyWhateverTheOtherDoes(t *testing.T) {
	for _, tt := range []struct {
		name, hold           string // hold: a lock held elsewhere
		remoteErr, diskErr   error
		wantRemote, wantDisk bool
		wantCode             int
	}{
		{"remote busy", "run", nil, nil, false, true, exitcode.OK},
		{"disk busy", "disk", nil, nil, true, false, exitcode.OK},
		{"disk config bad", "", nil, errors.New("bad"), true, false, exitcode.OK},
		{"remote config bad", "", errors.New("bad"), nil, false, true, exitcode.Usage},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := diskFixture(t)
			ran := false
			fakeActions(t, func(context.Context, string, *env) int { ran = true; return exitcode.OK })
			c.RemoteErr, c.DiskErr = tt.remoteErr, tt.diskErr
			if tt.hold != "" {
				l, err := schedule.Hold(context.Background(), c.General.BaseDir, tt.hold, 0)
				mustDo(t, err)
				defer l.Close()
			}
			err := runDue(context.Background(), c, io.Discard)
			if copied := len(snapshots(c)) > 0; ran != tt.wantRemote || copied != tt.wantDisk || exitcode.Code(err) != tt.wantCode {
				t.Errorf("remote ran %v, disk copied %v, err %v", ran, copied, err)
			}
		})
	}
}
