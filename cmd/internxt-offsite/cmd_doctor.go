package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/disk"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/hooks"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/snapshot"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// pinned host binaries under <base_dir>/bin
var wantVersions = map[string]string{"restic": "0.20.0", "rclone": "1.76.1"}

func cmdDoctor(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fix := fs.Bool("fix", false, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: doctor [--fix]")
	}
	ctx, stop := signalContext()
	defer stop()
	if *fix {
		if err := checkTree(c.General.BaseDir); err != nil { // cron would run it as root
			return fmt.Errorf("base_dir: %w", err)
		}
		if err := addTask(ctx, c.General.BaseDir); err != nil {
			return err
		}
	}
	return doctor(ctx, c, os.Stdout)
}

// checks prints one OK/WARN/FAIL/SKIP line per check and keeps the worst exit code.
type checks struct {
	w     io.Writer
	rep   *state.Report // of the action whose checks these are; nil: doctor
	worst int
}

func (k *checks) report(name, detail string, err error) bool {
	if err != nil {
		msg := firstLine(err) // restic errors carry a stderr tail after it
		if k.rep != nil {     // status shows the first line, the log has it all: restic names the damaged files there
			k.rep.Error = strings.TrimPrefix(k.rep.Error+"\n"+name+": "+msg, "\n")
			msg = err.Error()
		}
		fmt.Fprintf(k.w, "FAIL  %s: %s\n", name, msg)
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
	if c.RemoteErr != nil {
		configFail(k, "config", c.RemoteErr)
	} else {
		k.report("config", fmt.Sprintf("valid, %d sets, %d repos", len(c.Sets), len(c.Repos)), nil)
	}
	// binVersion and the remote and repo checks execute bin/: nothing runs from an untrusted tree
	treeOK := k.report("base_dir", "tool files and their dirs writable by root only", checkTree(base))
	for _, name := range slices.Sorted(maps.Keys(wantVersions)) {
		if !treeOK {
			k.note("SKIP", name, "base_dir failed")
			continue
		}
		v, err := binVersion(ctx, filepath.Join(base, "bin", name), wantVersions[name])
		k.report(name, v, err)
	}
	warn, err := checkSecrets(filepath.Join(base, "secrets"), requiredSecrets(c), os.Geteuid())
	k.report("secrets", "dir 0700, files 0600", err)
	if warn != "" {
		k.note("WARN", "secrets", warn)
	}
	doctorTask(ctx, k, base)
	if c.RemoteErr == nil {
		doctorRemote(ctx, k, c, treeOK)
	}

	for _, s := range c.Sets {
		if s.Snapshot != "btrfs" {
			continue
		}
		var b snapshot.Btrfs
		_, err := b.Plan(ctx, s.Name, s.Paths)
		k.report("btrfs set "+s.Name, "paths on btrfs, no nested subvolumes or mounts below", err)
	}
	doctorDisk(ctx, k, c, treeOK)
	return codeErr("doctor", k.worst)
}

// configFail prints one FAIL line per config error; the part it belongs to is not checked further.
func configFail(k *checks, name string, err error) {
	for l := range strings.SplitSeq(err.Error(), "\n") {
		k.report(name, "", &exitcode.Error{Code: exitcode.Usage, Err: errors.New(l)})
	}
}

// doctorRemote checks what only the remote copy uses.
func doctorRemote(ctx context.Context, k *checks, c *config.Config, treeOK bool) {
	base := c.General.BaseDir
	notifyChecks(k, c)
	if len(c.Escrow.Recipients) == 0 {
		k.note("WARN", "recovery kit", "no public keys, so no recovery kit: without restic.pw stored elsewhere, losing this NAS loses the backup (guide section 11)")
	}

	loginOK := false
	if treeOK {
		loginOK = remoteChecks(ctx, k, newRemote(c))
	} else {
		k.note("SKIP", "login", "base_dir failed")
	}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		if !loginOK {
			k.note("SKIP", "repo "+name, "login failed")
			continue
		}
		e, err := engine.New(c, name)
		if err == nil {
			err = ensureDirs(base) // restic's cache and TMPDIR
		}
		var snaps []engine.Snapshot
		if err == nil {
			snaps, err = e.Snapshots(ctx)
		}
		if errors.Is(err, engine.ErrNoRepo) {
			err = &exitcode.Error{Code: exitcode.Fail, Err: fmt.Errorf("not created in the remote yet: run internxt-offsite init %s", name)}
		}
		k.report("repo "+name, fmt.Sprintf("%d snapshots", len(snaps)), err)
	}
}

// diskTools are what the disk copy runs from PATH.
var diskTools = []string{"rsync", "btrfs", "lsblk", "findmnt", "nice", "ionice"}

// doctorDisk checks the disk copy's config, tools, disk, cloud accounts and
// excludes; nothing without [disk]. It mounts nothing.
func doctorDisk(ctx context.Context, k *checks, c *config.Config, treeOK bool) {
	if c.DiskErr != nil {
		configFail(k, "disk config", c.DiskErr)
		return
	}
	d := c.Disk
	if d == nil {
		return
	}
	base := c.General.BaseDir
	k.report("disk config", fmt.Sprintf("valid, %d sets, %d cloud accounts", len(d.Sets), len(d.CloudAccounts)), nil)
	if c.Notify.Type == "healthchecks" { // a copy only warns in tick.log, and a check never pinged never alerts
		if n, err := notify.NewDisk(c.Notify, d.URLFile, base); n == nil && err == nil {
			k.note("WARN", "disk alerts", "none yet: with the API key of setup and a disk.schedule, run-due creates them before its next copy")
		} else {
			k.report("disk alerts", "ping URLs file valid", err)
		}
	}
	var missing []error
	for _, t := range diskTools {
		if _, err := exec.LookPath(t); err != nil {
			missing = append(missing, err)
		}
	}
	k.report("disk tools", strings.Join(diskTools, ", ")+" found", errors.Join(missing...))

	fctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	dev, err := disk.Find(fctx, d.Label)
	cancel()
	if errors.Is(err, disk.ErrNone) {
		k.note("WARN", "disk", firstLine(err)+": the copy waits until one is plugged in")
	} else {
		k.report("disk", dev.Path+", filesystem "+d.Name(dev.UUID), err)
	}

	for _, acct := range d.CloudAccounts {
		if !treeOK {
			k.note("SKIP", "cloud account "+acct, "base_dir failed")
			continue
		}
		lctx, cancel := context.WithTimeout(ctx, time.Minute)
		k.report("cloud account "+acct, "lists files", disk.Listed(lctx, filepath.Join(base, "bin", "rclone"), cloudConf(base), acct))
		cancel()
	}

	ds, _ := sets.Resolve(c, d.Sets...) // validated: every name exists
	for _, s := range ds {
		if s.ExcludeFile == "" {
			continue
		}
		var err error
		for i := range s.Paths {
			if _, err = sets.RsyncExcludes(base, s, i); err != nil {
				break
			}
		}
		k.report("disk set "+s.Name, "exclude_file fits rsync", err)
	}
}

// rootFiles are what tick runs or reads as root; set hooks are checked when they run.
var rootFiles = []string{"bin/internxt-offsite", "bin/restic", "bin/rclone", "etc/config.toml"}

// checkTree wants each present root file, and every dir up to base, owned by
// root (or euid) and not writable by group or others: a writable one is root code execution.
// shortcut: missing files pass here (binVersion and the remote checks report them); the dirs above base are not checked.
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

// remoteChecks reports the rclone conf, the login (a listing of inxt:) and,
// once logged in, the quota. It returns whether the login works.
func remoteChecks(ctx context.Context, k *checks, r *transport.Remote) bool {
	if !k.report("rclone conf", "mode 0600, [inxt] type = "+r.Type, r.CheckConf()) {
		k.note("SKIP", "login", "rclone conf failed")
		k.note("SKIP", "quota", "rclone conf failed")
		return false
	}
	if !k.report("login", "Internxt answers", r.Ping(ctx)) {
		return false
	}
	u, err := r.Usage(ctx)
	k.report("quota", fmt.Sprintf("%s used of %s (%d%%)", transport.Size(u.Used), transport.Size(u.Limit), percent(u.Used, u.Limit)), err)
	return true
}

// notifyChecks parses the healthchecks ping_urls_file as run does, so a bad one fails
// here instead of silencing every ping from the first run.
func notifyChecks(k *checks, c *config.Config) {
	if c.Notify.Type != "healthchecks" {
		return
	}
	n, err := notify.New(c.Notify, c.General.BaseDir)
	if !k.report("alerts", "Healthchecks ping_urls_file valid", err) {
		return
	}
	for _, check := range n.(*notify.Healthchecks).Missing() {
		k.note("WARN", "alerts", "no ping URL for "+check+": Healthchecks cannot alert about it")
	}
}

func percent(used, limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	return used * 100 / limit
}

// binVersion checks bin is an executable file whose "version" output names want.
func binVersion(ctx context.Context, bin, want string) (string, error) {
	line, err := engine.Version(ctx, bin)
	if err != nil {
		return "", err
	}
	got := parseVersion(line)
	if got != want {
		return "", fmt.Errorf("%s is version %q, want %s", bin, got, want)
	}
	return got, nil
}

// parseVersion reads "restic 0.20.0 compiled ..." or "rclone v1.76.1".
func parseVersion(out string) string {
	line, _, _ := strings.Cut(out, "\n")
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	return strings.TrimPrefix(f[1], "v")
}

func requiredSecrets(c *config.Config) []string {
	req := []string{"restic.pw"}
	if c.Notify.Type == "healthchecks" && c.RemoteErr == nil {
		req = append(req, strings.TrimPrefix(filepath.Clean(c.Notify.URLFile), "secrets/"))
	}
	if c.Disk != nil && c.DiskErr == nil && len(c.Disk.CloudAccounts) > 0 {
		req = append(req, "rclone-cloud.conf")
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
				warn = fmt.Sprintf("not running as root: ownership not enforced (%s is uid %d); on the NAS, run it as root", filepath.Base(name), uid)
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
