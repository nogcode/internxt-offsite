package main

import (
	"archive/zip"
	"bytes"
	"compress/bzip2"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"syscall"
	"time"

	"github.com/NGarate/internxt-offsite/deploy"
	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/hooks"
)

// proxyImage is the pinned proxy (ADR-002 §2); only the starter config gets it.
const proxyImage = "internxt/webdav:v1.6.10@sha256:a455c36064400d33da6ffd895a334cb94e0837cc885676c0d26f5c7894a13339"

// toolSums are the sha256 of the release archives of wantVersions; scripts/dev-tools.sh
// holds the only other copy and TestPinsMatchDevTools keeps them equal.
var toolSums = map[string]map[string]string{
	"restic": {
		"amd64": "f415415624dcc452f2a02b8c33641791a8c6d6d3b65bbb3543fcf9a25151585c",
		"arm64": "a5f64aaab53d51e311fa3829124c5b703f2d14cf187d8640b6be3b2b49376465",
	},
	"rclone": {
		"amd64": "349ac8fba6ff65d6247043f1750cdcb518ec5d500ef91463a10d37c0ccdf3702",
		"arm64": "7e1e8d69654941b7b7df84ee74c5f7fb09cce7d5496947fb7bf16b55ff427d10",
	},
}

// toolBase is the download root per tool; tests point it at an httptest server.
var toolBase = map[string]string{
	"restic": "https://github.com/restic/restic/releases/download",
	"rclone": "https://downloads.rclone.org",
}

// maxDownload caps archives and extracted binaries (both are ~30 MB).
const maxDownload = 256 << 20

// installDirs are the base_dir layout and modes; cache, tmp and restore hold
// repo data or restored plaintext, so they stay 0700 like ensureDirs and drill make them.
var installDirs = []struct {
	name string
	mode fs.FileMode
}{
	{".", 0o755}, {"bin", 0o755}, {"etc", 0o755}, {"etc/hooks", 0o755}, {"proxy", 0o755}, {"logs", 0o755}, {"escrow", 0o755},
	{"secrets", 0o700}, {"proxy-home", 0o700}, {"state", 0o700},
	{"cache", 0o700}, {"tmp", 0o700}, {"restore", 0o700},
}

func cmdInstall(args []string) error {
	flags := flag.NewFlagSet("install", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	base := flags.String("base-dir", "", "absolute install directory, e.g. /srv/internxt-offsite")
	arch := flags.String("arch", runtime.GOARCH, "amd64 or arm64")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		return usageError("usage: install --base-dir <dir> [--arch amd64|arm64]")
	}
	if !filepath.IsAbs(*base) || filepath.Clean(*base) != *base || *base == "/" {
		return usageError("install: --base-dir must be an absolute clean path, got %q", *base)
	}
	if _, ok := toolSums["restic"][*arch]; !ok {
		return usageError("install: --arch must be amd64 or arm64, got %q", *arch)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return install(ctx, *base, *arch, os.Stdout)
}

// install lays out base and places the binaries, the proxy files and a starter
// config. It is idempotent: existing config.toml and secrets are never touched.
func install(ctx context.Context, base, arch string, w io.Writer) error {
	if os.Geteuid() != 0 {
		fmt.Fprintln(w, "WARN  install: not running as root; production needs root-owned files")
	}
	files := map[string][]byte{}
	// a foreign arch can neither take this binary nor run "version" on the installed tools
	native := arch == runtime.GOARCH
	if native {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if files["bin/internxt-offsite"], err = os.ReadFile(self); err != nil { //nolint:gosec // the running binary
			return err
		}
	} else {
		fmt.Fprintf(w, "WARN  bin/internxt-offsite: not copied (this binary is linux/%s); copy the linux/%s build there\n", runtime.GOARCH, arch)
	}
	// download and verify first: a bad archive must leave base untouched
	for _, name := range slices.Sorted(maps.Keys(wantVersions)) {
		if v, err := binVersion(ctx, filepath.Join(base, "bin", name), wantVersions[name]); native && err == nil {
			fmt.Fprintf(w, "OK    bin/%s: %s already installed\n", name, v)
			continue
		}
		data, err := fetchTool(ctx, name, arch)
		if err != nil {
			return err
		}
		files["bin/"+name] = data
	}

	for _, d := range installDirs {
		p := filepath.Join(base, d.name)
		if err := os.MkdirAll(p, d.mode); err != nil {
			return err
		}
		if err := os.Chmod(p, d.mode); err != nil { // MkdirAll keeps an existing dir's mode
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if err := place(w, base, name, files[name], 0o755); err != nil {
			return err
		}
	}
	// tool-owned: always the embedded version (internal/transport runs this compose file)
	if err := place(w, base, "etc/compose.yaml", deploy.Compose, 0o644); err != nil {
		return err
	}
	if err := place(w, base, "proxy/entrypoint.sh", deploy.Entrypoint, 0o644); err != nil {
		return err
	}

	cfg := filepath.Join(base, "etc", "config.toml")
	_, err := os.Lstat(cfg)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := config.Write(cfg, starterConfig(base)); err != nil {
			return err
		}
		fmt.Fprintln(w, "OK    etc/config.toml: starter written (no sets yet: run config)")
	case err != nil:
		return err
	default:
		fmt.Fprintln(w, "OK    etc/config.toml: exists, kept")
	}
	if err := checkTree(base); err != nil { // e.g. a base_dir made through a share, or files a user can replace
		return fmt.Errorf("install: %w; tick runs these as root: make them root-owned and not group/other-writable", err)
	}
	nextSteps(w, base)
	return nil
}

// place writes data to base/name with mode unless it is already there.
func place(w io.Writer, base, name string, data []byte, mode fs.FileMode) error {
	changed, err := writeAtomic(filepath.Join(base, name), data, mode)
	if err != nil {
		return fmt.Errorf("install %s: %w", name, err)
	}
	if changed {
		fmt.Fprintf(w, "OK    %s: installed\n", name)
	} else {
		fmt.Fprintf(w, "OK    %s: unchanged\n", name)
	}
	return nil
}

// writeAtomic renames a temp file with the final mode into place, so a running
// tick never sees a partial or non-executable binary. It reports false when
// path already holds data with mode.
func writeAtomic(path string, data []byte, mode fs.FileMode) (bool, error) {
	if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm() == mode {
		if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, data) { //nolint:gosec // fixed names under base_dir
			return false, nil
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".install-*.tmp")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name()) // fails harmlessly after the rename
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	return err == nil, err
}

func toolURL(name, arch string) string {
	v := wantVersions[name]
	if name == "restic" {
		return fmt.Sprintf("%s/v%s/restic_%s_linux_%s.bz2", toolBase[name], v, v, arch)
	}
	return fmt.Sprintf("%s/v%s/rclone-v%s-linux-%s.zip", toolBase[name], v, v, arch)
}

// fetchTool downloads the pinned archive, checks its sha256 before any parsing
// and returns the extracted binary.
func fetchTool(ctx context.Context, name, arch string) ([]byte, error) {
	u := toolURL(name, arch)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req) //nolint:gosec // pinned URL, checked by sha256
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s: %s", name, u, resp.Status)
	}
	data, err := readCapped(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", name, err)
	}
	sum := sha256.Sum256(data)
	if got, want := hex.EncodeToString(sum[:]), toolSums[name][arch]; got != want {
		return nil, fmt.Errorf("download %s: %s: sha256 %s, want %s; nothing installed", name, u, got, want)
	}
	if name == "restic" {
		bin, err := readCapped(bzip2.NewReader(bytes.NewReader(data)))
		if err != nil {
			return nil, fmt.Errorf("extract restic: %w", err)
		}
		return bin, nil
	}
	return unzipRclone(data, fmt.Sprintf("rclone-v%s-linux-%s/rclone", wantVersions[name], arch))
}

// unzipRclone returns entry want; any entry escaping the archive root fails the whole archive.
func unzipRclone(data []byte, want string) ([]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("extract rclone: %w", err)
	}
	var found *zip.File
	for _, f := range zr.File {
		if !filepath.IsLocal(f.Name) {
			return nil, fmt.Errorf("extract rclone: unsafe entry %q", f.Name)
		}
		if f.Name == want {
			found = f
		}
	}
	if found == nil {
		return nil, fmt.Errorf("extract rclone: no %s in the archive", want)
	}
	r, err := found.Open()
	if err != nil {
		return nil, fmt.Errorf("extract rclone: %w", err)
	}
	defer r.Close()
	bin, err := readCapped(r)
	if err != nil {
		return nil, fmt.Errorf("extract rclone: %w", err)
	}
	return bin, nil
}

func readCapped(r io.Reader) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, maxDownload+1))
	if err == nil && len(b) > maxDownload {
		err = fmt.Errorf("larger than %d bytes", maxDownload)
	}
	return b, err
}

// starterConfig has everything but sets, drift roots and escrow recipients,
// which the wizard asks for; it does not validate until then.
func starterConfig(base string) *config.Config {
	c := config.Default()
	c.General.BaseDir = base
	c.Proxy.Image = proxyImage
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}, "main": {Remote: "offsite/restic-main"}}
	c.Notify = config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url", Payload: "exit-code"}
	return c
}

// nextSteps pins the scheduler's PATH (docker, btrfs) and keeps the tick output, which status only summarises.
// shortcut: logs/tick.log is not rotated (a tick with nothing due prints nothing); add rotation if it ever grows large.
func nextSteps(w io.Writer, base string) {
	bin, cfg := filepath.Join(base, "bin", "internxt-offsite"), filepath.Join(base, "etc", "config.toml")
	fmt.Fprintf(w, `
Next steps (as root):
1. Edit the config: %[1]s -c %[2]s config
2. Create the secrets with "umask 077" (files 0600, root):
   %[3]s/restic.pw     restic repo password, one line
   %[3]s/internxt.env  KEY='value' lines: INXT_USER (lower case), INXT_PASSWORD,
                       INXT_OTPTOKEN (base32 TOTP secret, may be empty), OFFSITE_FOLDER_UUID (optional)
   %[3]s/webdav.pw     WebDAV basic-auth password, one line, no ':'
   %[3]s/hc.url        "<check> <https ping URL>" lines, at least "daily"; checks: daily verify monthly tripwire seed
                       (only with notify.type = "healthchecks")
3. Check: %[1]s -c %[2]s doctor
   then run "init crit" and "init main" if doctor reports a repo as not initialised.
4. NAS Task Scheduler: user-defined script, user root, every 15 minutes:
   PATH=%[4]s %[1]s -c %[2]s tick >> %[5]s 2>&1
   (the same PATH as doctor: check "PATH=%[4]s command -v docker btrfs")
`, bin, cfg, filepath.Join(base, "secrets"), hooks.MinimalPath, filepath.Join(base, "logs", "tick.log"))
}
