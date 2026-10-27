package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/schedule"
	"github.com/NGarate/internxt-offsite/internal/seed"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/verify"
)

func cmdVerify(c *config.Config, args []string) error {
	if len(args) > 0 {
		return usageError("usage: verify")
	}
	return manualAction(c, "verify", verifyAction)
}

// manualAction runs one action from its command: under the run lock, with
// the proxy up and watched, through env.session (run report, no pings); the proxy stops afterwards.
func manualAction(c *config.Config, name string, fn func(context.Context, *env) int) error {
	lock, err := schedule.Acquire(c.General.BaseDir, "run")
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	e, err := newEnv(c, os.Stdout)
	if err != nil {
		return err
	}
	defer e.stopProxy(ctx, false)
	if code := e.session(ctx, name, "", withProxy(fn)); code != exitcode.OK {
		return &exitcode.Error{Code: code, Err: fmt.Errorf("%s: some checks failed, see FAIL lines", name)}
	}
	return nil
}

// verifyAction is the weekly verification of every repo: read-back of the
// unverified packs (a budgeted sweep while the repo's sets seed), restic's
// structural check and the rotation subset (the whole data of full_read repos).
func verifyAction(ctx context.Context, e *env) int {
	k := &checks{w: e.w}
	now := time.Now()
	e.report.Verify = &state.VerifyReport{}
	var fails []string
	note := func(name, detail string, err error) bool {
		if !k.report(name, detail, err) {
			msg, _, _ := strings.Cut(err.Error(), "\n")
			fails = append(fails, name+": "+msg)
			return !aborts(ctx, err)
		}
		return true
	}
	repos := slices.Sorted(maps.Keys(e.c.Repos))
	for i, name := range repos {
		if !verifyRepo(ctx, e, k, note, name, now) {
			for _, rest := range repos[i+1:] {
				k.note("SKIP", "repo "+rest, "verify aborted")
			}
			break
		}
	}
	e.report.Error = strings.Join(fails, "\n")
	return k.worst
}

// verifyRepo returns false when the verification must stop (transport, signal).
func verifyRepo(ctx context.Context, e *env, k *checks, note func(string, string, error) bool, name string, now time.Time) bool {
	r, err := verify.New(e.c, name)
	if err != nil {
		return note("repo "+name, "", err)
	}
	// check takes an exclusive lock: a stale one (reboot during check, forget or prune) would fail every verify
	if !note("repo "+name+" unlock", "no stale locks", r.Engine.Unlock(ctx)) {
		return false
	}
	vr := e.report.Verify
	rb, _, err := readBack(ctx, e.c, r, now)
	if rb != nil {
		vr.ReadBack += rb.Packs
		vr.Mismatches += len(rb.Mismatches)
		vr.Unverified += rb.Unverified
	}
	if verify.Critical(err) {
		k.note("CRIT", "repo "+name, fmt.Sprintf("%d remote file(s) do not match their sha256 name: %s", len(rb.Mismatches), strings.Join(rb.Mismatches, ", ")))
	}
	detail := ""
	if rb != nil {
		detail = fmt.Sprintf("%d packs (%d bytes) and %d index/snapshot files match, %d packs unverified", rb.Packs, rb.Bytes, rb.Meta, rb.Unverified)
	}
	if !note("repo "+name+" read-back", detail, err) {
		return false
	}
	if !note("repo "+name+" check", "structure consistent", r.Check(ctx)) {
		return false
	}
	label, err := r.Rotate(ctx, now)
	var n, t int
	if _, serr := fmt.Sscanf(label, "%d/%d", &n, &t); serr == nil && t > vr.Subsets {
		vr.Subset, vr.Subsets = n, t
	}
	weeks, cerr := r.CoverageWeeks(now)
	return note("repo "+name+" read-data "+label, fmt.Sprintf("passed, coverage age %d of %d weeks", weeks, t), errors.Join(err, cerr))
}

// readBack reads back what reached repo r: the budgeted seed sweep until every
// tranche landed and one read-back left nothing unverified (ADR-002 §9
// seed-complete), then every unverified pack. seeded is whether every tranche landed.
func readBack(ctx context.Context, c *config.Config, r *verify.Repo, now time.Time) (rb *verify.ReadBackResult, seeded bool, err error) {
	if seeded, err = setsSeeded(c, r.Name); err != nil {
		return nil, false, err
	}
	swept := false
	if seeded {
		if swept, err = r.Swept(); err != nil {
			return nil, seeded, err
		}
	}
	rb, err = r.ReadBack(ctx, !swept, now)
	if err == nil && seeded && !swept && rb.Unverified == 0 {
		err = r.MarkSwept()
	}
	return rb, seeded, err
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
