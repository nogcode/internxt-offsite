package main

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/state"
	"golang.org/x/term"
)

// tickAction is a scheduled action's Healthchecks check and body.
type tickAction struct {
	check string
	fn    func(context.Context, *env) int
}

// tickActions is keyed by schedule action name; tests swap the bodies.
var tickActions = map[string]tickAction{
	schedule.Run: {notify.CheckDaily, func(ctx context.Context, e *env) int {
		all, _ := sets.ResolveRemote(e.c) // no names to reject
		return runAction(ctx, e, all)
	}},
	schedule.Verify:      {notify.CheckVerify, withRemote(verifyAction)},
	schedule.Maintenance: {notify.CheckMonthly, withRemote(maintenanceAction)},
}

func cmdTick(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("run-due", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: run-due")
	}
	ctx, stop := signalContext()
	defer stop()
	return runDue(ctx, c, &stamped{w: os.Stdout})
}

// runDue runs the remote half, then the disk half, whatever the remote half
// did: each copy has its own lock and config errors. The remote's error wins.
func runDue(ctx context.Context, c *config.Config, w io.Writer) error {
	err := tickRemote(ctx, c, w)
	if ctx.Err() != nil {
		return err
	}
	return cmp.Or(err, tickDisk(ctx, c, w, time.Now()))
}

func tickRemote(ctx context.Context, c *config.Config, w io.Writer) error {
	if c.RemoteErr != nil {
		return &exitcode.Error{Code: exitcode.Usage, Err: c.RemoteErr}
	}
	// the run lock is shared with run and the manual actions: no overlap, and a busy lock just waits for the next tick
	lock, err := acquire(c.General.BaseDir)
	if exitcode.Code(err) == exitcode.Locked {
		if term.IsTerminal(int(os.Stdout.Fd())) { //nolint:gosec // fd fits int
			fmt.Fprintln(w, "SKIP  run-due:", err) // in tick.log, a line every 15 min of a long run
		}
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	return tick(ctx, c, w, time.Now())
}

// stamped starts every line with the local time: tick.log gathers weeks of them.
type stamped struct {
	w   io.Writer
	mid bool // the last write ended inside a line
}

func (s *stamped) Write(p []byte) (int, error) {
	var b bytes.Buffer
	for l := range bytes.Lines(p) {
		if !s.mid {
			b.WriteString(time.Now().Format(time.DateTime) + " ")
		}
		b.Write(l)
		s.mid = !bytes.HasSuffix(l, []byte("\n"))
	}
	if _, err := s.w.Write(b.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}

// tick runs every due action one after the other and records each outcome
// right away, so a crash mid-action leaves it due for the next tick.
func tick(ctx context.Context, c *config.Config, w io.Writer, now time.Time) error {
	base := c.General.BaseDir
	seeded, err := allSeeded(c)
	if err != nil {
		return err
	}
	seeding := !seeded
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
	t0 := time.Now()
	clock := func() time.Time { return now.Add(time.Since(t0)) } // now is injectable for tests
	worst := exitcode.OK
	done := map[string]bool{}
	var saveErr error
	// do runs a as its own session and records it; notBefore is the earliest start recorded
	do := func(ctx context.Context, a schedule.Action, notBefore time.Time) int {
		done[a.Name] = true
		prev, prevFatal := e.c, e.fatal // the seed's verify runs nested in the run
		defer func() { e.c, e.fatal = prev, prevFatal }()
		e.fatal = false
		cc := *c
		cc.Bandwidth.Connections = a.Connections
		e.c = &cc
		act := tickActions[a.Name]
		why := "scheduled"
		if a.Retry {
			why = "another try after the last failure"
		}
		fmt.Fprintf(w, "START %s: %s, %d connections\n", label(a.Name), why, a.Connections)
		start := clock()
		schedule.Begin(st, a, start, c.Schedule.MaxRetries)
		if saveErr = errors.Join(saveErr, schedule.Save(base, st)); saveErr != nil {
			return exitcode.Fail // unrecorded, it would start again and again
		}
		code := e.session(ctx, a.Name, act.check, act.fn)
		if start.Before(notBefore) {
			start = notBefore
		}
		worst = max(worst, code)
		if ctx.Err() != nil && code != exitcode.OK {
			return code // stopped, as by a reboot: the next run-due does it, as Begin left it
		}
		schedule.Record(st, a, start, clock(), code, e.fatal, c.Schedule.MaxRetries)
		saveErr = errors.Join(saveErr, schedule.Save(base, st))
		return code
	}
	for _, a := range due {
		if done[a.Name] {
			continue
		}
		e.beforeSeeds = nil
		if a.Name == schedule.Run {
			syncAlerts(ctx, c, w, true) // before its start ping: a new seed's long run needs the longer grace
			if seeding {
				e.beforeSeeds = func(ctx context.Context) { seedVerify(ctx, c, st, clock(), do) }
			}
		}
		code := do(ctx, a, time.Time{})
		if saveErr != nil {
			return saveErr
		}
		if code == exitcode.Transport || code == exitcode.Auth || ctx.Err() != nil {
			break // the rest stays due; a dead network or login fails it too
		}
	}
	return codeErr("run-due", worst)
}

// tests swap these
var (
	syncChecks = notify.Sync
	seedDone   = seedFinished
	seeded     = allSeeded
)

// syncAlerts fits the Healthchecks checks to the config when setup left the
// API key: it creates the missing ones, the disk copy's too, and sets the
// periods of the schedule. The daily grace follows the seed: 6 h once it is
// uploaded and read back, 30 h again when a set has a seed to upload (folders
// added; a new set has no plan yet). It asks Healthchecks only when something
// changed; a failure warns and is tried again before the next copy.
// The disk half passes remote false: it keeps the daily grace on record (the
// longer one with no record) and does not ask the remote, which may be slow or down.
func syncAlerts(ctx context.Context, c *config.Config, w io.Writer, remote bool) {
	base := c.General.BaseDir
	if c.Notify.Type != "healthchecks" {
		return
	}
	key, err := os.ReadFile(filepath.Join(base, notify.KeyFile)) //nolint:gosec // fixed name under base_dir
	if err != nil {
		return // no key: the checks are the operator's (guide §6.1)
	}
	var have map[string]notify.Times
	if err := state.Read(filepath.Join(base, notify.Synced), &have); err != nil {
		fmt.Fprintf(w, "WARN  alerts: %v; the checks are set again\n", err)
	}
	grace := cmp.Or(have[notify.CheckDaily].Grace, notify.SeedGrace)
	if remote && c.RemoteErr == nil { // errors in these are the run's and verify's to report
		if grace == notify.DailyGrace {
			// a seed plan, not packs a run left to read back: those come and go daily
			if done, err := seeded(c); err == nil && !done {
				grace = notify.SeedGrace
			}
		} else if done, err := seedDone(ctx, c); err == nil && done {
			grace = notify.DailyGrace
		}
	}
	want := notify.Wanted(c, grace)
	if maps.Equal(have, want) {
		return
	}
	if err := syncChecks(ctx, string(key), c, want); err != nil {
		fmt.Fprintf(w, "WARN  alerts: %v; tried again before the next copy\n", err)
		return
	}
	fmt.Fprintf(w, "OK    alerts: %d Healthchecks checks fit the config; the daily alert waits %.0fh\n", len(want), grace.Hours())
}

// seedVerify runs, inside the seed run before its tranches, the verify that
// falls due before the seed window ends: after the run it
// would hold the lock across the next run's slot. It is recorded as started at
// the window end, so the slot it covered is not due again.
func seedVerify(ctx context.Context, c *config.Config, st schedule.State, now time.Time, do func(context.Context, schedule.Action, time.Time) int) {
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

// withRemote runs the preflight before an action that talks to the remote and watches the remote meanwhile.
func withRemote(fn func(context.Context, *env) int) func(context.Context, *env) int {
	return func(ctx context.Context, e *env) int {
		if err := e.remote.Ping(ctx); err != nil {
			fmt.Fprintf(e.w, "FAIL  connection: %v\n", err)
			e.report.Error = "connection: " + firstLine(err)
			return exitcode.Code(err)
		}
		code := exitcode.OK
		err := e.watch(ctx, func(ctx context.Context) error { code = fn(ctx, e); return codeErr("", code) })
		if errors.Is(err, errRemoteDown) {
			fmt.Fprintf(e.w, "FAIL  connection: %s\n", firstLine(err))
			e.report.Error = strings.TrimSpace("connection: " + firstLine(err) + "\n" + e.report.Error) // status shows only the report
			return exitcode.Code(err)
		}
		return code
	}
}
