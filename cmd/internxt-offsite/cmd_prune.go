package main

import (
	"flag"
	"io"
	"regexp"

	"github.com/NGarate/internxt-offsite/internal/config"
)

// repackRE is a restic size: bytes, or a number with a k/m/g/t suffix.
var repackRE = regexp.MustCompile(`^[0-9]+[kKmMgGtT]?$`)

const pruneUsage = "usage: prune [--max-repack-size <size>]"

func cmdPrune(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	// "0" deletes only unused packs; a bound is the quarterly review's manual repack
	repack := fs.String("max-repack-size", "0", "repack at most this much, e.g. 20G")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || !repackRE.MatchString(*repack) {
		return usageError(pruneUsage)
	}
	return retentionCommand(c, "prune", false, *repack, false)
}
