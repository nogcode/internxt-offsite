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
	"strings"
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

func TestIntegration(t *testing.T) {
	ctx := context.Background()
	r, e, c, remote := setup(t)
	src := c.Sets[0].Paths[0]
	randFile(t, filepath.Join(src, "a.bin"), 3<<20)
	randFile(t, filepath.Join(src, "dir", "b [1]*.txt"), 1000) // pattern metacharacters must be escaped
	randFile(t, filepath.Join(src, "dir", "sub", "c"), 10)
	randFile(t, filepath.Join(src, "dir", "caf\xe9.txt"), 10) // a Latin-1 name, not UTF-8
	backup(t, e, src)

	res, err := r.ReadBack(ctx, false, time.Now())
	if err != nil || res.Packs < 2 || res.Meta < 2 || res.Unverified != 0 || len(res.Mismatches) != 0 {
		t.Fatalf("read-back = %+v, %v", res, err)
	}
	if res, err := r.ReadBack(ctx, false, time.Now()); err != nil || res.Packs != 0 || res.Meta != 0 {
		t.Fatalf("second read-back re-read packs or index/snapshot files: %+v, %v", res, err)
	}
	if done, err := r.SeedComplete(ctx); err != nil || !done {
		t.Fatalf("seed complete = %v, %v", done, err)
	}

	// restic check takes an exclusive lock; serve restic --append-only lets it remove the lock
	if err := r.Check(ctx); err != nil {
		t.Fatalf("check through append-only: %v", err)
	}
	if locks, _ := os.ReadDir(filepath.Join(remote, "locks")); len(locks) != 0 {
		t.Errorf("check left %d lock(s)", len(locks))
	}
	if label, err := r.Rotate(ctx, time.Now()); err != nil {
		t.Fatalf("rotate %s: %v", label, err)
	}

	// drill: every file compared, the scratch dir removed
	d, err := r.Drill(ctx, c.Sets)
	if err != nil || len(d) != 1 || d[0].Compared != 4 || d[0].Skipped != 0 {
		t.Fatalf("drill = %+v, %v", d, err)
	}
	if left, _ := os.ReadDir(filepath.Join(c.General.BaseDir, "restore")); len(left) != 0 {
		t.Errorf("drill left %d scratch dir(s)", len(left))
	}
	// same size and mtime but other bytes is a mismatch; a touched file is skipped
	c0 := filepath.Join(src, "dir", "sub", "c")
	fi, _ := os.Stat(c0)
	randFile(t, c0, 10)
	_ = os.Chtimes(c0, fi.ModTime(), fi.ModTime())
	_ = os.Chtimes(filepath.Join(src, "a.bin"), time.Now(), time.Now())
	if d, err := r.Drill(ctx, c.Sets); !errors.Is(err, errDrill) || len(d) != 1 || d[0].Compared != 2 || d[0].Skipped != 1 || len(d[0].Mismatches) != 1 {
		t.Fatalf("drill after change = %+v, %v", d, err)
	}

	// escrow: absent, equal, then differing
	if ok, err := r.CompareEscrow(ctx); ok || err != nil {
		t.Fatalf("no escrow: %v, %v", ok, err)
	}
	esc := filepath.Join(r.StateDir, "escrow", "crit")
	if err := os.CopyFS(esc, os.DirFS(remote)); err != nil { // the repo also holds data/ etc., unused
		t.Fatal(err)
	}
	if ok, err := r.CompareEscrow(ctx); !ok || err != nil {
		t.Fatalf("escrow equal: %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(esc, "config"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := r.CompareEscrow(ctx); !errors.Is(err, errEscrow) || !strings.Contains(err.Error(), "config (differs)") {
		t.Fatalf("escrow differs: %v", err)
	}

	// seed sweep: a 1-byte budget still reads back the oldest pack
	randFile(t, filepath.Join(src, "new.bin"), 2<<20)
	randFile(t, filepath.Join(src, "dir", "new2"), 5000)
	backup(t, e, src)
	r.Verify.SeedDailyGB = "0.000000001"
	res, err = r.ReadBack(ctx, true, time.Now())
	if err != nil || res.Packs != 1 || res.Unverified < 1 {
		t.Fatalf("seed read-back = %+v, %v", res, err)
	}
	if done, _ := r.SeedComplete(ctx); done {
		t.Fatal("seed complete with unverified packs")
	}

	// corrupt every unverified pack on the remote's disk: truncate one, flip a byte in the others
	_, todo, err := r.unverified(ctx)
	if err != nil || len(todo) == 0 {
		t.Fatal(todo, err)
	}
	for i, p := range todo {
		path := filepath.Join(remote, "data", p.ID[:2], p.ID)
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			b = b[:len(b)/2]
		} else {
			b[len(b)/2] ^= 0xff
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := os.ReadFile(r.verifiedPath())
	res, err = r.ReadBack(ctx, false, time.Now().Add(5*week))
	if !errors.Is(err, errMismatch) || !Critical(err) || exitcode.Code(err) != exitcode.Fail || !errors.Is(err, errLag) {
		t.Fatalf("corrupt packs: %v, want critical errMismatch and errLag", err)
	}
	if len(res.Mismatches) != len(todo) || res.Unverified != len(todo) {
		t.Fatalf("result = %+v, want %d mismatches", res, len(todo))
	}
	for _, p := range todo {
		if !strings.Contains(err.Error(), p.ID) {
			t.Errorf("error does not name pack %s", p.ID)
		}
	}
	if after, _ := os.ReadFile(r.verifiedPath()); !bytes.Equal(before, after) {
		t.Error("a corrupt pack was recorded as verified")
	}
	if _, err := os.Stat(filepath.Join(remote, "data", todo[0].ID[:2], todo[0].ID)); err != nil {
		t.Errorf("corrupt pack deleted: %v", err)
	}

	// a failing subset check does not advance the cursor
	es, _ := readEntries(r.subsetsPath())
	r.Verify.SubsetT = 1 << 8
	now := time.Now()
	label, err := r.Rotate(ctx, now)
	if err == nil {
		t.Fatalf("rotate over corrupt packs passed (%s)", label)
	}
	if again, _ := r.Rotate(ctx, now.Add(week)); again != label {
		t.Errorf("after failure checked %s, want %s again", again, label)
	}
	if es2, _ := readEntries(r.subsetsPath()); len(es2) != len(es)+2 || es2[len(es2)-1].ok {
		t.Errorf("subsets log = %+v", es2)
	}
}

// TestRotateReadsRemote: a tree pack restic holds in its cache is still read
// from the remote, so its corruption there fails the weekly check.
func TestRotateReadsRemote(t *testing.T) {
	ctx := context.Background()
	r, e, c, remote := setup(t)
	randFile(t, filepath.Join(c.Sets[0].Paths[0], "dir", "a.bin"), 1<<20)
	backup(t, e, c.Sets[0].Paths[0])
	cached, _ := filepath.Glob(filepath.Join(c.General.BaseDir, "cache", "*", "data", "*", "*"))
	if len(cached) == 0 {
		t.Fatal("no tree pack in restic's cache")
	}
	path := filepath.Join(remote, "data", filepath.Base(filepath.Dir(cached[0])), filepath.Base(cached[0]))
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[len(b)/2] ^= 0xff
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	r.Verify.FullRead = []string{"crit"}
	if label, err := r.Rotate(ctx, time.Now()); err == nil {
		t.Fatalf("rotate %s passed over a tree pack corrupted on the remote", label)
	}
}

// TestAutoBudgetIdleWeek: with seed_daily_gb = "auto" and nothing uploaded for
// a week the average is 0; the read-back then reads the whole backlog.
func TestAutoBudgetIdleWeek(t *testing.T) {
	r, e, c, _ := setup(t)
	randFile(t, filepath.Join(c.Sets[0].Paths[0], "a.bin"), 1<<20)
	backup(t, e, c.Sets[0].Paths[0])
	res, err := r.ReadBack(context.Background(), true, time.Now().Add(8*24*time.Hour))
	if err != nil || res.Packs < 2 || res.Unverified != 0 {
		t.Fatalf("read-back = %+v, %v; want every pack read", res, err)
	}
}
