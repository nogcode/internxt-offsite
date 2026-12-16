package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
	"github.com/nogcode/internxt-offsite/internal/tripwire"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

// backupHost is restic's --host for every snapshot: parents are found by host and paths.
const backupHost = "nas"

// Watchdog defaults: restic and rclone alone keep retrying a dead network far longer than downAfter.
const (
	probeEvery = 30 * time.Second
	downAfter  = 5 * time.Minute
)

var errRemoteDown = errors.New("the remote did not answer")

const runUsage = "usage: start [set...]"

func cmdRun(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return usageError(runUsage)
	}
	selected, err := sets.ResolveRemote(c, fs.Args()...)
	if err != nil {
		return usageError("%s: %v", runUsage, err)
	}
	lock, err := acquire(c.General.BaseDir)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signalContext()
	defer stop()
	e, err := newEnv(c, os.Stdout)
	if err != nil {
		return err
	}
	// no daily ping: a manual run may cover only some sets
	code := e.session(ctx, schedule.Run, "", func(ctx context.Context, e *env) int { return runAction(ctx, e, selected) })
	return codeErr(label(schedule.Run), code)
}

func codeErr(action string, code int) error {
	if code == exitcode.OK {
		return nil
	}
	return &exitcode.Error{Code: code, Err: fmt.Errorf("%s: exit %d (%s); the FAIL lines say why", action, code, exitcode.Text(code))}
}

// runJob is one step of a run: an incremental at the committed tranche, or a set's seed extension.
type runJob struct {
	set  config.Set
	seed bool
	k, n int // committed tranche of an incremental
}

type runState struct {
	*env
	r      *sets.Runner
	store  seed.Store
	window time.Time // seed tranches are admitted until then (SIGINT backstop)
	closed bool      // no more tranches this run
	seeded bool      // every configured set seed-complete at the start of the backups
	worst  int
	fails  []string
}

// runAction is the daily run: preflight, unlock, tripwire audit, incrementals
// in set order (crit first), read-back and, once seeded, the structural check.
// While a set seeds uploading comes first: the read-back is a spot check, the
// seed tranches run until the window ends, and what is left of the window
// reads back everything.
func runAction(ctx context.Context, e *env, selected []config.Set) int {
	base := e.c.General.BaseDir
	x := &runState{env: e, r: &sets.Runner{BaseDir: base}, store: seed.Store{BaseDir: base}}
	defer func() { x.report.Error = strings.Join(x.fails, "\n") }()

	// before the remote: a remote failure must not hide the drift alert
	drift, err := sets.Drift(e.c)
	for _, d := range drift {
		x.fail(exitcode.Partial, "not backed up", fmt.Errorf("%s: add it to a set, or to unmonitored_paths if that is on purpose", d))
	}
	if err != nil {
		x.fail(exitcode.Partial, "monitored folders", err)
	}
	if err := e.remote.Ping(ctx); err != nil {
		x.fail(exitcode.Code(err), "connection", err)
		return x.worst // no set can run without the remote
	}
	// everything that talks to the remote runs under the watchdog, not only the backups
	if err := e.watch(ctx, func(ctx context.Context) error { return x.backups(ctx, selected) }); errors.Is(err, errRemoteDown) {
		x.fail(exitcode.Code(err), "connection", errors.New(firstLine(err))) // the set FAIL line above has the stderr tail
	}
	return x.worst
}

// backups is the part of the run after the preflight; it returns the error that aborted it.
func (x *runState) backups(ctx context.Context, selected []config.Set) error {
	e := x.env
	// a run killed during an exclusive op leaves a stale lock that blocks every later backup (exit 11)
	for _, repo := range repos(selected) {
		eng, err := engine.New(e.c, repo)
		if err == nil {
			err = eng.Unlock(ctx)
		}
		if err == nil {
			continue
		}
		x.fail(setCode(ctx, err), "repo "+repo+": could not remove old locks", err)
		if aborts(ctx, err) {
			x.skip(selected)
			return err
		}
	}
	x.tripwire(ctx)
	selected = x.quota(ctx, selected)

	var err error
	if x.window, err = schedule.WindowEnd(time.Now(), e.c); err != nil {
		x.fail(exitcode.Fail, "upload window", err)
		x.closed = true
	}
	// all sets, not only the selected: the one seed check must stay quiet while any set seeds
	x.seeded, _ = allSeeded(e.c) // an unreadable seed state counts as not seeded
	var incr, seeds []runJob
	for _, s := range selected {
		st, err := x.store.State(s.Name)
		if err != nil {
			x.fail(exitcode.Partial, "set "+s.Name, err)
			continue
		}
		if st.K > 0 {
			incr = append(incr, runJob{set: s, k: st.K, n: st.N})
		}
		if st.N == 0 || st.K < st.N {
			seeds = append(seeds, runJob{set: s, seed: true})
		}
	}
	if err := x.jobs(ctx, incr, seeds); err != nil {
		return err
	}
	if err := x.verify(ctx, selected, !x.seeded, true, false); err != nil {
		x.skip(rest(nil, seeds, ""))
		return err
	}
	if e.beforeSeeds != nil {
		e.beforeSeeds(ctx)
	}
	if err := x.jobs(ctx, seeds, nil); err != nil || x.seeded || x.window.IsZero() {
		return err
	}
	if time.Until(x.window) > 0 {
		// nothing left to upload in this window (seed done, quota gate, too little time): read back with the rest of it
		return x.verify(ctx, selected, false, false, false)
	}
	if ctx.Err() != nil {
		return nil // a signal: no listing
	}
	// the window ended while uploading and the count above predates the tranches: list again; past the window nothing is read
	return x.verify(ctx, selected, true, false, true) // spot, not all: a run past the next one's start has a window again
}

// jobs runs jobs in order; an aborting failure skips the remaining sets of jobs and later.
func (x *runState) jobs(ctx context.Context, jobs, later []runJob) error {
	for i, j := range jobs {
		err := x.job(ctx, j)
		if err == nil {
			continue
		}
		x.fail(setCode(ctx, err), "set "+j.set.Name, err)
		x.report.Sets = append(x.report.Sets, state.SetReport{Name: j.set.Name, Status: "fail", Error: firstLine(err)})
		x.fatal = x.fatal || errors.Is(err, engine.ErrFatal)
		if exitcode.Code(err) == exitcode.Locked {
			// stale locks only; tick retries in 30 min (schedule.Record)
			if eng, eerr := engine.New(x.c, j.set.Repo); eerr == nil {
				x.warn("unlock "+j.set.Repo, eng.Unlock(ctx))
			}
		}
		if aborts(ctx, err) {
			x.skip(rest(jobs[i+1:], later, j.set.Name))
			return err
		}
	}
	return nil
}

// rest is the sets of a and b once each, without the set named failed.
func rest(a, b []runJob, failed string) []config.Set {
	var out []config.Set
	for _, r := range append(slices.Clip(a), b...) {
		if r.set.Name != failed && !slices.ContainsFunc(out, func(s config.Set) bool { return s.Name == r.set.Name }) {
			out = append(out, r.set)
		}
	}
	return out
}

// Quota gate thresholds, % of the plan.
const (
	quotaNoTranches = 85
	quotaFirstRepo  = 95
)

// quota is the preflight quota gate: above 85 % no new tranches, above 95 %
// only the sets of the first set's repo (crit, which runs first). A failed
// probe alerts and the run goes on. It returns the sets to back up.
// shortcut: "crit" is the first selected set's repo; add a per-repo flag if crit ever stops sorting first.
func (x *runState) quota(ctx context.Context, selected []config.Set) []config.Set {
	u, err := x.remote.Usage(ctx)
	if err != nil {
		x.fail(exitcode.Fail, "quota", fmt.Errorf("could not read it: %w", err))
		return selected
	}
	x.report.Quota = &state.Quota{Used: u.Used, Limit: u.Limit}
	pct := percent(u.Used, u.Limit)
	if pct <= quotaNoTranches {
		return selected
	}
	x.closed = true
	x.fail(exitcode.Quota, "quota", fmt.Errorf("%d%% of the remote is used (limit %d%%): no new batches of the initial backup; free up space or upgrade the plan", pct, quotaNoTranches))
	if pct <= quotaFirstRepo || len(selected) == 0 {
		return selected
	}
	var keep []config.Set
	for _, s := range selected {
		if s.Repo == selected[0].Repo {
			keep = append(keep, s)
			continue
		}
		fmt.Fprintf(x.w, "SKIP  set %s: not backed up, over %d%% of the remote is used: only the sets of repo %s go on\n", s.Name, quotaFirstRepo, selected[0].Repo)
		x.report.Sets = append(x.report.Sets, state.SetReport{Name: s.Name, Status: "skip"})
	}
	return keep
}

func (x *runState) job(ctx context.Context, j runJob) error {
	eng, err := engine.New(x.c, j.set.Repo)
	if err != nil {
		return err
	}
	if !j.seed {
		return x.prepared(ctx, j.set, func(p *sets.Prepared) error {
			o := backupOpts(j.set, p)
			var sd *state.Seed
			if j.k < j.n { // tranches 1..k only, so later tranches still wait for their window
				ex, err := x.store.Excludes(j.set.Name, j.k, p.Paths)
				if err != nil {
					return err
				}
				o.ExcludeFiles = append(o.ExcludeFiles, ex)
				o.Tags = append(o.Tags, seed.Tag(j.k, j.n))
				sd = &state.Seed{K: j.k, N: j.n}
			}
			sum, err := x.backup(ctx, eng, j.set, o, nil, sd)
			if x.seeded && sum != nil && sum.SnapshotID != "" { // seeded: the seed check goes on as backup progress, never paused
				x.ping(ctx, notify.CheckSeed, exitcode.OK)
			}
			return err
		})
	}
	if x.closed || time.Until(x.window) <= 0 {
		fmt.Fprintf(x.w, "SKIP  set %s: no batches of the initial backup now: the upload window is over or the remote is almost full\n", j.set.Name)
		x.closed = true
		return nil
	}
	return x.prepared(ctx, j.set, func(p *sets.Prepared) error { return x.tranches(ctx, eng, j.set, p) })
}

// tranches plans the set on its first seed, then backs up tranche
// K+1, K+2, ... until the window ends; the tranche it cuts goes on in the next run.
func (x *runState) tranches(ctx context.Context, eng *engine.Engine, s config.Set, p *sets.Prepared) error {
	target := time.Duration(x.c.Seed.TrancheTarget)
	wctx, cancel := context.WithDeadline(ctx, x.window) // the SIGINT backstop at window end
	defer cancel()
	windowEnded := func(err error) bool {
		return ctx.Err() == nil && wctx.Err() != nil && exitcode.Code(err) != exitcode.Transport
	}
	rate, err := x.store.Rate(x.c.Bandwidth.Timetable, time.Now())
	if err != nil {
		return err
	}
	plan, err := x.store.Plan(ctx, s.Name, p.Paths, target, rate)
	if err != nil {
		return err
	}
	st, err := x.store.State(s.Name) // after Plan: a new plan restarts K
	if err != nil {
		return err
	}
	n := plan.N()
	for k := st.K + 1; k <= n; k++ {
		if rate, err = x.store.Rate(x.c.Bandwidth.Timetable, time.Now()); err != nil {
			return err
		}
		ex, err := x.store.Excludes(s.Name, k, p.Paths)
		if err != nil {
			return err
		}
		o := backupOpts(s, p)
		o.ExcludeFiles = append(o.ExcludeFiles, ex)
		o.Tags = append(o.Tags, seed.Tag(k, n))
		up := plan.Tranches[k-1].Bytes
		// used grows while the run uploads: the start-of-run gate alone can overshoot
		u, err := x.remote.Usage(ctx)
		if err != nil {
			x.fail(exitcode.Fail, "quota", fmt.Errorf("could not read it: %w", err))
		} else if percent(u.Used+up, u.Limit) > quotaNoTranches {
			// on disk counts excluded and already uploaded data too: a dry run says what really goes up
			x.step(fmt.Sprintf("set %s, sizing batch %d/%d", s.Name, k, n))
			up, err = x.store.Size(wctx, eng, s.Name, o)
			if err != nil && windowEnded(err) {
				fmt.Fprintf(x.w, "BATCH set %s: the upload window ended while measuring batch %d/%d; the next backup starts again\n", s.Name, k, n)
				x.closed = true
				return nil
			}
			if err != nil {
				return err
			}
		}
		if pct := percent(u.Used+up, u.Limit); pct > quotaNoTranches {
			fmt.Fprintf(x.w, "SKIP  set %s: batch %d/%d (about %s) waits: it would fill the remote to %d%% (limit %d%%, now %s of %s used); free up space or upgrade the plan\n",
				s.Name, k, n, size(up), pct, quotaNoTranches, size(u.Used), size(u.Limit))
			x.closed = true
			return nil
		}
		est, left := time.Duration(float64(up)/rate*float64(time.Second)), time.Until(x.window)
		if !seed.Admit(est, left) {
			fmt.Fprintf(x.w, "BATCH set %s: batch %d/%d waits for the next backup: only %s of the upload window left\n",
				s.Name, k, n, short(max(left, 0)))
			x.closed = true
			return nil
		}
		fmt.Fprintf(x.w, "BATCH set %s: batch %d/%d started, about %s in %s\n", s.Name, k, n, size(up), short(est))
		var last engine.Status
		start := time.Now()
		sum, err := x.backup(wctx, eng, s, o, func(st engine.Status) { last = st }, &state.Seed{K: k, N: n})
		if sum != nil && sum.SnapshotID != "" { // also on exit 3: the snapshot landed
			if cerr := x.store.Commit(s.Name, k); cerr != nil {
				return errors.Join(err, cerr)
			}
			x.warn("upload speed", x.store.Observe(sum, time.Since(start)))
			x.ping(ctx, notify.CheckSeed, exitcode.OK)
		}
		switch {
		case err == nil:
			continue
		case exitcode.Code(err) == exitcode.Partial:
			x.fail(exitcode.Partial, "set "+s.Name, err)
			continue
		case errors.Is(err, engine.ErrInterrupted) || exitcode.Code(err) == exitcode.Transport:
			lost, cerr := x.store.Cut(s.Name, last, rate)
			x.warn("paused batch", cerr)
			if windowEnded(err) {
				fmt.Fprintf(x.w, "BATCH set %s: batch %d/%d paused, the upload window ended; the next backup goes on (about %s go up again)\n", s.Name, k, n, size(lost))
				r := state.SetReport{Name: s.Name, Status: "cut", Seed: &state.Seed{K: k, N: n}, Seconds: time.Since(start).Seconds()}
				if after, err := x.remote.Usage(ctx); err == nil && u.Limit > 0 { // restic gives no summary; 0: unknown
					r.DataAdded = max(after.Used-u.Used, 0)
				}
				x.report.Sets = append(x.report.Sets, r)
				x.closed = true
				return nil
			}
		}
		return err
	}
	return nil
}

// prepared prepares s, runs fn on it and always finishes it (post hook, snapshot cleanup).
func (x *runState) prepared(ctx context.Context, s config.Set, fn func(*sets.Prepared) error) error {
	p, err := x.r.Prepare(ctx, s)
	if err != nil {
		return err
	}
	err = fn(p)
	if ferr := x.r.Finish(ctx, p, err); ferr != nil {
		err = errors.Join(err, ferr)
	}
	return err
}

func backupOpts(s config.Set, p *sets.Prepared) engine.BackupOpts {
	return engine.BackupOpts{
		Host:          backupHost,
		Tags:          []string{s.Name},
		Paths:         p.Paths,
		ExcludeFiles:  []string{p.ExcludeFile},
		ExcludeCaches: true,
	}
}

// backup runs one restic backup and records its snapshot for the tripwire.
func (x *runState) backup(ctx context.Context, eng *engine.Engine, s config.Set, o engine.BackupOpts, onStatus func(engine.Status), sd *state.Seed) (*engine.Summary, error) {
	tranche := ""
	if sd != nil {
		tranche = fmt.Sprintf(", batch %d/%d", sd.K, sd.N)
	}
	advance := x.step("set " + s.Name + tranche)
	start := time.Now()
	sum, err := eng.Backup(ctx, o, func(st engine.Status) {
		advance(st.BytesDone, st.TotalBytes)
		if onStatus != nil {
			onStatus(st)
		}
	})
	if err == nil && sum == nil {
		err = errors.New("restic backup printed no summary")
	}
	if sum != nil && sum.SnapshotID != "" {
		x.warn("deletion check record", tripwire.Record(x.c.General.BaseDir, s.Repo, s.Name, sum.SnapshotID))
	}
	if err != nil {
		return sum, err
	}
	fmt.Fprintf(x.w, "OK    set %s: snapshot %s, %d new and %d changed files, %s uploaded%s\n",
		s.Name, engine.ShortID(sum.SnapshotID), sum.FilesNew, sum.FilesChanged, size(sum.DataAddedPacked), tranche)
	x.report.Sets = append(x.report.Sets, state.SetReport{
		Name: s.Name, Status: "ok", Seed: sd,
		DataAdded: sum.DataAddedPacked, Files: sum.TotalFilesProcessed, Seconds: time.Since(start).Seconds(),
	})
	return sum, nil
}

// tripwire audits the repos and pings its own check; it never blocks backups.
func (x *runState) tripwire(ctx context.Context) {
	res, err := auditTripwire(ctx, x.env)
	code := exitcode.OK
	switch {
	case err != nil:
		x.note("WARN", "deletion check", err.Error())
		code = exitcode.Fail
	case res.Blocked:
		x.note("WARN", "deletion check", fmt.Sprintf("deletes BLOCKED (forget and prune), needs your review: %s; find out why, then run: touch %s/state/tripwire.ack",
			strings.Join(res.Reasons, "; "), x.c.General.BaseDir))
		code = exitcode.Tripwire
	case res.Incomplete != nil: // the WARN lines name the failed listing
		code = exitcode.Fail
	}
	x.ping(ctx, notify.CheckTripwire, code)
}

// verify reads back what reached the repos of selected (spot: only a spot
// check) and, with check, runs the structural check of each seeded repo.
// recount only renews the unverified count: the run's read-back figures stay,
// and a failed listing warns, as only the display depends on it.
func (x *runState) verify(ctx context.Context, selected []config.Set, spot, check, recount bool) error {
	now := time.Now()
	vr, read := &state.VerifyReport{}, 0
	if prev := x.report.Verify; recount && prev != nil {
		vr.ReadBack, vr.Mismatches = prev.ReadBack, prev.Mismatches
	}
	rs := repos(selected)
	for _, repo := range rs {
		r, err := verify.New(x.c, repo)
		var rb *verify.ReadBackResult
		var seeded bool
		if err == nil {
			rb, seeded, err = readBack(ctx, x.env, r, now, spot)
		}
		if rb != nil {
			addReadBack(vr, rb)
			if read++; read == len(rs) { // a partial count would pass for the whole: status keeps the last complete one
				x.report.Verify = vr
			}
		}
		if verify.Critical(err) {
			x.note("CRIT", "repo "+repo, fmt.Sprintf(damagedMsg, len(rb.Mismatches)))
		}
		if err != nil && rb == nil && recount {
			x.warn("repo "+repo+" read-back", err)
			return nil // the report keeps the count from before the uploads
		}
		if err != nil {
			x.fail(exitcode.Code(err), "repo "+repo+" read-back", err)
			if aborts(ctx, err) {
				return err
			}
			continue
		}
		x.note("OK", "repo "+repo+" read-back", fmt.Sprintf(readBackMsg, rb.Packs, size(rb.Bytes), rb.Meta, rb.Unverified)+readBackNote(rb, spot))
		if !seeded || !check {
			continue // the structural check starts once the seed is complete
		}
		x.step("repo " + repo + " check")
		if err := r.Check(ctx); err != nil {
			x.fail(exitcode.Code(err), "repo "+repo+" check", err)
			if aborts(ctx, err) {
				return err
			}
			continue
		}
		x.note("OK", "repo "+repo+" check", "no structural errors")
	}
	return nil
}

func (x *runState) note(level, name, detail string) {
	fmt.Fprintf(x.w, "%-5s %s: %s\n", level, name, detail)
}

// fail prints a FAIL line and keeps the worst code (worse).
func (x *runState) fail(code int, name string, err error) {
	fmt.Fprintf(x.w, "FAIL  %s: %v\n", name, err)
	x.worst = worse(x.worst, code)
	x.fails = append(x.fails, name+": "+firstLine(err))
}

// worse is the higher code, except that a transport abort (10) beats locked
// (11) and quota (12): tick plans its retry and stops the tick on 10 alone.
func worse(a, b int) int {
	if hi := max(a, b); min(a, b) == exitcode.Transport && hi <= exitcode.Quota {
		return exitcode.Transport
	}
	return max(a, b)
}

// size prints bytes for people.
func size(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", transport.GiB(n))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%d bytes", n)
}

// short prints a duration to the minute, or to the second below one.
func short(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	return strings.TrimSuffix(d.Round(time.Minute).String(), "0s")
}

func (x *runState) skip(rest []config.Set) {
	for _, s := range rest {
		fmt.Fprintf(x.w, "SKIP  set %s: not backed up, the backup stopped at the failure above\n", s.Name)
		x.report.Sets = append(x.report.Sets, state.SetReport{Name: s.Name, Status: "skip"})
	}
}

// setCode is a failed set's exit code: 3 (partial) unless it ends the run or tick retries it.
func setCode(ctx context.Context, err error) int {
	if c := exitcode.Code(err); c != exitcode.Fail || aborts(ctx, err) {
		return c
	}
	return exitcode.Partial
}

func repos(selected []config.Set) []string {
	var out []string
	for _, s := range selected {
		if !slices.Contains(out, s.Repo) {
			out = append(out, s.Repo)
		}
	}
	return out
}

func firstLine(err error) string {
	l, _, _ := strings.Cut(err.Error(), "\n")
	return l
}

// watch runs fn and cancels it (restic gets SIGINT, rclone is killed) once every Ping has
// failed for downAfter: restic and rclone alone keep retrying far longer. The last failed
// Ping decides the code: Auth (14) for a login rclone rejects, else Transport (10).
func (e *env) watch(ctx context.Context, fn func(context.Context) error) error {
	every, after := cmp.Or(e.probeEvery, probeEvery), cmp.Or(e.downAfter, downAfter)
	wctx, cancel := context.WithCancelCause(ctx)
	var wg sync.WaitGroup
	wg.Go(func() {
		t := time.NewTicker(every)
		defer t.Stop()
		var since time.Time // start of the first failed probe of the current outage
		for {
			select {
			case <-wctx.Done():
				return
			case <-t.C:
			}
			start := time.Now()
			err := e.remote.Ping(wctx) // bounded by Remote.Timeout, killed when wctx ends
			switch {
			case err == nil:
				since = time.Time{}
				continue
			case since.IsZero():
				since = start // a slow probe counts from its start
			}
			if time.Since(since) >= after {
				code := exitcode.Transport
				if exitcode.Code(err) == exitcode.Auth {
					code = exitcode.Auth
				}
				// the cause carries code and Ping: a nested watch (the seed's Sunday verify) inherits both
				cancel(&exitcode.Error{Code: code, Err: fmt.Errorf("%w for %s (%s)", errRemoteDown, after, firstLine(err))})
				return
			}
		}
	})
	err := fn(wctx)
	cause := context.Cause(wctx)
	cancel(nil)
	wg.Wait()
	if err != nil && errors.Is(cause, errRemoteDown) {
		return &exitcode.Error{Code: exitcode.Code(cause), Err: fmt.Errorf("%w, stopped restic: %w", cause, err)}
	}
	return err
}

// aborts reports whether a failure ends the run: a dead network or
// login fails every later set too, and a signal means stop.
func aborts(ctx context.Context, err error) bool {
	c := exitcode.Code(err)
	return ctx.Err() != nil || errors.Is(err, engine.ErrInterrupted) || c == exitcode.Transport || c == exitcode.Auth
}
