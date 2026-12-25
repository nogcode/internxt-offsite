package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/verify"
)

func cmdVerify(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: verify")
	}
	return manualAction(c, "verify", verifyAction)
}

// manualAction runs one action from its command: under the run lock, after the
// preflight and with the remote watched, through env.session (run report, no pings).
func manualAction(c *config.Config, name string, fn func(context.Context, *env) int) error {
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
	return codeErr(label(name), e.session(ctx, name, "", withRemote(fn)))
}

// verifyAction is the scheduled verification of every repo: read-back of the
// unverified packs (a spot check while any set still seeds), restic's
// structural check and the rotation subset (the whole data of full_reread_repos repos).
func verifyAction(ctx context.Context, e *env) int {
	k := &checks{w: e.w}
	now := time.Now()
	vr, read := &state.VerifyReport{}, 0
	var fails []string
	note := func(name, detail string, err error) bool {
		if !k.report(name, detail, err) {
			fails = append(fails, name+": "+firstLine(err))
			return !aborts(ctx, err)
		}
		return true
	}
	repos := slices.Sorted(maps.Keys(e.c.Repos))
	seeded, _ := allSeeded(e.c) // an unreadable seed state counts as not seeded
	for i, name := range repos {
		if !verifyRepo(ctx, e, k, note, name, now, !seeded, vr, &read) {
			for _, rest := range repos[i+1:] {
				k.note("SKIP", "repo "+rest, "not verified, stopped at the failure above")
			}
			break
		}
	}
	if read == len(repos) { // a partial count would pass for the whole: status keeps the last complete one
		e.report.Verify = vr
	}
	e.report.Error = strings.Join(fails, "\n")
	return k.worst
}

// verifyRepo adds its read-back to vr and counts it in read; it returns false
// when the verification must stop (transport, signal).
func verifyRepo(ctx context.Context, e *env, k *checks, note func(string, string, error) bool, name string, now time.Time, spot bool, vr *state.VerifyReport, read *int) bool {
	r, err := verify.New(e.c, name)
	if err != nil {
		return note("repo "+name, "", err)
	}
	// check takes an exclusive lock: a stale one (reboot during check, forget or prune) would fail every verify
	if !note("repo "+name+" unlock", "no old locks", r.Engine.Unlock(ctx)) {
		return false
	}
	rb, _, err := readBack(ctx, e, r, now, spot)
	if rb != nil {
		*read++
		addReadBack(vr, rb)
	}
	if verify.Critical(err) {
		k.note("CRIT", "repo "+name, fmt.Sprintf(damagedMsg+": %s", len(rb.Mismatches), strings.Join(rb.Mismatches, ", ")))
	}
	detail := ""
	if rb != nil {
		detail = fmt.Sprintf(readBackMsg, rb.Packs, size(rb.Bytes), rb.Meta, rb.Unverified) + readBackNote(rb, spot)
	}
	if !note("repo "+name+" read-back", detail, err) {
		return false
	}
	e.step("repo " + name + " check")
	if !note("repo "+name+" check", "no structural errors", r.Check(ctx)) {
		return false
	}
	if rb != nil && rb.Total == 0 { // a pass over nothing would keep this subset from being read for a whole cycle
		k.note("SKIP", "repo "+name+" reread", "the repo has no data yet")
		return true
	}
	e.step("repo " + name + " reread")
	label, err := r.Rotate(ctx, now)
	var n, t int
	if _, serr := fmt.Sscanf(label, "%d/%d", &n, &t); serr == nil && t > vr.Subsets {
		vr.Subset, vr.Subsets = n, t
	}
	weeks, cerr := r.CoverageWeeks(now)
	return note("repo "+name+" reread "+label, fmt.Sprintf("passed, oldest reread: %d weeks (limit %d)", weeks, t), errors.Join(err, cerr))
}

// readBack reads back what reached repo r, until the seed window ends: with
// spot only a few of the last uploads (uploading comes first while a set
// seeds), else every unverified pack. seeded is whether every tranche of the
// repo's sets landed.
func readBack(ctx context.Context, e *env, r *verify.Repo, now time.Time, spot bool) (rb *verify.ReadBackResult, seeded bool, err error) {
	if seeded, err = setsSeeded(e.c, r.Name); err != nil {
		return nil, false, err
	}
	until, _ := schedule.WindowEnd(now, e.c) // the next run needs the lock; an unreadable schedule sets no limit
	r.Progress = e.step("repo " + r.Name + " read-back")
	rb, err = r.ReadBack(ctx, spot, until, now)
	return rb, seeded, err
}

const (
	readBackMsg = "%d packs (%s) and %d index/snapshot files downloaded and intact, %d packs unverified"
	damagedMsg  = "%d file(s) in the remote are damaged (content does not match the checksum); do not run forget or prune (guide section 9)"
)

// readBackNote says why a read-back left packs unread on purpose.
func readBackNote(rb *verify.ReadBackResult, spot bool) string {
	switch {
	case rb.Cut:
		return "; out of time, the next backup goes on with the rest"
	case spot && rb.Unverified > 0:
		return "; only a sample, the rest is read once the initial backup is uploaded"
	}
	return ""
}

// setsSeeded reports whether every tranche of repo's sets has landed (seed.Store.Complete).
func setsSeeded(c *config.Config, repo string) (bool, error) {
	st := seed.Store{BaseDir: c.General.BaseDir}
	for _, s := range c.Sets {
		if s.Repo != repo {
			continue
		}
		if done, err := st.Complete(s.Name); err != nil || !done {
			return false, err
		}
	}
	return true, nil
}

// allSeeded is setsSeeded over every repo.
func allSeeded(c *config.Config) (bool, error) {
	all := true
	for _, repo := range slices.Sorted(maps.Keys(c.Repos)) {
		done, err := setsSeeded(c, repo)
		if err != nil {
			return false, err
		}
		all = all && done
	}
	return all, nil
}

func addReadBack(vr *state.VerifyReport, rb *verify.ReadBackResult) {
	vr.ReadBack += rb.Packs
	vr.Mismatches += len(rb.Mismatches)
	vr.Unverified += rb.Unverified
}

// seedFinished is the plan's seed-complete: every tranche landed and every pack read back.
func seedFinished(ctx context.Context, c *config.Config) (bool, error) {
	for _, name := range slices.Sorted(maps.Keys(c.Repos)) {
		done, err := setsSeeded(c, name)
		if err != nil || !done {
			return false, err
		}
		r, err := verify.New(c, name)
		if err != nil {
			return false, err
		}
		if done, err := r.SeedComplete(ctx); err != nil || !done {
			return false, err
		}
	}
	return true, nil
}
