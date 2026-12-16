package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"filippo.io/age"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/escrow"
)

const escrowUsage = "usage: recovery-kit create [-o, --output kit.tar.age] | recovery-kit test [-i, --identity file] [kit.tar.age]"

func cmdEscrow(c *config.Config, args []string) error {
	if len(args) > 0 && args[0] == "export" { // its name in 0.4.0
		args[0] = "create"
	}
	if len(args) == 0 || (args[0] != "create" && args[0] != "test") {
		return usageError(escrowUsage)
	}
	fs := flag.NewFlagSet("recovery-kit "+args[0], flag.ContinueOnError)
	var out, idFile string
	for _, f := range []string{"o", "output"} {
		fs.StringVar(&out, f, "", "kit output path (default <base_dir>/escrow/kit-<date>.tar.age)")
	}
	for _, f := range []string{"i", "identity"} {
		fs.StringVar(&idFile, f, "", "age identity file (default: age-plugin-yubikey --identity)")
	}
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(escrowUsage)
	}
	ctx, stop := signalContext()
	defer stop()
	if args[0] == "create" {
		if fs.NArg() != 0 || idFile != "" {
			return usageError(escrowUsage)
		}
		return escrowExport(ctx, c, out)
	}
	if fs.NArg() > 1 || out != "" {
		return usageError(escrowUsage)
	}
	return escrowTest(ctx, c, fs.Arg(0), idFile)
}

func escrowExport(ctx context.Context, c *config.Config, out string) error {
	if len(c.Escrow.Recipients) == 0 {
		return usageError("recovery-kit create: recovery_kit.public_keys is empty (add them with config)")
	}
	// the repo config and keys/* are read with rclone under the run lock, like every other remote access
	lock, err := acquire(c.General.BaseDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	path, sum, err := escrow.Export(ctx, c, out)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "OK    recovery kit %s (%d public keys)\nsha256 %s\n", path, len(c.Escrow.Recipients), sum)
	return nil
}

func escrowTest(ctx context.Context, c *config.Config, kit, idFile string) error {
	if kit == "" {
		var err error
		if kit, err = escrow.LatestKit(c.General.BaseDir); err != nil {
			return err
		}
	}
	f, err := os.Open(kit) //nolint:gosec // operator-chosen kit
	if err != nil {
		return fmt.Errorf("recovery-kit test: %w", err)
	}
	defer f.Close()
	var ids []age.Identity
	if idFile == "" {
		ids, err = escrow.YubikeyIdentities(ctx)
	} else {
		var idf *os.File
		if idf, err = os.Open(idFile); err == nil { //nolint:gosec // operator-chosen identity file
			ids, err = escrow.ParseIdentities(idf)
			_ = idf.Close()
		}
	}
	if err != nil {
		return fmt.Errorf("recovery-kit test: %w", err)
	}
	members, err := escrow.Test(f, ids...)
	if err != nil {
		return err
	}
	for _, m := range members {
		fmt.Fprintf(os.Stdout, "OK    %s (%d bytes)\n", m.Name, m.Size)
	}
	fmt.Fprintf(os.Stdout, "OK    recovery kit %s: %d members match the manifest\n", kit, len(members))
	return nil
}
