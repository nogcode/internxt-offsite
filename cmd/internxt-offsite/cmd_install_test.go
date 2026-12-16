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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/hooks"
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
	oldBase, oldSums := toolBase, toolSums
	t.Cleanup(func() { toolBase, toolSums = oldBase, oldSums })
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

func TestInstall(t *testing.T) {
	hits := fakeReleases(t)
	base := filepath.Join(t.TempDir(), "base")
	if err := os.Mkdir(base, 0o700); err != nil { // an existing dir: MkdirAll alone would keep its mode
		t.Fatal(err)
	}
	logs := filepath.Join(base, "logs")
	if err := os.Mkdir(logs, 0o755); err != nil { // an older install's world-readable logs/
		t.Fatal(err)
	}
	if err := os.Chmod(logs, 0o755); err != nil { // bypass umask
		t.Fatal(err)
	}
	ctx := context.Background()
	var out bytes.Buffer
	if err := install(ctx, base, runtime.GOARCH, &out); err != nil {
		t.Fatalf("install: %v\n%s", err, out.String())
	}
	for _, d := range installDirs {
		if fi, err := os.Stat(filepath.Join(base, d.name)); err != nil || !fi.IsDir() || fi.Mode().Perm() != d.mode {
			t.Errorf("%s: %v %v", d.name, fi, err)
		}
	}
	if fi, err := os.Stat(logs); err != nil || fi.Mode().Perm() != 0o700 { // reports and tick.log name paths and sets
		t.Errorf("logs: %v %v", fi, err)
	}
	for name, want := range map[string]struct {
		mode fs.FileMode
		data []byte
	}{
		"bin/restic":           {0o755, nil},
		"bin/rclone":           {0o755, []byte(fakeRclone)},
		"bin/internxt-offsite": {0o755, nil},
		"etc/config.toml":      {0o600, nil},
	} {
		p := filepath.Join(base, name)
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != want.mode {
			t.Errorf("%s: %v %v", name, fi, err)
			continue
		}
		if b, _ := os.ReadFile(p); want.data != nil && !bytes.Equal(b, want.data) {
			t.Errorf("%s: unexpected content", name)
		}
	}
	for name, want := range wantVersions {
		if v, err := binVersion(ctx, filepath.Join(base, "bin", name), want); err != nil {
			t.Errorf("%s: %q %v", name, v, err)
		}
	}
	c, err := config.Load(filepath.Join(base, "etc", "config.toml"))
	if c == nil || c.General.BaseDir != base || len(c.Repos) != 2 {
		t.Fatalf("starter config: %+v %v", c, err)
	}
	nextSteps(&out, base)
	for _, w := range []string{"config.toml: starter written", "bin/internxt-offsite setup", "config, option l", "doctor", "every 15 minutes:\n   PATH=" + hooks.MinimalPath + " " +
		filepath.Join(base, "bin", "internxt-offsite") + " -c " + filepath.Join(base, "etc", "config.toml") + " run-due >> " + filepath.Join(base, "logs", "tick.log") + " 2>&1\n"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
	if hits.Load() != 2 {
		t.Errorf("downloads = %d, want 2", hits.Load())
	}

	// second run: operator files stay, nothing is downloaded or rewritten
	if err := os.WriteFile(filepath.Join(base, "etc", "config.toml"), []byte("# mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "secrets", "restic.pw"), []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := tree(t, base)
	out.Reset()
	if err := install(ctx, base, runtime.GOARCH, &out); err != nil {
		t.Fatalf("second install: %v", err)
	}
	if after := tree(t, base); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("second run changed the tree:\nbefore %v\nafter  %v", before, after)
	}
	if hits.Load() != 2 || strings.Contains(out.String(), ": installed\n") || !strings.Contains(out.String(), "config.toml: exists, kept") {
		t.Errorf("second run: %d downloads\n%s", hits.Load(), out.String())
	}

	// a foreign arch always downloads and never copies this binary
	other := map[string]string{"amd64": "arm64", "arm64": "amd64"}[runtime.GOARCH]
	out.Reset()
	if err := install(ctx, base, other, &out); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 4 || !strings.Contains(out.String(), "bin/internxt-offsite: not copied") {
		t.Errorf("foreign arch: %d downloads\n%s", hits.Load(), out.String())
	}
}

// install replaces a bin/rclone that others can write without running it for its version.
func TestInstallUntrustedTool(t *testing.T) {
	fakeReleases(t)
	base := t.TempDir()
	marker := plantTree(t, base)
	var out bytes.Buffer
	if err := install(context.Background(), base, runtime.GOARCH, &out); err != nil {
		t.Fatalf("install: %v\n%s", err, out.String())
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("install ran the untrusted rclone")
	}
	if !strings.Contains(out.String(), "OK    bin/rclone: installed") {
		t.Errorf("the untrusted rclone was not replaced:\n%s", out.String())
	}
}

func TestInstallBadChecksum(t *testing.T) {
	fakeReleases(t)
	toolSums["rclone"][runtime.GOARCH] = strings.Repeat("0", 64)
	base := filepath.Join(t.TempDir(), "base")
	err := install(context.Background(), base, runtime.GOARCH, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(base); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("base dir created despite the bad download: %v", err)
	}
}

func TestUnzipRclone(t *testing.T) {
	const want = "rclone-v1.76.0-linux-amd64/rclone"
	tests := []struct {
		name    string
		entries map[string]string
		err     string
	}{
		{"ok", map[string]string{want: "bin", "rclone-v1.76.0-linux-amd64/rclone.1": "man"}, ""},
		{"traversal", map[string]string{want: "bin", "../../etc/cron.d/x": "evil"}, "unsafe entry"},
		{"nested traversal", map[string]string{want: "bin", "rclone-v1.76.0-linux-amd64/../../x": "evil"}, "unsafe entry"},
		{"absolute", map[string]string{want: "bin", "/etc/passwd": "evil"}, "unsafe entry"},
		{"missing", map[string]string{"rclone": "bin"}, "no " + want},
	}
	for _, tt := range tests {
		b, err := unzipRclone(zipOf(t, tt.entries), want)
		if tt.err == "" && (err != nil || string(b) != "bin") {
			t.Errorf("%s: %q %v", tt.name, b, err)
		}
		if tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.err)
		}
	}
	if _, err := unzipRclone([]byte("not a zip"), want); err == nil {
		t.Error("garbage accepted")
	}
}

// TestPinsMatchDevTools keeps the two copies of the pins equal.
func TestPinsMatchDevTools(t *testing.T) {
	b, err := os.ReadFile("../../scripts/dev-tools.sh")
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for name, v := range wantVersions {
		if !strings.Contains(s, "\n"+name+"_ver="+v+"\n") {
			t.Errorf("dev-tools.sh: %s_ver is not %s", name, v)
		}
	}
	re := regexp.MustCompile(`(amd64|arm64)\)\s+restic_sum=([0-9a-f]{64})\s+rclone_sum=([0-9a-f]{64})`)
	m := re.FindAllStringSubmatch(s, -1)
	if len(m) != 2 {
		t.Fatalf("dev-tools.sh: found %d arch blocks, want 2", len(m))
	}
	for _, g := range m {
		if toolSums["restic"][g[1]] != g[2] || toolSums["rclone"][g[1]] != g[3] {
			t.Errorf("%s sums differ from dev-tools.sh", g[1])
		}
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

func TestCheckTree(t *testing.T) {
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
	if err := checkTree(base); err == nil || !strings.Contains(err.Error(), "writable by group or others") {
		t.Errorf("group-writable bin/: %v", err)
	}
}
