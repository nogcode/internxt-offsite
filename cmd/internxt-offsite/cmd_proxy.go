package main

import "github.com/NGarate/internxt-offsite/internal/config"

func cmdProxy(_ *config.Config, args []string) error {
	if err := subcommand("proxy", args, "up", "down", "status"); err != nil {
		return err
	}
	return errNotImplemented
}
