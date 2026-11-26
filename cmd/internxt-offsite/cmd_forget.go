package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/retention"
	"github.com/NGarate/internxt-offsite/internal/seed"
	"github.com/NGarate/internxt-offsite/internal/sets"
	"github.com/NGarate/internxt-offsite/internal/transport"
	"github.com/NGarate/internxt-offsite/internal/tripwire"
)

func cmdForget(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	force := fs.Bool("force", false, "at a terminal, confirm each set that would lose more than 25% of its kept snapshots")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: forget [--force]")
	}
	var tty io.ReadWriteCloser
	if *force {
		// root on the NAS: a key would stop nothing, a person at the terminal stops scripts and cron
		var err error
		if tty, err = terminal(); err != nil {
			return usageError("forget --force needs a terminal: %v", err)
		}
		defer tty.Close()
	}
	return retentionCommand(c, "forget", true, "", tty)
}

// terminal opens the controlling terminal; tests replace it.
var terminal = func() (io.ReadWriteCloser, error) { return os.OpenFile("/dev/tty", os.O_RDWR, 0) }

// confirmAt asks at tty, echoed, for the phrase "forget <set> <removed>"; anything else or EOF declines.
func confirmAt(ctx context.Context, tty io.ReadWriteCloser) func(config.Set, int, int) bool {
	// Ctrl-C at the prompt: the read fails and declines, so the run lock is let go
	context.AfterFunc(ctx, func() { _ = tty.Close() })
	r := bufio.NewReader(tty)
	return func(s config.Set, removed, kept int) bool {
		want := fmt.Sprintf("forget %s %d", s.Name, removed)
		fmt.Fprintf(tty, "set %s (repo %s): forget would remove %d snapshots and keep %d, more than %d%% lost.\nType %q to continue: ",
			s.Name, s.Repo, removed, kept, retention.MaxRemovePct, want)
		line, err := r.ReadString('\n')
		return err == nil && strings.TrimSpace(line) == want
	}
}

// retentionCommand runs forget or prune from its command; a tty confirms large forgets.
func retentionCommand(c *config.Config, name string, forget bool, repack string, tty io.ReadWriteCloser) error {
	return manualAction(c, name, func(ctx context.Context, e *env) int {
		var confirm func(config.Set, int, int) bool
		if tty != nil {
			confirm = confirmAt(ctx, tty)
		}
		return retentionAction(ctx, e, forget, repack, confirm, true)
	})
}

// maintenanceAction is the monthly maintenance: tripwire audit, forget per
// set, delete-only prune, then the drill. During the seed only the audit and the drill run.
func maintenanceAction(ctx context.Context, e *env) int {
	code := retentionAction(ctx, e, true, "0", nil, false)
	if code == exitcode.Transport || ctx.Err() != nil {
		return code
	}
	return max(code, drillAction(ctx, e))
}

// retentionAction audits the tripwire, then forgets every set and/or prunes
// every repo that has sets with --max-repack-size repack ("": no prune). A
// block skips all deletes with exit 13. Before seed-complete nothing is
// deleted: a failure when strict, else a skip. confirm is retention.Forget's.
func retentionAction(ctx context.Context, e *env, forget bool, repack string, confirm func(config.Set, int, int) bool, strict bool) int {
	k := &checks{w: e.w}
	base := e.c.General.BaseDir
	// the audit comes first: a forged snapshot's unverified packs must not hide it behind the seed check
	res, err := auditTripwire(ctx, e)
	if err == nil && res.Blocked {
		err = &exitcode.Error{Code: exitcode.Tripwire, Err: fmt.Errorf(
			"deletes blocked: %s; investigate, then touch %s/state/tripwire.ack", strings.Join(res.Reasons, "; "), base)}
	}
	if !k.report("tripwire", "no foreign snapshots, disappearances or repo files in the trash", err) {
		e.report.Error = err.Error()
		return k.worst
	}
	done, err := seedFinished(ctx, e.c)
	switch {
	case err != nil:
		k.report("seed", "", err)
		return k.worst
	case !done && !strict:
		k.note("SKIP", "forget, prune", "seed not complete: nothing is deleted during the seed")
		return k.worst
	case !done:
		k.report("seed", "", errors.New("not complete: nothing is deleted until every set is seed-complete and every pack read back"))
		return k.worst
	}
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { b, _ := tripwire.Blocked(base); return b }}
	ordered, _ := sets.Resolve(e.c) // all sets: no names to reject
	if forget {
		for _, s := range ordered {
			eng, err := engine.New(e.c, s.Repo)
			var r *retention.ForgetResult
			if err == nil {
				r, err = retention.Forget(ctx, eng, base, s, e.c.Retention.Default, g, confirm)
			}
			detail := ""
			if r != nil {
				detail = fmt.Sprintf("removed %d of %d snapshots", len(r.Removed), r.Total)
			}
			if !k.report("forget set "+s.Name, detail, err) && aborts(ctx, err) {
				return k.worst
			}
		}
	}
	if repack == "" {
		return k.worst
	}
	for _, repo := range repos(ordered) {
		eng, err := engine.New(e.c, repo)
		if err == nil {
			err = retention.Prune(ctx, eng, base, repo, repack, g)
		}
		if !k.report("prune repo "+repo, "pruned with --max-repack-size "+repack, err) {
			if aborts(ctx, err) {
				return k.worst
			}
			continue
		}
		// the unused-space review (plan §11 quarterly), cheap enough to print after every prune
		pct, high, err := retention.Unused(ctx, eng)
		switch {
		case err != nil:
			k.note("WARN", "unused space repo "+repo, firstLine(err))
		case high:
			k.note("WARN", "unused space repo "+repo, fmt.Sprintf("%.1f%%, above %d%%: run \"prune --max-repack-size 20G\" once by hand", pct, retention.HighUnusedPct))
		default:
			k.note("OK", "unused space repo "+repo, fmt.Sprintf("%.1f%%", pct))
		}
	}
	return k.worst
}

// auditTripwire runs tripwire.Audit with the live probes of every repo, prints
// its alerts and hits and records the block reasons in the report.
func auditTripwire(ctx context.Context, e *env) (tripwire.Result, error) {
	c := e.c
	res, err := tripwire.Audit(ctx, tripwire.Deps{
		Config:    c,
		Host:      backupHost,
		ExtraTags: []string{seed.TagPartial, seed.TagComplete, retention.KeepTag},
		Snapshots: func(ctx context.Context, repo string) ([]engine.Snapshot, error) {
			e, err := engine.New(c, repo)
			if err != nil {
				return nil, err
			}
			return e.Snapshots(ctx)
		},
		Packs: func(ctx context.Context, repo string) (int, error) {
			e, err := engine.New(c, repo)
			if err != nil {
				return 0, err
			}
			ids, err := e.List(ctx, "packs")
			return len(ids), err
		},
		Usage: e.remote.Usage,
		// rclone deletes for good, so there is no trash and no proxy delete mode to check (M5 drops both)
		Trash:       func(context.Context) (transport.Listing, error) { return transport.Listing{}, nil },
		CheckConfig: func() error { return nil },
	})
	e.report.Tripwire = res.Reasons
	for _, a := range res.Alerts {
		fmt.Fprintf(e.w, "WARN  tripwire: %s\n", a)
	}
	for _, h := range res.Hits {
		fmt.Fprintf(e.w, "ALERT tripwire: %s\n", h)
	}
	return res, err
}
