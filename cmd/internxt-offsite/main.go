// Command internxt-offsite backs up configured NAS paths to Internxt with restic.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"syscall"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"golang.org/x/term"
)

const usage = `usage: internxt-offsite [-c config.toml] <command> [args]

commands:
  setup                  guided first install and repair: folder, Internxt sign-in, password,
                         folders to back up, alerts, schedule (the default in a terminal)
  install --base-dir <dir> [--arch amd64|arm64]
                         lay out base_dir, fetch pinned restic/rclone, write a starter config
  config                 create or edit the config, log in to Internxt (wizard)
  doctor                 preflight checks; reports repos that are not initialised
  init <repo>            create a repo (once; run never creates one)
  tick                   run whatever is due per schedule
  run [set...]           back up now (all sets in order when none are named)
  verify                 read back unverified packs and a rotation subset
  forget [--force]       apply retention (tripwire-gated); a set losing over 25% (as the first
                         after the seed does) needs --force and a phrase typed at the terminal
  prune [--max-repack-size <size>]
                         prune (tripwire-gated); default 0: delete unused packs only
  drill                  restore a sample to scratch and compare
  restore                browse the sets, their versions (snapshots) and folders, and restore a
                         file or folder into base_dir/restore after a confirmation (interactive)
  status                 last runs and their errors, seed progress, quota, verify coverage
  escrow export [-o file] | test [-i identity] [kit]
                         build the encrypted kit or test decrypting it
  version                print the version of this binary

The config path defaults to $INTERNXT_OFFSITE_CONFIG, else ../etc/config.toml next to
the binary (bin/internxt-offsite under base_dir), never the working directory.
`

// commands run with a loaded, valid config; "config", "install", "setup" and "version" are
// dispatched apart because they must work without one.
var commands = map[string]func(c *config.Config, args []string) error{
	"doctor":  cmdDoctor,
	"init":    cmdInit,
	"tick":    cmdTick,
	"run":     cmdRun,
	"verify":  cmdVerify,
	"forget":  cmdForget,
	"prune":   cmdPrune,
	"drill":   cmdDrill,
	"restore": cmdRestore,
	"status":  cmdStatus,
	"escrow":  cmdEscrow,
}

func main() {
	// A dead output pipe (run | tee, and the terminal died) must not kill the tool
	// before its cleanup and report: with SIGPIPE caught, writes fail with EPIPE.
	// Caught, not ignored: an ignored signal would be inherited by the hooks.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("internxt-offsite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	def := os.Getenv("INTERNXT_OFFSITE_CONFIG")
	if def == "" {
		def = defaultConfig()
	}
	path := fs.String("c", def, "config path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitcode.OK
		}
		return exitcode.Usage
	}
	err := dispatch(*path, fs.Args())
	if err != nil {
		fmt.Fprintln(stderr, "internxt-offsite:", err)
	}
	return exitcode.Code(err)
}

func dispatch(path string, args []string) error {
	if len(args) == 0 {
		if !term.IsTerminal(int(os.Stdin.Fd())) { //nolint:gosec // fd fits int
			return usageError("missing command")
		}
		args = []string{"setup"}
	}
	name, args := args[0], args[1:]
	switch name {
	case "install":
		return cmdInstall(args)
	case "setup":
		return cmdSetup(args)
	case "version":
		if len(args) > 0 {
			return usageError("usage: version")
		}
		bi, ok := debug.ReadBuildInfo()
		if !ok {
			return errors.New("version: the binary has no build info")
		}
		fmt.Fprintln(os.Stdout, "internxt-offsite", bi.Main.Version) // go stamps the git tag
		return nil
	}
	if path == "" {
		return usageError("no config path: use -c or INTERNXT_OFFSITE_CONFIG")
	}
	if name == "config" {
		return cmdConfig(path, args)
	}
	cmd, ok := commands[name]
	if !ok {
		return usageError("unknown command %q", name)
	}
	c, err := config.Load(path)
	if err != nil {
		return &exitcode.Error{Code: exitcode.Usage, Err: err}
	}
	// before any command runs restic or rclone: a tree others can write is root code execution.
	// doctor reports it as one of its checks.
	if name != "doctor" {
		if err := checkTree(c.General.BaseDir); err != nil {
			return fmt.Errorf("base_dir: %w", err)
		}
	}
	return cmd(c, args)
}

// defaultConfig is <base_dir>/etc/config.toml for the real binary at
// <base_dir>/bin/internxt-offsite, or "" when the binary cannot be located.
func defaultConfig() string {
	exe, err := os.Executable()
	if err == nil {
		exe, err = filepath.EvalSymlinks(exe)
	}
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "..", "etc", "config.toml")
}

func usageError(format string, args ...any) error {
	return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf(format+" (see -h)", args...)}
}

// signalContext is cancelled by SIGINT, SIGTERM and a hangup (closed terminal, lost ssh),
// so deferred cleanup runs; a SIGHUP ignored at start (nohup) stays ignored, which Notify would undo.
func signalContext() (context.Context, context.CancelFunc) {
	sigs := []os.Signal{os.Interrupt, syscall.SIGTERM}
	if !signal.Ignored(syscall.SIGHUP) {
		sigs = append(sigs, syscall.SIGHUP)
	}
	return signal.NotifyContext(context.Background(), sigs...)
}
