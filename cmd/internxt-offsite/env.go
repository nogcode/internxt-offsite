package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// env is what one action (run, verify, maintenance) gets from its command or from tick.
// The caller holds the lock; the action fills report and returns an exit code.
type env struct {
	c      *config.Config    // Bandwidth.Connections already reflects a scheduler retry
	remote *transport.Remote // preflight, watchdog and quota probes
	w      io.Writer         // operator output (OK/FAIL/SKIP lines)
	report *state.Report     // never nil; Action, Start, End and ExitCode are set by the caller
	n      notify.Notifier   // nil: no pings

	prog                  progress              // set by session; status shows it
	probeEvery, downAfter time.Duration         // watchdog; zero: defaults
	fatal                 bool                  // run: a set hit restic exit 1, tick retries it like a transport abort
	beforeSeeds           func(context.Context) // run calls it before the seed tranches; nil: nothing
}

// watchdogEnv overrides the watchdog as "<probe interval>,<threshold>"; the integration tests shorten it.
const watchdogEnv = "INTERNXT_OFFSITE_WATCHDOG"

// remoteTypeEnv overrides the [inxt] type CheckConf wants; the integration tests use an alias remote.
const remoteTypeEnv = "INTERNXT_OFFSITE_REMOTE_TYPE"

func newRemote(c *config.Config) *transport.Remote {
	r := transport.NewRemote(c)
	if t := os.Getenv(remoteTypeEnv); t != "" {
		r.Type = t
	}
	return r
}

// newEnv builds the env of a run or tick; nothing is probed yet.
func newEnv(c *config.Config, w io.Writer) (*env, error) {
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return nil, err
	}
	e := &env{c: c, remote: newRemote(c), w: w, report: &state.Report{}}
	var err error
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
		fmt.Fprintf(w, "WARN  alerts: %v; no alerts are sent this time\n", err)
		e.n = nil
	}
	return e, nil
}
