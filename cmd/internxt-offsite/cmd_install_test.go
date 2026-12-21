package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

const fakeRclone = "#!/bin/sh\necho 'rclone v1.76.0'\n"

func zipOf(t *testing.T, entries map[string]string) []byte {
	t.Helper()
	var b bytes.Buffer
	zw := zip.NewWriter(&b)
	for name, body := range entries {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(f, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func hexSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// fakeReleases serves a fake restic .bz2 and rclone .zip per arch and points
// toolBase and toolSums at them; it returns the request counter.
func fakeReleases(t *testing.T) *atomic.Int32 {
	t.Helper()
	bz, err := os.ReadFile("testdata/fake-restic.bz2")
	if err != nil {
		t.Fatal(err)
	}
	oldBase, oldSums, oldVersions := toolBase, toolSums, wantVersions
	t.Cleanup(func() { toolBase, toolSums, wantVersions = oldBase, oldSums, oldVersions })
	wantVersions = map[string]string{"restic": "0.19.1", "rclone": "1.76.0"} // what the fakes print, whatever the real pins
	toolSums = map[string]map[string]string{"restic": {}, "rclone": {}}
	served := map[string][]byte{}
	for _, arch := range []string{"amd64", "arm64"} {
		dir := "rclone-v1.76.0-linux-" + arch
		zp := zipOf(t, map[string]string{dir + "/rclone": fakeRclone, dir + "/README.txt": "x"})
		served["/v0.19.1/restic_0.19.1_linux_"+arch+".bz2"] = bz
		served["/v1.76.0/"+dir+".zip"] = zp
		toolSums["restic"][arch], toolSums["rclone"][arch] = hexSum(bz), hexSum(zp)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if b, ok := served[r.URL.Path]; ok {
			_, _ = w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	toolBase = map[string]string{"restic": srv.URL, "rclone": srv.URL}
	return &hits
}

// tree records mode, content and mtime of every entry under base.
func tree(t *testing.T, base string) map[string]string {
	t.Helper()
	m := map[string]string{}
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		v := fmt.Sprintf("%v %d", fi.Mode(), fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			v += " " + hexSum(b)
		}
		m[strings.TrimPrefix(p, base)] = v
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestInstallLaysOutBaseAndKeepsOperatorFiles(t *testing.T) {
	hits := fakeReleases(t)
	base := filepath.Join(t.TempDir(), "base")
	for d, mode := range map[string]fs.FileMode{base: 0o700, filepath.Join(base, "logs"): 0o755} { // an older install's modes
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, mode); err != nil { // bypass umask
			t.Fatal(err)
		}
	}
	ctx := context.Background()
	if err := install(ctx, base, runtime.GOARCH, io.Discard); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]fs.FileMode{
		".": 0o755, "secrets": 0o700, "state": 0o700, "logs": 0o700, "restore": 0o700, "etc/hooks": 0o755,
		"bin/restic": 0o755, "bin/rclone": 0o755, "bin/internxt-offsite": 0o755, "etc/config.toml": 0o600,
	} {
		if fi, err := os.Stat(filepath.Join(base, name)); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want mode %v", name, fi, err, want)
		}
	}
	for name, want := range wantVersions {
		if v, err := binVersion(ctx, filepath.Join(base, "bin", name), want); err != nil {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}
	if c, _ := config.Load(filepath.Join(base, "etc", "config.toml")); c == nil || c.General.BaseDir != base {
		t.Errorf("starter config: %+v", c)
	}

	for name, data := range map[string]string{"etc/config.toml": "# mine\n", "secrets/restic.pw": "pw\n"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	before, downloads := tree(t, base), hits.Load()
	if err := install(ctx, base, runtime.GOARCH, io.Discard); err != nil {
		t.Fatalf("second install: %v", err)
	}
	if after := tree(t, base); !maps.Equal(after, before) || hits.Load() != downloads {
		t.Errorf("the second install downloaded %d files and changed the tree:\nbefore %v\nafter  %v", hits.Load()-downloads, before, after)
	}
}

// This binary cannot run on another arch, so only the tools are installed there.
func TestInstallForAnotherArchLeavesOutThisBinary(t *testing.T) {
	fakeReleases(t)
	base := filepath.Join(t.TempDir(), "base")
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
	if err := install(context.Background(), base, other, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "bin", "rclone")); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(filepath.Join(base, "bin", "internxt-offsite")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("this arch's binary was installed: %v", err)
	}
}

// install replaces a bin/rclone that others can write without running it for its version.
func TestInstallReplacesUntrustedToolWithoutRunningIt(t *testing.T) {
	fakeReleases(t)
	base := t.TempDir()
	marker := plantTree(t, base)
	if err := install(context.Background(), base, runtime.GOARCH, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("install ran the untrusted rclone")
	}
	if b, err := os.ReadFile(filepath.Join(base, "bin", "rclone")); err != nil || string(b) != fakeRclone {
		t.Errorf("the untrusted rclone was not replaced: %q %v", b, err)
	}
}

func TestInstallBadChecksumInstallsNothing(t *testing.T) {
	fakeReleases(t)
	toolSums["rclone"][runtime.GOARCH] = strings.Repeat("0", 64)
	base := filepath.Join(t.TempDir(), "base")
	if err := install(context.Background(), base, runtime.GOARCH, io.Discard); err == nil {
		t.Fatal("a download with the wrong checksum was accepted")
	}
	if _, err := os.Stat(base); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("base dir created despite the bad download: %v", err)
	}
}

func TestUnzipRclone(t *testing.T) {
	const want = "rclone-v1/rclone"
	for name, tt := range map[string]struct {
		entries map[string]string
		ok      bool
	}{
		"ok":               {map[string]string{want: "bin", "rclone-v1/rclone.1": "man"}, true},
		"traversal":        {map[string]string{want: "bin", "../../etc/cron.d/x": "evil"}, false},
		"nested traversal": {map[string]string{want: "bin", "rclone-v1/../../x": "evil"}, false},
		"absolute":         {map[string]string{want: "bin", "/etc/passwd": "evil"}, false},
		"missing":          {map[string]string{"rclone": "bin"}, false},
	} {
		b, err := unzipRclone(zipOf(t, tt.entries), want)
		if (err == nil) != tt.ok || tt.ok && string(b) != "bin" {
			t.Errorf("%s: %q %v, want ok %v", name, b, err, tt.ok)
		}
	}
	if _, err := unzipRclone([]byte("not a zip"), want); err == nil {
		t.Error("garbage accepted")
	}
}

func TestInstallUsage(t *testing.T) {
	for _, args := range [][]string{
		{"install"},
		{"install", "--base-dir", "rel/dir"},
		{"install", "--base-dir", "/a/../b"},
		{"install", "--base-dir", "/"},
		{"install", "--base-dir", "/srv/my backup"},
		{"install", "--base-dir", "/srv/a'b"},
		{"install", "--base-dir", "/x", "--arch", "386"},
		{"install", "--base-dir", "/x", "extra"},
		{"install", "--bogus"},
	} {
		if got := run(args, io.Discard); got != exitcode.Usage {
			t.Errorf("run(%q) = %d, want %d", args, got, exitcode.Usage)
		}
	}
}

func TestCheckTreeRefusesWritableDirs(t *testing.T) {
	base := t.TempDir()
	if err := os.Chmod(base, 0o755); err != nil { // t.TempDir is 0777 minus the umask
		t.Fatal(err)
	}
	if err := checkTree(base); err != nil { // nothing installed yet: missing files are reported elsewhere
		t.Fatalf("empty base: %v", err)
	}
	bin := filepath.Join(base, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "restic"), []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := checkTree(base); err != nil {
		t.Fatalf("tight tree: %v", err)
	}
	if err := os.Chmod(bin, 0o777); err != nil { // bypass umask
		t.Fatal(err)
	}
	if err := checkTree(base); err == nil {
		t.Error("a bin/ that others can write was trusted")
	}
}
