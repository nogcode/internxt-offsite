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
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/retention"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/tripwire"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

func cmdForget(c *config.Config, args []string) error {
	fs := flag.NewFlagSet("forget", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var ask bool
	const askUsage = "at a terminal, ask about each set that would lose more than 25% of its kept snapshots"
	fs.BoolVar(&ask, "ask", false, askUsage)
	fs.BoolVar(&ask, "force", false, askUsage) // its name in 0.4.0: it always asked
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return usageError("usage: forget [--ask]")
	}
	var tty io.ReadWriteCloser
	if ask {
		// root on the NAS: a key would stop nothing, a person at the terminal stops scripts and cron
		var err error
		if tty, err = terminal(); err != nil {
			return usageError("forget --ask needs a terminal: %v", err)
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
		fmt.Fprintf(tty, "set %s (repo %s): %d snapshots would be deleted for good and %d kept: over the %d%% limit.\nType %q to delete them, or just Enter to skip this set: ",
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
// block skips all deletes with exit 13, an incomplete audit with the exit
// code of the failed listing.
// Before seed-complete nothing is deleted: a failure when strict, else a
// skip. A repo whose last structural check or read-data subset is not green
// always fails: unlike the seed, that needs the operator. After a repacking prune the packs it wrote are read back; a
// read-back that fails ends the action.
// confirm is retention.Forget's.
func retentionAction(ctx context.Context, e *env, forget bool, repack string, confirm func(config.Set, int, int) bool, strict bool) int {
	k := &checks{w: e.w}
	base := e.c.General.BaseDir
	// the audit comes first: a forged snapshot's unverified packs must not hide it behind the seed check
	res, err := auditTripwire(ctx, e)
	switch {
	case err != nil:
	case res.Blocked:
		err = &exitcode.Error{Code: exitcode.Tripwire, Err: fmt.Errorf(
			"deletes BLOCKED, needs your review: %s; find out why, then run: touch %s/state/tripwire.ack", strings.Join(res.Reasons, "; "), base)}
	case res.Incomplete != nil: // its class decides the exit code: tick retries a transport failure
		err = &exitcode.Error{Code: exitcode.Code(res.Incomplete), Err: errors.New("not finished: the snapshots or packs could not be listed; nothing is deleted until every recorded snapshot and pack can be checked")}
	}
	if !k.report("deletion check", "recorded snapshots and packs still there, no unknown snapshots", err) {
		e.report.Error = err.Error()
		return k.worst
	}
	done, err := seedFinished(ctx, e.c)
	switch {
	case err != nil:
		k.report("initial backup", "", err)
		return k.worst
	case !done && !strict:
		k.note("SKIP", "forget, prune", "the initial backup is not finished: nothing is deleted until it is")
		return k.worst
	case !done:
		k.report("initial backup", "", errors.New("not finished: nothing is deleted until every batch is uploaded and read back"))
		return k.worst
	}
	g := retention.Guard{
		SeedComplete: true, Blocked: func() bool { b, _, _ := tripwire.Peek(base); return b },
		Verified: func(repo string) error {
			r, err := verify.New(e.c, repo)
			if err != nil {
				return err
			}
			return r.Green()
		},
	}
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
		detail := "unused packs deleted"
		if repack != "0" {
			detail += ", up to " + repack + " repacked"
		}
		if !k.report("prune repo "+repo, detail, err) {
			if aborts(ctx, err) {
				return k.worst
			}
			continue
		}
		// a rewrite that did not read back clean: no other repo is rewritten on the same remote
		if repack != "0" && readBackRepack(ctx, e, k, repo) != nil {
			return k.worst
		}
		// the unused-space review, cheap enough to print after every prune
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

// readBackRepack reads back what a repacking prune wrote: the packs it
// replaced are deleted for good. Seed-complete means every older pack was read
// back, so the unverified packs are the prune's, plus its new index files.
func readBackRepack(ctx context.Context, e *env, k *checks, repo string) error {
	r, err := verify.New(e.c, repo)
	var rb *verify.ReadBackResult
	if err == nil {
		rb, err = r.ReadBack(ctx, false, time.Time{}, time.Now())
	}
	if verify.Critical(err) {
		k.note("CRIT", "repo "+repo, fmt.Sprintf("%d remote file(s) written by the repacking prune are damaged (content does not match the checksum): %s; "+
			"the packs they replaced are already deleted for good: run \"restic repair packs\" on them, then start a backup",
			len(rb.Mismatches), strings.Join(rb.Mismatches, ", ")))
	}
	detail := ""
	if rb != nil {
		detail = fmt.Sprintf("%d packs and %d index/snapshot files match", rb.Packs, rb.Meta)
	}
	k.report("repo "+repo+" read-back after repack", detail, err)
	return err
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
	})
	e.report.Tripwire = res.Reasons
	for _, a := range res.Alerts {
		fmt.Fprintf(e.w, "WARN  deletion check: %s\n", a)
	}
	for _, h := range res.Hits {
		fmt.Fprintf(e.w, "ALERT deletion check: %s\n", h)
	}
	return res, err
}
