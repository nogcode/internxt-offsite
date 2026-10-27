package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/hooks"
	"github.com/NGarate/internxt-offsite/internal/snapshot"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

// pinned host binaries under <base_dir>/bin (plan §1)
var wantVersions = map[string]string{"restic": "0.19.1", "rclone": "1.75.2"}

func cmdDoctor(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: doctor")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return doctor(ctx, c, os.Stdout)
}

// checks prints one OK/WARN/FAIL/SKIP line per check and keeps the worst exit code.
type checks struct {
	w     io.Writer
	worst int
}

func (k *checks) report(name, detail string, err error) bool {
	if err != nil {
		// one line: restic errors carry a stderr tail after the first line
		fmt.Fprintf(k.w, "FAIL  %s: %s\n", name, firstLine(err))
		k.worst = worse(k.worst, exitcode.Code(err))
		return false
	}
	fmt.Fprintf(k.w, "OK    %s: %s\n", name, detail)
	return true
}

func (k *checks) note(level, name, detail string) {
	fmt.Fprintf(k.w, "%-5s %s: %s\n", level, name, detail)
}

func doctor(ctx context.Context, c *config.Config, w io.Writer) error {
	k := &checks{w: w}
	base := c.General.BaseDir
	k.report("config", fmt.Sprintf("valid, %d sets, %d repos", len(c.Sets), len(c.Repos)), nil)
	for _, name := range slices.Sorted(maps.Keys(wantVersions)) {
		v, err := binVersion(ctx, filepath.Join(base, "bin", name), wantVersions[name])
		k.report(name, v, err)
	}
	warn, err := checkSecrets(filepath.Join(base, "secrets"), requiredSecrets(c), os.Geteuid())
	k.report("secrets", "dir 0700, files 0600", err)
	if warn != "" {
		k.note("WARN", "secrets", warn)
	}
	k.report("base_dir", "tool files and their dirs writable by root only", checkTree(base))

	proxyOK := false
	p, err := newProxy(c)
	if err == nil {
		msg, failed := p.AuthFailed()
		running := false
		var serr error
		if failed {
			var st transport.Status
			st, serr = p.Status(ctx)
			running = st.Running()
		}
		if serr != nil {
			// docker itself is down (reboot, NAS update): the stale marker says nothing about the account
			k.report("proxy", "", serr)
			k.note("WARN", "auth", msg)
		} else if failed && !running {
			// no start from doctor: that would spend a login on known-bad credentials
			k.report("auth", "", &exitcode.Error{Code: exitcode.Auth, Err: fmt.Errorf("%s (fix secrets/internxt.env or the account, then run proxy up)", msg)})
			k.note("SKIP", "proxy", "AUTH_FAILED")
		} else {
			if failed { // the entrypoint also writes it after a network outage: WaitReady decides
				k.note("WARN", "auth", msg)
			} else {
				k.report("auth", "no AUTH_FAILED marker", nil)
			}
			err := ensureDirs(base)
			if err == nil {
				err = p.WriteRcloneConf(ctx)
			}
			if err == nil {
				err = p.Up(ctx)
			}
			if err == nil {
				err = p.WaitReady(ctx, proxyReadyTimeout)
			}
			var st transport.Status
			if err == nil {
				st, err = p.Status(ctx)
			}
			if k.report("proxy", describe(st)+", WebDAV ready at "+p.URL, err) {
				proxyOK = k.report("proxy config", fmt.Sprintf("host 0.0.0.0, trash_mode %v", c.Proxy.TrashMode), p.CheckConfig())
			}
			if proxyOK {
				accountChecks(ctx, k, p)
			}
		}
	} else {
		k.report("proxy", "", err)
	}

	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		if !proxyOK {
			k.note("SKIP", "repo "+name, "proxy not ready")
			continue
		}
		e, err := engine.New(c, name)
		var snaps []engine.Snapshot
		if err == nil {
			snaps, err = e.Snapshots(ctx)
		}
		if errors.Is(err, engine.ErrNoRepo) {
			err = &exitcode.Error{Code: exitcode.Fail, Err: fmt.Errorf("not initialised: run internxt-offsite init %s", name)}
		}
		k.report("repo "+name, fmt.Sprintf("%d snapshots", len(snaps)), err)
	}

	for _, s := range c.Sets {
		if s.Snapshot != "btrfs" {
			continue
		}
		var b snapshot.Btrfs
		_, err := b.Plan(ctx, s.Name, s.Paths)
		k.report("btrfs set "+s.Name, "paths on btrfs, no nested subvolumes", err)
	}

	return codeErr("doctor", k.worst)
}

// rootFiles are what tick runs as root or hands to docker; set hooks are checked when they run.
var rootFiles = []string{"bin/internxt-offsite", "bin/restic", "bin/rclone", "etc/config.toml", "etc/compose.yaml", "proxy/entrypoint.sh"}

// checkTree wants each present root file, and every dir up to base, owned by
// root (or euid) and not writable by group or others: a writable one is root code execution.
// shortcut: missing files pass here (binVersion and the proxy report them); the dirs above base are not checked.
func checkTree(base string) error {
	var errs []error
	for _, f := range rootFiles {
		p := filepath.Join(base, f)
		if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // fixed names under base_dir
			continue
		}
		errs = append(errs, hooks.Trusted(base, p, os.Geteuid()))
	}
	return errors.Join(errs...)
}

// accountChecks runs the CLI probes through the proxy's stored session: a Drive
// listing (entitlement: a failure past a ready proxy is auth or a revoked plan)
// and the quota.
func accountChecks(ctx context.Context, k *checks, p *transport.Proxy) {
	_, err := p.List(ctx, "")
	if err != nil && exitcode.Code(err) != exitcode.Transport {
		err = &exitcode.Error{Code: exitcode.Auth, Err: err}
	}
	k.report("entitlement", "the CLI session lists the Drive root", err)
	u, err := p.ConfigUsage(ctx)
	k.report("quota", fmt.Sprintf("%.1f GiB used of %.1f GiB (%d%%)", float64(u.Used)/(1<<30), float64(u.Limit)/(1<<30), percent(u.Used, u.Limit)), err)
}

func percent(used, limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return used * 100 / limit
}

// binVersion checks bin is an executable file whose "version" output names want.
func binVersion(ctx context.Context, bin, want string) (string, error) {
	fi, err := os.Stat(bin) //nolint:gosec // path built from base_dir
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", bin)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output() //nolint:gosec // fixed binary under base_dir
	if err != nil {
		return "", fmt.Errorf("%s version: %w", bin, err)
	}
	got := parseVersion(string(out))
	if got != want {
		return "", fmt.Errorf("%s is version %q, want %s", bin, got, want)
	}
	return got, nil
}

// parseVersion reads "restic 0.19.1 compiled ..." or "rclone v1.75.2".
func parseVersion(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	return strings.TrimPrefix(f[1], "v")
}

func requiredSecrets(c *config.Config) []string {
	req := []string{"internxt.env", "restic.pw", "webdav.pw"}
	if c.Notify.Type == "healthchecks" {
		req = append(req, strings.TrimPrefix(filepath.Clean(c.Notify.URLFile), "secrets/"))
	}
	return req
}

// checkSecrets wants dir 0700 and every entry a regular file no looser than
// 0600, all owned by root. Not running as root (dev) turns ownership into a warning.
func checkSecrets(dir string, required []string, euid int) (warn string, err error) {
	fi, err := os.Lstat(dir) //nolint:gosec // path built from base_dir
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return "", fmt.Errorf("%s must be a directory with mode 0700, is %v", dir, fi.Mode())
	}
	var errs []string
	owners := map[string]uint32{dir: owner(fi)}
	for _, r := range required {
		if _, err := os.Lstat(filepath.Join(dir, r)); errors.Is(err, fs.ErrNotExist) { //nolint:gosec // names from config, under base_dir
			errs = append(errs, "missing "+r)
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			errs = append(errs, err.Error())
			continue
		}
		if !fi.Mode().IsRegular() || fi.Mode().Perm()&^0o600 != 0 {
			errs = append(errs, fmt.Sprintf("%s must be a regular file with mode 0600, is %v", e.Name(), fi.Mode()))
		}
		owners[e.Name()] = owner(fi)
	}
	for _, name := range slices.Sorted(maps.Keys(owners)) {
		if uid := owners[name]; uid != 0 {
			if euid != 0 {
				warn = fmt.Sprintf("not running as root: ownership not enforced (%s is uid %d); production needs root", filepath.Base(name), uid)
				break
			}
			errs = append(errs, fmt.Sprintf("%s is owned by uid %d, want root", filepath.Base(name), uid))
		}
	}
	if len(errs) > 0 {
		return warn, errors.New(strings.Join(errs, "; "))
	}
	return warn, nil
}

func owner(fi fs.FileInfo) uint32 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return st.Uid
	}
	return 0
}

// ensureDirs creates the restic cache and TMPDIR (engine.New points there).
func ensureDirs(base string) error {
	for _, d := range []string{"cache", "tmp"} {
		if err := os.MkdirAll(filepath.Join(base, d), 0o700); err != nil { //nolint:gosec // fixed names under base_dir
			return fmt.Errorf("%s dir: %w", d, err)
		}
	}
	return nil
}
