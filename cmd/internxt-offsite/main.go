// Command internxt-offsite backs up configured NAS paths to Internxt with restic.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

const usage = `usage: internxt-offsite [-c config.toml] <command> [args]

commands:
  config                 create or edit the config (wizard)
  doctor                 preflight checks; reports repos that are not initialised
  init <repo>            create a repo (once; run never creates one)
  tick                   run whatever is due per schedule
  run [set...]           back up now (all sets in order when none are named)
  verify                 read back unverified packs and a rotation subset
  forget                 apply retention (tripwire-gated)
  prune                  delete-only prune (tripwire-gated)
  drill                  restore a sample to scratch and compare
  status                 last runs, seed progress, quota, verify coverage
  escrow export|test     build the encrypted kit or test decrypting it
  proxy up|down|status   proxy lifecycle

The config path defaults to $INTERNXT_OFFSITE_CONFIG, else etc/config.toml.
`

// commands run with a loaded, valid config; "config" is dispatched apart
// because the wizard must work without one.
var commands = map[string]func(c *config.Config, args []string) error{
	"doctor": cmdDoctor,
	"init":   cmdInit,
	"tick":   cmdTick,
	"run":    cmdRun,
	"verify": cmdVerify,
	"forget": cmdForget,
	"prune":  cmdPrune,
	"drill":  cmdDrill,
	"status": cmdStatus,
	"escrow": cmdEscrow,
	"proxy":  cmdProxy,
}

var errNotImplemented = errors.New("not implemented")

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

func run(args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("internxt-offsite", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() { fmt.Fprint(stderr, usage) }
	def := os.Getenv("INTERNXT_OFFSITE_CONFIG")
	if def == "" {
		def = "etc/config.toml"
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
		return usageError("missing command")
	}
	name, args := args[0], args[1:]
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
	return cmd(c, args)
}

func usageError(format string, args ...any) error {
	return &exitcode.Error{Code: exitcode.Usage, Err: fmt.Errorf(format+" (see -h)", args...)}
}

// subcommand checks that args is exactly one of names.
func subcommand(cmd string, args []string, names ...string) error {
	if len(args) != 1 || !slices.Contains(names, args[0]) {
		return usageError("usage: %s %s", cmd, strings.Join(names, "|"))
	}
	return nil
}
