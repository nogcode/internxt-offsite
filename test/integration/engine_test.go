//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

// engStandIn is a local "rclone serve webdav" playing the Internxt proxy.
type engStandIn struct {
	cmd  *exec.Cmd
	once sync.Once
}

func engStartStandIn(t *testing.T, rclone, dir, addr, user, pass string) *engStandIn {
	t.Helper()
	cmd := exec.Command(rclone, "serve", "webdav", dir, "--addr", addr)
	// flags via env keep the password off argv
	cmd.Env = append(os.Environ(), "RCLONE_USER="+user, "RCLONE_PASS="+pass)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &engStandIn{cmd: cmd}
	t.Cleanup(s.kill)
	for range 100 {
		if c, err := net.Dial("tcp", addr); err == nil {
			_ = c.Close()
			return s
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("stand-in did not start")
	return nil
}

func (s *engStandIn) kill() {
	s.once.Do(func() {
		_ = s.cmd.Process.Kill()
		_ = s.cmd.Wait()
	})
}

func engFreeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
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
func engSetup(t *testing.T, addr string) (*engine.Engine, string) {
	t.Helper()
	base := t.TempDir()
	for _, d := range []string{"bin", "secrets", "state", "cache", "tmp"} {
		if err := os.Mkdir(filepath.Join(base, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	rclone := engTool(t, "rclone")
	for _, b := range []string{"restic", "rclone"} {
		if err := os.Symlink(engTool(t, b), filepath.Join(base, "bin", b)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(base, "secrets", "restic.pw"), []byte("ixo-test-restic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ob := exec.Command(rclone, "obscure", "-")
	ob.Stdin = strings.NewReader("ixo-test-pass")
	pass, err := ob.Output()
	if err != nil {
		t.Fatal(err)
	}
	conf := fmt.Sprintf("[inxt]\ntype = webdav\nurl = http://%s/\nvendor = other\nuser = ixo\npass = %s\n", addr, bytes.TrimSpace(pass))
	if err := os.WriteFile(filepath.Join(base, "secrets", "rclone.conf"), []byte(conf), 0o600); err != nil {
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
	addr := engFreeAddr(t)
	e, base := engSetup(t, addr)
	remote := t.TempDir()
	dav := engStartStandIn(t, e.Rclone, remote, addr, "ixo", "ixo-test-pass")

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

	dav.kill()
	if _, err := e.Snapshots(ctx); exitcode.Code(err) != exitcode.Transport {
		t.Fatalf("stand-in down: code %d (%v), want Transport", exitcode.Code(err), err)
	}

	if os.Getenv("IXO_SLOW") == "" {
		t.Log("skipping mid-upload kill (restic retries ~20 min); set IXO_SLOW=1 and -timeout 40m")
		return
	}
	dav = engStartStandIn(t, e.Rclone, remote, addr, "ixo", "ixo-test-pass")
	go func() { time.Sleep(5 * time.Second); dav.kill() }()
	if _, err := slow.Backup(ctx, engine.BackupOpts{Host: "nas", Paths: []string{src}}, nil); exitcode.Code(err) != exitcode.Transport {
		t.Fatalf("stand-in killed mid-upload: code %d (%v), want Transport", exitcode.Code(err), err)
	}
}
