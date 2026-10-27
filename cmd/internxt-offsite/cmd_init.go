package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/schedule"
)

// cmdInit creates one repo explicitly; run never does, so a wrong
// repos.remote fails loudly instead of seeding a second repo.
func cmdInit(c *config.Config, args []string) error {
	if len(args) != 1 {
		return usageError("usage: init <repo>")
	}
	if _, ok := c.Repos[args[0]]; !ok {
		return usageError("init: unknown repo %q", args[0])
	}
	lock, err := schedule.Acquire(c.General.BaseDir, "run")
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	p, err := newProxy(c)
	if err != nil {
		return err
	}
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return err
	}
	if err := startProxy(ctx, p); err != nil {
		return err
	}
	e, err := engine.New(c, args[0])
	if err != nil {
		return err
	}
	if err := e.Init(ctx); err != nil { // restic refuses an existing repo
		return err
	}
	fmt.Fprintf(os.Stdout, "OK    repo %s: initialised at %s\n", args[0], e.Repo)
	return nil
}
