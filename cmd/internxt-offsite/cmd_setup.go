package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/hooks"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/snapshot"
	"github.com/nogcode/internxt-offsite/internal/wizard"
)

func cmdSetup(args []string) error {
	if len(args) > 0 {
		return usageError("usage: setup")
	}
	if os.Geteuid() != 0 {
		fmt.Fprintf(os.Stdout, "WARN  setup: not running as root; on the NAS run it as root (sudo %s setup)\n", os.Args[0])
	}
	// no signalContext: Ctrl-C must end the prompts, and every step is safe to repeat
	return wizard.Setup(context.Background(), os.Stdin, os.Stdout, installedBase(), setupDeps)
}

var setupDeps = wizard.Deps{
	Install: func(base string) error { return install(context.Background(), base, runtime.GOARCH, io.Discard) },
	Launch:  wizard.Rclone,
	Remote:  newRemote,
	Btrfs: func(ctx context.Context, set string, paths []string) error {
		var b snapshot.Btrfs
		_, err := b.Plan(ctx, set, paths)
		return err
	},
	Apps:   func(ctx context.Context) ([]wizard.App, error) { return composeApps(ctx, hooks.MinimalPath) },
	Alerts: notify.CreateChecks,
	Finish: finishSetup,
}

// composeApps lists the running docker compose projects with the docker found
// on path, the PATH the hooks get; none when it has no docker.
func composeApps(ctx context.Context, path string) ([]wizard.App, error) {
	var docker string
	for _, d := range filepath.SplitList(path) {
		if fi, err := os.Stat(filepath.Join(d, "docker")); err == nil && fi.Mode().IsRegular() && fi.Mode()&0o111 != 0 {
			docker = filepath.Join(d, "docker")
			break
		}
	}
	if docker == "" {
		return nil, nil
	}
	cmd := exec.CommandContext(ctx, docker, "compose", "ls", "--format", "json") //nolint:gosec // docker from the hooks' fixed PATH
	cmd.Env = append(os.Environ(), "PATH="+path)
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return nil, fmt.Errorf("docker compose ls: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("docker compose ls: %w", err)
	}
	var ps []struct{ Name, ConfigFiles string }
	if err := json.Unmarshal(out, &ps); err != nil {
		return nil, fmt.Errorf("docker compose ls: %w", err)
	}
	apps := make([]wizard.App, 0, len(ps))
	for _, p := range ps {
		apps = append(apps, wizard.App{Name: p.Name, Files: strings.Split(p.ConfigFiles, ",")})
	}
	return apps, nil
}

// installedBase is base_dir when this binary is <base_dir>/bin/internxt-offsite
// with etc/config.toml beside it, else "".
func installedBase() string {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil || filepath.Base(exe) != "internxt-offsite" || filepath.Base(filepath.Dir(exe)) != "bin" {
		return ""
	}
	base := filepath.Dir(filepath.Dir(exe))
	if _, err := os.Stat(filepath.Join(base, "etc", "config.toml")); err != nil {
		return ""
	}
	return base
}

// finishSetup creates the repos that are missing, runs doctor (showing only
// what is not OK), schedules tick in root's crontab and, if asked, starts a run.
func finishSetup(ctx context.Context, c *config.Config, w io.Writer, start bool) error {
	base := c.General.BaseDir
	lock, err := schedule.Acquire(base)
	busy := exitcode.Code(err) == exitcode.Locked
	switch {
	case busy:
		fmt.Fprintln(w, "  · A backup is running now; setup leaves it alone")
	case err != nil:
		return err
	default:
		err = createRepos(ctx, c, w)
		if cerr := lock.Close(); err == nil {
			err = cerr // released before the first run takes it
		}
		if err != nil {
			return err
		}
	}
	var out bytes.Buffer
	if err := doctor(ctx, c, &out); err != nil {
		for l := range strings.Lines(out.String()) {
			if !strings.HasPrefix(l, "OK") {
				fmt.Fprint(w, "  "+l)
			}
		}
		return fmt.Errorf("a check failed (lines above): fix it and run setup again: %w", err)
	}
	fmt.Fprintln(w, "  ✓ Everything checked")
	line := "*/15 * * * * " + tickCommand(base)
	if err := addCron(ctx, filepath.Join(base, "bin", "internxt-offsite"), line); err != nil {
		fmt.Fprintf(w, "  ! The schedule was not added (%v).\n    Add this line to the NAS task scheduler, as root, every 15 minutes:\n    %s\n", err, line)
	} else {
		fmt.Fprintln(w, "  ✓ Scheduled: the NAS checks every 15 minutes what is due")
	}
	if start && !busy {
		if err := startRun(base); err != nil {
			return err
		}
		fmt.Fprintln(w, "  ✓ First backup started in the background: you can close this window")
	}
	return nil
}

// createRepos initialises each repo that does not exist yet; init stays the explicit way for one repo.
func createRepos(ctx context.Context, c *config.Config, w io.Writer) error {
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		e, err := engine.New(c, name)
		if err != nil {
			return err
		}
		if _, err = e.Snapshots(ctx); !errors.Is(err, engine.ErrNoRepo) {
			if err != nil {
				return fmt.Errorf("repo %s: %w", name, err)
			}
			continue
		}
		if err := e.Init(ctx); err != nil {
			return fmt.Errorf("repo %s: %w", name, err)
		}
		fmt.Fprintf(w, "  ✓ Backup space %q created in Internxt\n", name)
	}
	return nil
}

// tickCommand is what the scheduler runs: tick with a fixed PATH (btrfs, and docker for hooks), output kept in logs/tick.log.
// shortcut: logs/tick.log is not rotated (a tick with nothing due prints nothing); add rotation if it ever grows large.
func tickCommand(base string) string {
	return fmt.Sprintf("PATH=%s %s -c %s tick >> %s 2>&1", hooks.MinimalPath,
		filepath.Join(base, "bin", "internxt-offsite"), filepath.Join(base, "etc", "config.toml"), filepath.Join(base, "logs", "tick.log"))
}

// addCron puts line in the crontab in place of any earlier tick line of bin, keeping every other line.
func addCron(ctx context.Context, bin, line string) error {
	cur, err := exec.CommandContext(ctx, "crontab", "-l").Output()
	var ee *exec.ExitError
	if errors.As(err, &ee) && (bytes.Contains(ee.Stderr, []byte("no crontab")) || bytes.Contains(ee.Stderr, []byte("can't open"))) {
		cur, err = nil, nil // no crontab yet (cron, busybox)
	}
	if err != nil {
		return fmt.Errorf("crontab -l: %w", err) // never rewrite a crontab that could not be read
	}
	var b strings.Builder
	for l := range strings.Lines(string(cur)) {
		if strings.Contains(l, bin+" ") && strings.Contains(l, " tick") {
			continue
		}
		b.WriteString(l)
		if !strings.HasSuffix(l, "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString(line + "\n")
	if b.String() == string(cur) {
		return nil
	}
	cmd := exec.CommandContext(ctx, "crontab", "-")
	cmd.Stdin = strings.NewReader(b.String())
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("crontab: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// startRun starts the installed binary's run in its own session, detached from
// this terminal, with tick's PATH; its output goes to logs/first-run.txt.
func startRun(base string) error {
	f, err := os.OpenFile(filepath.Join(base, "logs", "first-run.txt"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600) //nolint:gosec // fixed name under base_dir
	if err != nil {
		return err
	}
	defer f.Close()
	cmd := exec.Command(filepath.Join(base, "bin", "internxt-offsite"), "-c", filepath.Join(base, "etc", "config.toml"), "run") //nolint:gosec // the installed binary
	cmd.Stdout, cmd.Stderr = f, f
	cmd.Env = append(os.Environ(), "PATH="+hooks.MinimalPath) // the last PATH wins
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the first backup: %w", err)
	}
	return cmd.Process.Release()
}
