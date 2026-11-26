//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

// Fault texts as rclone 1.76.0 prints them (research-native-errors.json); the wrapper
// testdata/rclone prints one when base/fault/<subcommand> holds it.
const (
	faultAuth      = "2026/11/26 17:19:01 CRITICAL: Failed to create file system for \"inxt:\": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)\n"
	faultTransport = "2026/11/26 17:19:01 CRITICAL: Failed to create file system for \"inxt:\": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get \"https://gateway.internxt.com/drive/users/cli/refresh\": dial tcp 127.0.0.1:443: connect: connection refused\n"
)

// engRemote installs the fault wrapper as bin/rclone over the real rclone, writes
// secrets/rclone.conf as an alias of a temp dir and returns that dir. The canned
// about (1 GiB used of 10 TiB) keeps quota strings independent of the host disk.
func engRemote(t *testing.T, base string) string {
	t.Helper()
	wrapper, err := os.ReadFile("testdata/rclone")
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, filepath.Join(base, "bin", "rclone"), string(wrapper), 0o755)
	if err := os.Symlink(engTool(t, "rclone"), filepath.Join(base, "bin", "rclone.real")); err != nil {
		t.Fatal(err)
	}
	runWrite(t, filepath.Join(base, "fault", "about"), "out\n"+`{"total":10995116277760,"used":1073741824,"free":10994042535936}`+"\n", 0o600)
	remote := t.TempDir()
	runWrite(t, filepath.Join(base, "secrets", "rclone.conf"), "[inxt]\ntype = alias\nremote = "+remote+"\n", 0o600)
	return remote
}

// engFault makes the wrapper answer rclone <name> with text; "" removes the fault.
// It may run on any goroutine that ends before the test does.
func engFault(t *testing.T, base, name, text string) {
	p := filepath.Join(base, "fault", name)
	var err error
	if text == "" {
		err = os.Remove(p)
	} else {
		err = os.WriteFile(p, []byte(text), 0o600)
	}
	if err != nil {
		t.Errorf("fault %s: %v", name, err)
	}
}

func engTool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s not on PATH: run make tools, then make integration", name)
	}
	return p
}

// engSetup lays out base_dir like production and returns an Engine for repo "crit".
func engSetup(t *testing.T) (*engine.Engine, string) {
	t.Helper()
	base := t.TempDir()
	for _, d := range []string{"bin", "secrets", "state", "cache", "tmp"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(engTool(t, "restic"), filepath.Join(base, "bin", "restic")); err != nil {
		t.Fatal(err)
	}
	engRemote(t, base)
	if err := os.WriteFile(filepath.Join(base, "secrets", "restic.pw"), []byte("ixo-test-restic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	c.Bandwidth.Timetable = "00:00,100M 23:59,100M" // spaces and commas must survive -o and rclone.args parsing
	e, err := engine.New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	e.Grace = 30 * time.Second
	return e, base
}

func engWriteTree(t *testing.T, root string, files map[string]int) {
	t.Helper()
	for name, size := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		b := make([]byte, size)
		_, _ = rand.Read(b)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// engCompare checks every regular file under src exists byte-identical under dst.
func engCompare(t *testing.T, src, dst string) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		a, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil {
			return err
		}
		if !bytes.Equal(a, b) {
			return fmt.Errorf("%s differs after restore", rel)
		}
		n++
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("compare: %v (%d files)", err, n)
	}
}

func TestEngine(t *testing.T) {
	ctx := context.Background()
	e, base := engSetup(t)

	if _, err := e.Snapshots(ctx); exitcode.Code(err) != exitcode.Fail || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("snapshots before init: %v", err)
	}
	if err := e.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}

	src := filepath.Join(base, "src")
	engWriteTree(t, src, map[string]int{"a.txt": 10, "dir/b.bin": 3 << 20, "dir/sub/c.bin": 100 << 10, "empty": 0})
	var progress int
	sum, err := e.Backup(ctx, engine.BackupOpts{Host: "nas", Tags: []string{"crit"}, Paths: []string{src}}, func(engine.Status) { progress++ })
	if err != nil {
		t.Fatalf("backup: %v", err)
	}
	if sum == nil || sum.SnapshotID == "" || sum.FilesNew != 4 || sum.TotalBytesProcessed != 3<<20+100<<10+10 {
		t.Fatalf("summary = %+v", sum)
	}
	t.Logf("backup: %+v, %d progress lines", *sum, progress)

	snaps, err := e.Snapshots(ctx, "--tag", "crit")
	if err != nil || len(snaps) != 1 || snaps[0].ID != sum.SnapshotID || snaps[0].Hostname != "nas" {
		t.Fatalf("snapshots = %+v, %v", snaps, err)
	}
	if packs, err := e.List(ctx, "packs"); err != nil || len(packs) == 0 {
		t.Fatalf("list packs = %v, %v", packs, err)
	}
	var cfg bytes.Buffer
	if err := e.Cat(ctx, &cfg, "config"); err != nil || !strings.Contains(cfg.String(), `"version": 2`) {
		t.Fatalf("cat config = %s, %v", cfg.String(), err)
	}
	if _, err := e.Check(ctx); err != nil {
		t.Fatalf("check: %v", err)
	}

	target := filepath.Join(base, "restore")
	if err := e.Restore(ctx, sum.SnapshotID, target); err != nil {
		t.Fatalf("restore: %v", err)
	}
	engCompare(t, src, filepath.Join(target, src))

	// a cancelled backup stops on SIGINT and reports ErrInterrupted
	engWriteTree(t, src, map[string]int{"big.bin": 16 << 20})
	slow := *e
	slow.BWLimit = "1M"
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	_, err = slow.Backup(cctx, engine.BackupOpts{Host: "nas", Paths: []string{src}}, nil)
	cancel()
	if !errors.Is(err, engine.ErrInterrupted) {
		t.Fatalf("cancelled backup: %v, want ErrInterrupted", err)
	}
	if err := e.Unlock(ctx); err != nil {
		t.Fatalf("unlock: %v", err)
	}

	engFault(t, base, "serve", faultTransport)
	if _, err := e.Snapshots(ctx); exitcode.Code(err) != exitcode.Transport {
		t.Fatalf("remote down: code %d (%v), want Transport", exitcode.Code(err), err)
	}
	engFault(t, base, "serve", "")

	// rclone dies mid-upload: restic sees its stdio close and stops at once
	go func() {
		time.Sleep(2 * time.Second)
		_ = exec.Command("pkill", "-KILL", "-f", base+"/bin/rclone.real serve restic").Run()
	}()
	if _, err := slow.Backup(ctx, engine.BackupOpts{Host: "nas", Paths: []string{src}}, nil); exitcode.Code(err) != exitcode.Transport {
		t.Fatalf("rclone killed mid-upload: code %d (%v), want Transport", exitcode.Code(err), err)
	}
}
