package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/notify"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

// env is what one action (run, verify, maintenance) gets from its command or from tick.
// The caller holds the lock; the action fills report and returns an exit code.
type env struct {
	c      *config.Config   // Bandwidth.Connections already reflects a scheduler retry
	proxy  *transport.Proxy // running and ready for verify and maintenance; run starts it itself (up)
	w      io.Writer        // operator output (OK/FAIL/SKIP lines)
	report *state.Report    // never nil; Action, Start, End and ExitCode are set by the caller
	n      notify.Notifier  // nil: no pings

	probeEvery, downAfter time.Duration // watchdog; zero: defaults
	proxyUp               bool
	fatal                 bool                  // run: a set hit restic exit 1, tick retries it like a transport abort
	beforeSeeds           func(context.Context) // run calls it between read-back and the seed tranches; nil: nothing
}

// watchdogEnv overrides the watchdog as "<probe interval>,<threshold>"; the integration tests shorten it.
const watchdogEnv = "INTERNXT_OFFSITE_WATCHDOG"

// newEnv builds the env of a run or tick; the proxy is not started yet.
func newEnv(c *config.Config, w io.Writer) (*env, error) {
	p, err := newProxy(c)
	if err != nil {
		return nil, err
	}
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return nil, err
	}
	e := &env{c: c, proxy: p, w: w, report: &state.Report{}}
	if v := os.Getenv(watchdogEnv); v != "" {
		a, b, _ := strings.Cut(v, ",")
		if e.probeEvery, err = time.ParseDuration(a); err == nil {
			e.downAfter, err = time.ParseDuration(b)
		}
		if err != nil || e.probeEvery <= 0 || e.downAfter <= 0 {
			return nil, usageError("%s must be <interval>,<threshold>, got %q", watchdogEnv, v)
		}
	}
	// a broken URL file must not cost the backup; the missing pings alert by themselves
	if e.n, err = notify.New(c.Notify, c.General.BaseDir); err != nil {
		fmt.Fprintf(w, "WARN  notify: %v; no pings this run\n", err)
		e.n = nil
	}
	return e, nil
}

// up starts the proxy once per env.
func (e *env) up(ctx context.Context) error {
	if e.proxyUp {
		return nil
	}
	if err := startProxy(ctx, e.proxy); err != nil {
		return err
	}
	e.proxyUp = true
	return nil
}

// stopProxy stops the proxy at the end of a run or tick (ADR-002 §6) unless
// keep. A proxy with AUTH_FAILED stays up: recreating it would log in again every tick.
func (e *env) stopProxy(ctx context.Context, keep bool) {
	if _, failed := e.proxy.AuthFailed(); keep || failed {
		return
	}
	if err := e.proxy.Down(context.WithoutCancel(ctx)); err != nil {
		fmt.Fprintf(e.w, "WARN  proxy down: %v\n", err)
	}
}
