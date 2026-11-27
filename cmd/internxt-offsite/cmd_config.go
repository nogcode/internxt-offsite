package main

import (
	"os"

	"github.com/NGarate/internxt-offsite/internal/wizard"
)

func cmdConfig(path string, args []string) error {
	if len(args) > 0 {
		return usageError("usage: config")
	}
	return wizard.Run(os.Stdin, os.Stdout, path, wizard.Terminal)
}
