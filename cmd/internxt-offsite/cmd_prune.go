package main

import "github.com/NGarate/internxt-offsite/internal/config"

func cmdPrune(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: prune")
	}
	return retentionCommand(c, "prune", false, true, false)
}
