//go:build integration

// Run with restic and rclone on PATH: PATH=$PWD/.tools/bin:$PATH go test -tags integration ./internal/verify/
package verify

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func tool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s not on PATH: run make tools and put .tools/bin on PATH", name)
	}
	return p
}

func randFile(t *testing.T, path string, size int) {
	t.Helper()
	b := make([]byte, size)
	_, _ = rand.Read(b)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Repo, *engine.Engine, *config.Config, string) {
	t.Helper()
	base, remote, src := t.TempDir(), t.TempDir(), t.TempDir()
	for _, d := range []string{"bin", "secrets", "state", "cache", "tmp"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []string{"restic", "rclone"} {
		if err := os.Symlink(tool(t, b), filepath.Join(base, "bin", b)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "secrets", "restic.pw"), []byte("ixo-test-restic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// alias, not local: a local remote's root is the working directory
	conf := "[inxt]\ntype = alias\nremote = " + remote + "\n"
	if err := os.WriteFile(filepath.Join(base, "secrets", "rclone.conf"), []byte(conf), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	c.Bandwidth.Timetable = "00:00,100M 23:59,100M"
	c.Sets = []config.Set{{Name: "crit", Repo: "crit", Paths: []string{src}}}
	c.Verify.DrillFiles = 100
	e, err := engine.New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	r, err := New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r, e, c, filepath.Join(remote, "offsite", "restic-crit")
}

func backup(t *testing.T, e *engine.Engine, src string) {
	t.Helper()
	if _, err := e.Backup(context.Background(), engine.BackupOpts{Host: "nas", Tags: []string{"crit"}, Paths: []string{src}}, nil); err != nil {
		t.Fatal(err)
	}
}

// damage rewrites a file on the remote's disk: half of it, or one flipped byte.
func damage(t *testing.T, path string, truncate bool) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if truncate {
		b = b[:len(b)/2]
	} else {
		b[len(b)/2] ^= 0xff
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHealthyRepoIsReadBackOnceAndLeftUnlocked(t *testing.T) {
	ctx := context.Background()
	r, e, c, remote := setup(t)
	src := c.Sets[0].Paths[0]
	randFile(t, filepath.Join(src, "a.bin"), 3<<20)
	backup(t, e, src)
	res, err := r.ReadBack(ctx, false, time.Time{}, time.Now())
	if err != nil || res.Packs == 0 || res.Packs != res.Total || res.Meta < 2 || res.Unverified != 0 || len(res.Mismatches) != 0 {
		t.Fatalf("read-back = %+v, %v", res, err)
	}
	if done, err := r.SeedComplete(ctx); err != nil || !done {
		t.Errorf("seed complete = %v, %v", done, err)
	}
	if res, err := r.ReadBack(ctx, false, time.Time{}, time.Now()); err != nil || res.Packs != 0 || res.Meta != 0 {
		t.Errorf("second read-back read files again: %+v, %v", res, err)
	}
	// restic check takes an exclusive lock, which serve restic --append-only lets it remove
	if err := r.Check(ctx); err != nil {
		t.Errorf("check: %v", err)
	}
	if locks, err := os.ReadDir(filepath.Join(remote, "locks")); err != nil || len(locks) != 0 {
		t.Errorf("check left %d lock(s), %v", len(locks), err)
	}
}

func TestDrillComparesRestoredFilesWithTheSource(t *testing.T) {
	ctx := context.Background()
	r, e, c, _ := setup(t)
	src := c.Sets[0].Paths[0]
	touched, changed := filepath.Join(src, "a.bin"), filepath.Join(src, "dir", "sub", "c")
	randFile(t, touched, 1000)
	randFile(t, changed, 10)
	randFile(t, filepath.Join(src, "dir", "b [1]*.txt"), 1000) // pattern metacharacters must be escaped
	randFile(t, filepath.Join(src, "dir", "caf\xe9.txt"), 10)  // a Latin-1 name, not UTF-8
	backup(t, e, src)
	d, err := r.Drill(ctx, c.Sets)
	if err != nil || len(d) != 1 || d[0].Compared != 4 || d[0].Skipped != 0 {
		t.Fatalf("drill = %+v, %v", d, err)
	}
	if left, err := os.ReadDir(filepath.Join(c.General.BaseDir, "restore")); err != nil || len(left) != 0 {
		t.Errorf("drill left %d scratch dir(s), %v", len(left), err)
	}

	// same size and mtime but other bytes is a mismatch; a touched file is skipped
	fi, err := os.Stat(changed)
	if err != nil {
		t.Fatal(err)
	}
	randFile(t, changed, 10)
	for path, mtime := range map[string]time.Time{changed: fi.ModTime(), touched: fi.ModTime().Add(time.Hour)} {
		if err := os.Chtimes(path, mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	d, err = r.Drill(ctx, c.Sets)
	if !errors.Is(err, errDrill) || len(d) != 1 || d[0].Compared != 2 || d[0].Skipped != 1 || !slices.Equal(d[0].Mismatches, []string{changed}) {
		t.Errorf("drill after the change = %+v, %v", d, err)
	}
}

func TestCompareEscrowDetectsADifferentKit(t *testing.T) {
	ctx := context.Background()
	r, _, _, remote := setup(t)
	if ok, err := r.CompareEscrow(ctx); ok || err != nil {
		t.Fatalf("no kit: %v, %v", ok, err)
	}
	kit := filepath.Join(r.StateDir, "escrow", "crit")
	if err := os.CopyFS(kit, os.DirFS(remote)); err != nil { // the repo also holds data/ etc., unused
		t.Fatal(err)
	}
	if ok, err := r.CompareEscrow(ctx); !ok || err != nil {
		t.Fatalf("equal kit: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(kit, "config"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CompareEscrow(ctx); !errors.Is(err, errEscrow) {
		t.Errorf("other config: %v, want errEscrow", err)
	}
}

// Corrupt or truncated packs are reported as critical, never recorded as
// verified and never deleted.
func TestCorruptPacksAreCritical(t *testing.T) {
	ctx := context.Background()
	r, e, c, remote := setup(t)
	src := c.Sets[0].Paths[0]
	for i := range 5 { // each backup adds at least a data and a tree pack: more than spotPacks
		randFile(t, filepath.Join(src, "dir", "new"+strconv.Itoa(i)), 5000)
		backup(t, e, src)
	}
	spot, err := r.ReadBack(ctx, true, time.Time{}, time.Now())
	if err != nil || spot.Packs != spotPacks || spot.Unverified < 1 {
		t.Fatalf("spot check = %+v, %v", spot, err)
	}
	if done, err := r.SeedComplete(ctx); err != nil || done {
		t.Errorf("seed complete with unverified packs: %v, %v", done, err)
	}
	// a read-back past its deadline reads nothing more and is no failure
	cut, err := r.ReadBack(ctx, false, time.Now().Add(-time.Second), time.Now())
	if err != nil || !cut.Cut || cut.Packs != 0 || cut.Unverified != spot.Unverified {
		t.Fatalf("read-back past its deadline = %+v, %v", cut, err)
	}

	_, todo, err := r.unverified(ctx)
	if err != nil || len(todo) == 0 {
		t.Fatal(todo, err)
	}
	var bad []string
	for i, p := range todo {
		bad = append(bad, "data/"+p.ID[:2]+"/"+p.ID)
		damage(t, filepath.Join(remote, bad[i]), i == 0)
	}
	slices.Sort(bad)
	before, err := os.ReadFile(r.verifiedPath())
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.ReadBack(ctx, false, time.Time{}, time.Now().Add(5*week))
	if !errors.Is(err, errMismatch) || !Critical(err) || exitcode.Code(err) != exitcode.Fail || !errors.Is(err, errLag) {
		t.Fatalf("corrupt packs: %v, want critical errMismatch and errLag", err)
	}
	if !slices.Equal(res.Mismatches, bad) || res.Unverified != len(bad) {
		t.Errorf("result = %+v, want mismatches %q", res, bad)
	}
	if after, err := os.ReadFile(r.verifiedPath()); err != nil || !bytes.Equal(before, after) {
		t.Errorf("a corrupt pack was recorded as verified (%v)", err)
	}
	for _, p := range bad {
		if _, err := os.Stat(filepath.Join(remote, p)); err != nil {
			t.Errorf("corrupt pack deleted: %v", err)
		}
	}

	r.Verify.FullRead = []string{"crit"}
	if label, err := r.Rotate(ctx, time.Now()); err == nil {
		t.Errorf("reread %s passed over corrupt packs", label)
	}
}

// A tree pack restic holds in its cache is still read from the remote.
func TestRotateFindsCorruptionTheCacheHides(t *testing.T) {
	ctx := context.Background()
	r, e, c, remote := setup(t)
	randFile(t, filepath.Join(c.Sets[0].Paths[0], "dir", "a.bin"), 1<<20)
	backup(t, e, c.Sets[0].Paths[0])
	cached, _ := filepath.Glob(filepath.Join(c.General.BaseDir, "cache", "*", "data", "*", "*"))
	if len(cached) == 0 {
		t.Fatal("no tree pack in restic's cache")
	}
	path := filepath.Join(remote, "data", filepath.Base(filepath.Dir(cached[0])), filepath.Base(cached[0]))
	damage(t, path, false)
	r.Verify.FullRead = []string{"crit"}
	if label, err := r.Rotate(ctx, time.Now()); err == nil {
		t.Fatalf("rotate %s passed over a tree pack corrupted on the remote", label)
	}
}
