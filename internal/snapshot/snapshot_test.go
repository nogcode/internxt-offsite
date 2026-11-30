package snapshot

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestMountOf(t *testing.T) {
	const info = `22 1 0:21 / / rw - ext4 /dev/sda1 rw
30 22 0:30 /@vol /vol1 rw - btrfs /dev/md1 rw
31 22 0:31 / /vol\0402 rw shared:1 - btrfs /dev/md2 rw
32 30 0:32 / /vol1/tmpfs rw - tmpfs tmpfs rw
33 30 0:33 / /vol1 rw - xfs /dev/md3 rw
34 33 8:17 / /vol1/share/usb rw - ext4 /dev/sdb1 rw
garbage
`
	tests := []struct{ path, mnt, fstype, below string }{
		{"/vol1/share/x", "/vol1", "xfs", ""}, // mounted over
		{"/vol1/share", "/vol1", "xfs", "/vol1/share/usb"},
		{"/vol1", "/vol1", "xfs", "/vol1/share/usb"}, // the xfs mount hides tmpfs
		{"/vol 2/share", "/vol 2", "btrfs", ""},
		{"/vol1/tmpfs/a", "/vol1/tmpfs", "tmpfs", ""},
		{"/vol1x", "/", "ext4", ""},
		{"/", "/", "ext4", "/vol1,/vol 2,/vol1/tmpfs,/vol1,/vol1/share/usb"},
	}
	for _, tt := range tests {
		if mnt, root, fs, below := mountOf(info, tt.path); mnt != tt.mnt || root != "/" || fs != tt.fstype || strings.Join(below, ",") != tt.below {
			t.Errorf("mountOf(%q) = %q %q %q %q, want %q / %q %q", tt.path, mnt, root, fs, below, tt.mnt, tt.fstype, tt.below)
		}
	}
	if _, root, _, _ := mountOf("30 22 0:30 /@vol /vol1 rw - btrfs /dev/md1 rw\n", "/vol1/share"); root != "/@vol" {
		t.Errorf("root of a subvolume mount = %q, want /@vol", root)
	}
}

func TestParseList(t *testing.T) {
	out := "ID 257 gen 9 top level 5 path share/app\n" +
		"ID 258 gen 9 top level 5 path .offsite-snap/photos/0\n" +
		"ID 259 gen 9 top level 5 path @vol/.offsite-snap/x/1\n" +
		"ID 260 gen 9 top level 5 path share/my path\n"
	if got := parseList(out); !slices.Equal(got, []string{"share/app", "share/my path"}) {
		t.Errorf("parseList = %q", got)
	}
	if got := parseList(""); got != nil {
		t.Errorf("empty = %q", got)
	}
}

// fakeBtrfs runs the real btrfs for create and snapshot. list and delete need
// root, so list prints list.txt and delete clears the ro flag and removes the tree.
const fakeBtrfs = `#!/bin/sh
case "$1 $2" in
"subvolume list") cat "$(dirname "$0")/list.txt" ;;
"subvolume delete") REAL property set "$3" ro false && rm -rf "$3" ;;
*) exec REAL "$@" ;;
esac
`

type fixture struct {
	b     *Btrfs
	vol   string // fake btrfs mount point
	share string // subvolume
	list  string
}

func setup(t *testing.T) fixture {
	t.Helper()
	btrfs, err := exec.LookPath("btrfs")
	if err != nil {
		t.Skip("no btrfs binary")
	}
	dir := t.TempDir()
	vol := filepath.Join(dir, "vol")
	share := filepath.Join(vol, "share")
	must(t, os.Mkdir(vol, 0o700))
	if out, err := exec.Command(btrfs, "subvolume", "create", share).CombinedOutput(); err != nil {
		t.Skipf("TMPDIR is not on btrfs or create is not allowed: %s", out)
	}
	bin := filepath.Join(dir, "fakebtrfs")
	must(t, os.WriteFile(bin, []byte(strings.ReplaceAll(fakeBtrfs, "REAL", btrfs)), 0o700))
	info := filepath.Join(dir, "mountinfo")
	must(t, os.WriteFile(info, []byte("30 1 0:30 / "+vol+" rw - btrfs /dev/x rw\n"), 0o600))
	f := fixture{&Btrfs{Bin: bin, MountInfo: info}, vol, share, filepath.Join(dir, "list.txt")}
	must(t, os.WriteFile(f.list, nil, 0o600))
	must(t, os.MkdirAll(filepath.Join(share, "sub"), 0o700))
	must(t, os.WriteFile(filepath.Join(share, "sub", "f"), []byte("data"), 0o600))
	// a read-only snapshot left by a failed test would break TempDir removal
	t.Cleanup(func() { _ = exec.Command(bin, "subvolume", "delete", filepath.Join(vol, Dir, "s", "0")).Run() })
	return f
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestTakeAndCancelCleanup(t *testing.T) {
	f := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ms, err := f.b.Plan(ctx, "s", []string{filepath.Join(f.share, "sub")})
	must(t, err)
	snap := filepath.Join(f.vol, Dir, "s", "0")
	if want := (Mapping{Src: filepath.Join(f.share, "sub"), Subvol: f.share, Snap: snap, Path: filepath.Join(snap, "sub")}); ms[0] != want {
		t.Fatalf("Plan = %+v, want %+v", ms[0], want)
	}

	// a killed run leaves its snapshot; the next Take replaces it
	_, err = f.b.Take(ctx, ms)
	must(t, err)
	must(t, os.WriteFile(filepath.Join(f.share, "sub", "f"), []byte("new"), 0o600))
	cleanup, err := f.b.Take(ctx, ms)
	must(t, err)
	if data, err := os.ReadFile(filepath.Join(ms[0].Path, "f")); err != nil || string(data) != "new" {
		t.Errorf("snapshot content %q %v, want fresh snapshot", data, err)
	}
	if err := os.WriteFile(filepath.Join(ms[0].Path, "g"), nil, 0o600); err == nil {
		t.Error("snapshot is writable")
	}

	cancel() // SIGTERM: the caller's context is done, cleanup must still delete
	must(t, cleanup())
	if _, err := os.Lstat(snap); !os.IsNotExist(err) {
		t.Errorf("snapshot still present after cleanup: %v", err)
	}
}

func TestPlanRefuses(t *testing.T) {
	f := setup(t)
	ctx := context.Background()

	must(t, os.WriteFile(f.list, []byte("ID 300 gen 1 top level 5 path share/app\n"), 0o600))
	if _, err := f.b.Plan(ctx, "s", []string{f.share}); err == nil || !strings.Contains(err.Error(), "nested subvolumes share/app") {
		t.Errorf("nested: err = %v", err)
	}
	must(t, os.WriteFile(f.list, nil, 0o600))

	if _, err := f.b.Plan(ctx, "s", []string{f.vol}); err == nil || !strings.Contains(err.Error(), "no btrfs subvolume root") {
		t.Errorf("plain dir mount: err = %v", err)
	}
	other := &Btrfs{Bin: f.b.Bin, MountInfo: filepath.Join(t.TempDir(), "mi")}
	must(t, os.WriteFile(other.MountInfo, []byte("1 1 0:1 / / rw - ext4 /dev/x rw\n"), 0o600))
	if _, err := other.Plan(ctx, "s", []string{f.share}); err == nil || !strings.Contains(err.Error(), `"ext4"`) {
		t.Errorf("not btrfs: err = %v", err)
	}

	// a planted symlink at the snapshot location must not be deleted through
	ms, err := f.b.Plan(ctx, "s", []string{f.share})
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(ms[0].Snap), 0o700))
	must(t, os.Symlink(f.share, ms[0].Snap))
	if _, err := f.b.Take(ctx, ms); err == nil || !strings.Contains(err.Error(), "not a snapshot") {
		t.Errorf("symlink: err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(f.share, "sub", "f")); err != nil {
		t.Errorf("share damaged: %v", err)
	}
	must(t, os.Remove(ms[0].Snap))

	// a writable subvolume at the snapshot location is not ours to delete
	if out, err := exec.Command(f.b.Bin, "subvolume", "create", ms[0].Snap).CombinedOutput(); err != nil {
		t.Fatalf("create: %v %s", err, out)
	}
	if _, err := f.b.Take(ctx, ms); err == nil || !strings.Contains(err.Error(), "not a read-only snapshot") {
		t.Errorf("writable subvolume: err = %v", err)
	}
	if _, err := os.Stat(ms[0].Snap); err != nil {
		t.Errorf("writable subvolume deleted: %v", err)
	}
}

func TestPlanMountsBelow(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	usb := filepath.Join(f.share, "my usb")
	must(t, os.Mkdir(usb, 0o700))
	// the volume above the share and the share's own mount are fine; another filesystem below it is not
	must(t, os.WriteFile(f.b.MountInfo, []byte("30 1 0:30 / "+f.vol+" rw - btrfs /dev/x rw\n"+
		"31 30 0:30 /share "+f.share+" rw - btrfs /dev/x rw\n"+
		"32 31 8:17 / "+strings.ReplaceAll(usb, " ", `\040`)+" rw - ext4 /dev/sdb1 rw\n"), 0o600))
	if _, err := f.b.Plan(ctx, "s", []string{f.share}); err == nil || !strings.Contains(err.Error(), "mounts below it at "+usb) {
		t.Errorf("mount below: err = %v", err)
	}
	if _, err := f.b.Plan(ctx, "s", []string{filepath.Join(f.share, "sub")}); err != nil {
		t.Errorf("mount beside: %v", err)
	}
}

// Only a nested subvolume below the set path refuses it: one beside the path,
// in the same subvolume, is in no snapshot of it. One that cannot be placed
// on disk refuses too.
func TestPlanNestedOutsidePath(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	sub := filepath.Join(f.share, "sub")
	must(t, os.Mkdir(filepath.Join(f.share, "other"), 0o700))
	for _, p := range []string{"other/out", "sub/in"} {
		if out, err := exec.Command(f.b.Bin, "subvolume", "create", filepath.Join(f.share, p)).CombinedOutput(); err != nil {
			t.Fatalf("create: %v %s", err, out)
		}
	}
	// btrfs lists paths from the top of the filesystem; the mount shows it from /@
	must(t, os.WriteFile(f.b.MountInfo, []byte("30 1 0:30 /@ "+f.vol+" rw - btrfs /dev/x rw\n"), 0o600))
	tests := []struct {
		name, path, list string
		refused          string // "" when Plan accepts
	}{
		{"beside the path", sub, "@/share/other/out", ""},
		{"below the subvolume root", f.share, "@/share/other/out", "nested subvolumes @/share/other/out;"},
		{"one below the path", sub, "@/share/other/out @/share/sub/in", "nested subvolumes @/share/sub/in;"},
		{"outside what the mount shows", sub, "elsewhere/share/other/out", "nested subvolumes elsewhere/share/other/out;"},
		{"not on disk", sub, "@/share/other/gone", "nested subvolumes @/share/other/gone;"},
		{"a plain directory there", sub, "@/share/other", "nested subvolumes @/share/other;"},
	}
	for _, tt := range tests {
		var list string
		for i, p := range strings.Fields(tt.list) {
			list += "ID " + strconv.Itoa(300+i) + " gen 1 top level 256 path " + p + "\n"
		}
		must(t, os.WriteFile(f.list, []byte(list), 0o600))
		_, err := f.b.Plan(ctx, "s", []string{tt.path})
		if (err == nil) != (tt.refused == "") || err != nil && !strings.Contains(err.Error(), tt.refused) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.refused)
		}
	}
}
