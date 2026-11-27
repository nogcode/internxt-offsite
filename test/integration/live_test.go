//go:build integration

package integration

import (
	"cmp"
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

// liveDirRE is the only shape of directory TestLive may purge.
var liveDirRE = regexp.MustCompile(`^(dev|probe)/ixo-live-[0-9]+-[0-9]+$`)

// TestLive runs the real engine and transport against the real Internxt account
// (make live). It uses the "inxt" remote of the rclone config (the user's own, or
// IXO_LIVE_RCLONE_CONFIG) and works only under inxt:dev/ixo-live-<unix>-<pid>/
// (inxt:probe/... with IXO_LIVE_DIR=probe, on the NAS), which it purges at the end.
func TestLive(t *testing.T) {
	if os.Getenv("IXO_LIVE") != "1" {
		t.Skip("talks to the real Internxt account: set IXO_LIVE=1 (make live)")
	}
	conf := os.Getenv("IXO_LIVE_RCLONE_CONFIG")
	if conf == "" {
		d, err := os.UserConfigDir()
		if err != nil {
			t.Fatalf("rclone config: %v (set IXO_LIVE_RCLONE_CONFIG)", err)
		}
		conf = filepath.Join(d, "rclone", "rclone.conf")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	defer cancel()

	base := t.TempDir()
	for _, d := range []string{"secrets", "cache", "tmp"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "secrets", "restic.pw"), []byte(rand.Text()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir := fmt.Sprintf("%s/ixo-live-%d-%d", cmp.Or(os.Getenv("IXO_LIVE_DIR"), "dev"), time.Now().Unix(), os.Getpid())
	if !liveDirRE.MatchString(dir) {
		t.Fatalf("IXO_LIVE_DIR must be dev or probe, got inxt:%s", dir)
	}
	t.Logf("working under inxt:%s", dir)
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"live": {Remote: dir + "/restic"}}
	e, err := engine.New(c, "live")
	if err != nil {
		t.Fatal(err)
	}
	e.Restic, e.Rclone = engTool(t, "restic"), engTool(t, "rclone")
	t.Logf("restic %s, rclone %s", e.Restic, e.Rclone)
	e.Env = append(e.Env, "RCLONE_CONFIG="+conf) // exec keeps the last value
	r := transport.NewRemote(c)
	r.Rclone, r.Conf, r.Env = e.Rclone, conf, append(r.Env, "RCLONE_CONFIG="+conf)

	if err := r.CheckConf(); err != nil {
		t.Fatalf("CheckConf: %v", err)
	}
	if err := r.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	u, err := r.Usage(ctx)
	if err != nil || u.Limit <= 0 || u.Used < 0 {
		t.Fatalf("Usage = %+v, %v", u, err)
	}
	t.Logf("usage before: %d of %d bytes", u.Used, u.Limit)

	t.Cleanup(func() {
		if !liveDirRE.MatchString(dir) {
			t.Fatalf("refusing to purge inxt:%s", dir)
		}
		// 15m test + 2m restic grace + 2m purge stays under go test -timeout 20m
		pctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(pctx, r.Rclone, "purge", "--tpslimit", "3", "inxt:"+dir)
		cmd.Env = r.Env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("purge inxt:%s: %v (if it still exists, remove it by hand)\n%s", dir, err, out)
		}
	})

	if err := e.Init(ctx); err != nil {
		t.Fatalf("Init: %v", err)
	}
	src := filepath.Join(base, "src")
	engWriteTree(t, src, map[string]int{"a.txt": 10, "dir/b.bin": 4 << 20, "dir/sub/c.bin": 100 << 10})
	sum, err := e.Backup(ctx, engine.BackupOpts{Host: "ixo-live", Paths: []string{src}}, nil)
	if err != nil || sum == nil || sum.SnapshotID == "" {
		t.Fatalf("Backup = %+v, %v", sum, err)
	}
	snaps, err := e.Snapshots(ctx)
	if err != nil || len(snaps) != 1 || snaps[0].ID != sum.SnapshotID {
		t.Fatalf("Snapshots = %+v, %v; want only %s", snaps, err, sum.SnapshotID)
	}
	if out, err := e.Check(ctx); err != nil {
		t.Fatalf("Check: %v\n%s", err, out)
	}
	target := filepath.Join(base, "restore")
	if err := e.Restore(ctx, sum.SnapshotID, target); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	engCompare(t, src, filepath.Join(target, src))
	// The daily protection: a forget through the append-only profile must be
	// refused. Engine.Forget is mutating by design, so restic is run directly.
	forget := exec.CommandContext(ctx, e.Restic, "-r", e.Repo, "-o", "rclone.program="+e.Rclone,
		"-o", "rclone.args=serve restic --stdio --append-only --tpslimit 3 --tpslimit-burst 3", "forget", sum.SnapshotID)
	forget.Env = e.Env
	if out, err := forget.CombinedOutput(); err == nil {
		t.Errorf("forget through --append-only succeeded:\n%s", out)
	} else {
		t.Logf("append-only forget refused: %v", err)
	}
	if snaps, err := e.Snapshots(ctx); err != nil || len(snaps) != 1 {
		t.Fatalf("after the refused forget: Snapshots = %+v, %v; want 1", snaps, err)
	}

	if u, err := r.Usage(ctx); err != nil {
		t.Logf("usage after: %v", err)
	} else {
		t.Logf("usage after: %d of %d bytes (lags the upload)", u.Used, u.Limit)
	}
}
