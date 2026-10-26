package main

import "github.com/NGarate/internxt-offsite/internal/config"

func cmdEscrow(_ *config.Config, args []string) error {
	if err := subcommand("escrow", args, "export", "test"); err != nil {
		return err
	}
	return errNotImplemented
}
