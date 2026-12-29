// Command internxt-offsite backs up configured NAS paths to a cloud remote (Internxt) with restic.
package main

import (
	"cmp"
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

const usage = `usage: internxt-offsite [-c, --config config.toml] <command> [args]

commands:
  setup                  guided first install and repair: folder, Internxt sign-in, password,
                         folders to back up, alerts, schedule (the default in a terminal)
  install --base-dir <dir> [--arch amd64|arm64]
                         create the install folder, download restic and rclone and write a first
                         config (setup does this too)
  config                 create or edit the config, log in to Internxt (wizard)
  doctor [--fix]         check that everything is ready to back up; --fix first schedules run-due
                         every 15 minutes again, where a reboot does not lose it
  init <repo>            create a repo (once; start never creates one)
  run-due                run what the schedule says is due (for cron)
  start [set...]         back up now (all sets in order when none are named)
  verify                 check the backups in the remote: new uploads, repo structure and this
                         week's share of the older data
  forget [--ask]         delete the snapshots that retention no longer keeps (prune then frees their
                         space); a set losing over 25% of them (as the first time after the initial
                         backup) is left alone, unless --ask and you type a phrase at the terminal
  prune [--max-repack-size <size>]
                         free the space of deleted snapshots; by default deletes only the packs
                         that are fully unused
  restore-test           restore some random files of each set to a temporary folder and compare
                         them with the originals
  restore                browse the sets, their versions (snapshots) and folders, and restore a
                         file or folder into base_dir/restore after a confirmation (interactive)
  status                 what is running, last runs and their errors, quota, checks, and the disk copy
  disk [--dry-run]       copy the sets and cloud accounts of [disk] to the rotated disk plugged in
  eject                  unmount the disk once its copy ends, and power it off to pull it out
  rclone <args>          run rclone with the cloud accounts' config (secrets/rclone-cloud.conf)
  recovery-kit create [-o, --output file] | test [-i, --identity file] [kit]
                         create the encrypted recovery kit (what you need to restore without this
                         NAS), or test that your key opens it
  version                print the version of this binary

The names of 0.4.0 still work: run, tick, drill, escrow export and forget --force.
The config path defaults to $INTERNXT_OFFSITE_CONFIG, else ../etc/config.toml next to
the binary (bin/internxt-offsite under base_dir), never the working directory.
`

// commands run with a loaded, valid config; "config", "install", "setup" and "version" are
// dispatched apart because they must work without one.
var commands = map[string]func(c *config.Config, args []string) error{
	"doctor":       cmdDoctor,
	"init":         cmdInit,
	"run-due":      cmdTick,
	"start":        cmdRun,
	"verify":       cmdVerify,
	"forget":       cmdForget,
	"prune":        cmdPrune,
	"restore-test": cmdDrill,
	"restore":      cmdRestore,
	"status":       cmdStatus,
	"recovery-kit": cmdEscrow,
	"disk":         cmdDisk,
	"eject":        cmdEject,
	"rclone":       cmdRclone,
}

// configPart is the part of the config a command needs besides the shared keys:
// the remote part when not listed; run-due, status and doctor report each part themselves.
var configPart = map[string]string{"disk": "disk", "eject": "disk", "rclone": "none", "run-due": "both", "status": "both", "doctor": "both"}

// oldCommands are the names of 0.4.0 and older: crontabs and habits keep working.
var oldCommands = map[string]string{"tick": "run-due", "run": "start", "drill": "restore-test", "escrow": "recovery-kit"}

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
	var path string
	fs.StringVar(&path, "c", def, "config path")
	fs.StringVar(&path, "config", def, "config path")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return exitcode.OK
		}
		return exitcode.Usage
	}
	err := dispatch(path, fs.Args())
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
		return usageError("no config path: use --config or INTERNXT_OFFSITE_CONFIG")
	}
	if name == "config" {
		return cmdConfig(path, args)
	}
	name = cmp.Or(oldCommands[name], name)
	cmd, ok := commands[name]
	if !ok {
		return usageError("unknown command %q", name)
	}
	c, err := config.Load(path)
	if c != nil { // stop only on the errors of the parts the command needs
		err = c.SharedErr
		switch configPart[name] {
		case "":
			err = errors.Join(err, c.RemoteErr)
		case "disk":
			err = errors.Join(err, c.DiskErr)
		}
	}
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
