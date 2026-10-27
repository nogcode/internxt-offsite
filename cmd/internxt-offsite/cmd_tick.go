package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/notify"
	"github.com/NGarate/internxt-offsite/internal/schedule"
	"github.com/NGarate/internxt-offsite/internal/sets"
)

// tickAction is a scheduled action's Healthchecks check and body.
type tickAction struct {
	check string
	fn    func(context.Context, *env) int
}

// tickActions is keyed by schedule action name; tests swap the bodies.
var tickActions = map[string]tickAction{
	schedule.Run: {notify.CheckDaily, func(ctx context.Context, e *env) int {
		all, _ := sets.Resolve(e.c) // no names to reject
		return runAction(ctx, e, all)
	}},
	schedule.Verify:      {notify.CheckVerify, withProxy(verifyAction)},
	schedule.Maintenance: {notify.CheckMonthly, withProxy(maintenanceAction)},
}

func cmdTick(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("tick", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	keep := fs.Bool("keep-proxy", false, "leave the proxy running afterwards")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: tick [--keep-proxy]")
	}
	// the run lock is shared with run and the manual actions: no overlap, and a busy lock just waits for the next tick
	lock, err := schedule.Acquire(c.General.BaseDir)
	if exitcode.Code(err) == exitcode.Locked {
		fmt.Fprintln(os.Stdout, "SKIP  tick: another run holds the lock")
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return tick(ctx, c, os.Stdout, time.Now(), *keep)
}

// tick runs every due action one after the other and records each outcome
// right away, so a crash mid-action leaves it due for the next tick.
func tick(ctx context.Context, c *config.Config, w io.Writer, now time.Time, keep bool) error {
	base := c.General.BaseDir
	seeding := false
	for _, repo := range slices.Sorted(maps.Keys(c.Repos)) {
		done, err := setsSeeded(c, repo)
		if err != nil {
			return err
		}
		seeding = seeding || !done
	}
	st, err := schedule.Load(base)
	if err != nil {
		return err
	}
	due, err := schedule.Due(now, c, st, seeding)
	if err != nil || len(due) == 0 {
		return err
	}
	e, err := newEnv(c, w)
	if err != nil {
		return err
	}
	defer e.stopProxy(ctx, keep)
	t0 := time.Now()
	clock := func() time.Time { return now.Add(time.Since(t0)) } // now is injectable for tests
	worst := exitcode.OK
	done := map[string]bool{}
	var saveErr error
	// do runs a as its own session and records it; notBefore is the earliest start recorded
	do := func(ctx context.Context, a schedule.Action, notBefore time.Time) int {
		done[a.Name] = true
		prev, prevFatal := e.c, e.fatal // the seed's Sunday verify runs nested in the run
		defer func() { e.c, e.fatal = prev, prevFatal }()
		e.fatal = false
		cc := *c
		cc.Bandwidth.Connections = a.Connections
		e.c = &cc
		act := tickActions[a.Name]
		fmt.Fprintf(w, "TICK  %s: start (%d connections, retry %v)\n", a.Name, a.Connections, a.Retry)
		start := clock()
		code := e.session(ctx, a.Name, act.check, act.fn)
		if start.Before(notBefore) {
			start = notBefore
		}
		schedule.Record(st, a, start, clock(), code, e.fatal)
		saveErr = errors.Join(saveErr, schedule.Save(base, st))
		worst = max(worst, code)
		return code
	}
	for _, a := range due {
		if done[a.Name] {
			continue
		}
		e.beforeSeeds = nil
		if a.Name == schedule.Run && seeding {
			e.beforeSeeds = func(ctx context.Context) { sundayVerify(ctx, c, st, clock(), do) }
		}
		code := do(ctx, a, time.Time{})
		if saveErr != nil {
			return saveErr
		}
		if code == exitcode.Transport || code == exitcode.Auth || ctx.Err() != nil {
			break // the rest stays due; a dead proxy or account fails it too
		}
	}
	return codeErr("tick", worst)
}

// sundayVerify runs, inside the seed run before its tranches, the verify that
// falls due before the seed window ends (ADR-002 §6 step 5): after the run it
// would hold the lock across the next run's slot. It is recorded as started at
// the window end, so the slot it covered is not due again.
func sundayVerify(ctx context.Context, c *config.Config, st schedule.State, now time.Time, do func(context.Context, schedule.Action, time.Time) int) {
	end, err := schedule.WindowEnd(now, c)
	if err != nil || !end.After(now) {
		return
	}
	due, err := schedule.Due(end, c, st, true)
	if err != nil {
		return
	}
	if i := slices.IndexFunc(due, func(a schedule.Action) bool { return a.Name == schedule.Verify }); i >= 0 {
		do(ctx, due[i], end)
	}
}

// withProxy starts the proxy before an action that expects it running and watches it meanwhile.
func withProxy(fn func(context.Context, *env) int) func(context.Context, *env) int {
	return func(ctx context.Context, e *env) int {
		if err := e.up(ctx); err != nil {
			fmt.Fprintf(e.w, "FAIL  proxy: %v\n", err)
			e.report.Error = "proxy: " + firstLine(err)
			return exitcode.Code(err)
		}
		code := exitcode.OK
		err := e.watch(ctx, func(ctx context.Context) error { code = fn(ctx, e); return codeErr("", code) })
		if errors.Is(err, errProxyDown) {
			fmt.Fprintf(e.w, "FAIL  watchdog: %s\n", firstLine(err))
			return exitcode.Transport
		}
		return code
	}
}
