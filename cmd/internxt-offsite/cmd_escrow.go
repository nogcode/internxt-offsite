package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"filippo.io/age"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/escrow"
	"github.com/NGarate/internxt-offsite/internal/schedule"
)

const escrowUsage = "usage: escrow export [-o kit.tar.age] | escrow test [-i identity-file] [kit.tar.age]"

func cmdEscrow(c *config.Config, args []string) error {
	if len(args) == 0 || (args[0] != "export" && args[0] != "test") {
		return usageError(escrowUsage)
	}
	fs := flag.NewFlagSet("escrow "+args[0], flag.ContinueOnError)
	out := fs.String("o", "", "kit output path (default <base_dir>/escrow/kit-<date>.tar.age)")
	idFile := fs.String("i", "", "age identity file (default: age-plugin-yubikey --identity)")
	if err := fs.Parse(args[1:]); err != nil {
		return usageError(escrowUsage)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if args[0] == "export" {
		if fs.NArg() != 0 || *idFile != "" {
			return usageError(escrowUsage)
		}
		return escrowExport(ctx, c, *out)
	}
	if fs.NArg() > 1 || *out != "" {
		return usageError(escrowUsage)
	}
	return escrowTest(ctx, c, fs.Arg(0), *idFile)
}

func escrowExport(ctx context.Context, c *config.Config, out string) error {
	if len(c.Escrow.Recipients) == 0 {
		return usageError("escrow export: escrow.recipients is empty (add them with config)")
	}
	// the remote config and keys/* are read through the proxy; the run lock keeps a tick from stopping it mid-fetch
	lock, err := schedule.Acquire(c.General.BaseDir, "run")
	if err != nil {
		return err
	}
	defer lock.Close()
	e, err := newEnv(c, os.Stdout)
	if err != nil {
		return err
	}
	defer e.stopProxy(ctx, false)
	if err := e.up(ctx); err != nil {
		return err
	}
	path, sum, err := escrow.Export(ctx, c, out, escrow.TerminalPrompt)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stdout, "OK    escrow kit %s (%d recipients)\nsha256 %s\n", path, len(c.Escrow.Recipients), sum)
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
		return fmt.Errorf("escrow test: %w", err)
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
		return fmt.Errorf("escrow test: %w", err)
	}
	members, err := escrow.Test(f, ids...)
	if err != nil {
		return err
	}
	for _, m := range members {
		fmt.Fprintf(os.Stdout, "OK    %s (%d bytes)\n", m.Name, m.Size)
	}
	fmt.Fprintf(os.Stdout, "OK    escrow kit %s: %d members match the manifest\n", kit, len(members))
	return nil
}
