package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/schedule"
	"github.com/NGarate/internxt-offsite/internal/sets"
)

// backupHost is restic's --host for every snapshot: parents are found by host and paths.
const backupHost = "nas"

// shortcut: incremental only; seed tranches and window ends come in M3.
// shortcut: no retry after a transport failure; M3 tick must retry the failed set
// after 30 min with connections-1 (min 1), at most 3 times (ADR-002 exit table).
func cmdRun(c *config.Config, args []string) error {
	selected, err := sets.Resolve(c, args...)
	if err != nil {
		return usageError("usage: run [set...]: %v", err)
	}
	lock, err := schedule.Acquire(c.General.BaseDir, "run")
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runSets(ctx, c, selected, os.Stdout)
}

func runSets(ctx context.Context, c *config.Config, selected []config.Set, w io.Writer) error {
	p, err := newProxy(c)
	if err != nil {
		return err
	}
	if err := ensureDirs(c.General.BaseDir); err != nil {
		return err
	}

	// before the proxy (ADR-002 preflight): a proxy failure must not hide the drift alert
	failed := 0
	drift, err := sets.Drift(c)
	for _, d := range drift {
		fmt.Fprintf(w, "FAIL  drift: %s is not covered by any set or drift_ignore\n", d)
	}
	if err != nil {
		fmt.Fprintf(w, "FAIL  drift: %v\n", err)
	}
	if len(drift) > 0 || err != nil {
		failed++
	}

	if err := startProxy(ctx, p); err != nil {
		return err // no set can run without the proxy
	}

	// a run killed during an exclusive op leaves a stale lock that blocks every later backup (exit 11)
	var repos []string
	for _, s := range selected {
		if slices.Contains(repos, s.Repo) {
			continue
		}
		repos = append(repos, s.Repo)
		e, err := engine.New(c, s.Repo)
		if err == nil {
			err = e.Unlock(ctx)
		}
		if err == nil {
			continue
		}
		fmt.Fprintf(w, "FAIL  repo %s: unlock stale locks: %v\n", s.Repo, err)
		failed++
		if aborts(ctx, err) {
			for _, rest := range selected {
				fmt.Fprintf(w, "SKIP  set %s: run aborted\n", rest.Name)
			}
			return abortErr(ctx, err)
		}
	}

	r := &sets.Runner{BaseDir: c.General.BaseDir}
	for i, s := range selected {
		sum, err := backupSet(ctx, c, r, s)
		if err == nil {
			fmt.Fprintf(w, "OK    set %s: snapshot %s, %d new, %d changed files, %d bytes added\n",
				s.Name, sum.SnapshotID, sum.FilesNew, sum.FilesChanged, sum.DataAddedPacked)
			continue
		}
		fmt.Fprintf(w, "FAIL  set %s: %v\n", s.Name, err)
		failed++
		if aborts(ctx, err) {
			for _, rest := range selected[i+1:] {
				fmt.Fprintf(w, "SKIP  set %s: run aborted\n", rest.Name)
			}
			return abortErr(ctx, err)
		}
	}
	if failed > 0 {
		return &exitcode.Error{Code: exitcode.Partial, Err: fmt.Errorf("run: %d failure(s), see FAIL lines", failed)}
	}
	return nil
}

// backupSet prepares s, backs it up and always finishes it (post hook, snapshot cleanup).
func backupSet(ctx context.Context, c *config.Config, r *sets.Runner, s config.Set) (*engine.Summary, error) {
	e, err := engine.New(c, s.Repo)
	if err != nil {
		return nil, err
	}
	p, err := r.Prepare(ctx, s)
	if err != nil {
		return nil, err
	}
	sum, err := e.Backup(ctx, engine.BackupOpts{
		Host:          backupHost,
		Tags:          []string{s.Name},
		Paths:         p.Paths,
		ExcludeFiles:  []string{p.ExcludeFile},
		ExcludeCaches: true,
	}, nil)
	if ferr := r.Finish(ctx, p, err); ferr != nil {
		err = errors.Join(err, ferr)
	}
	if err == nil && sum == nil {
		err = errors.New("restic backup printed no summary")
	}
	return sum, err
}

// aborts reports whether a failure ends the run: a dead proxy fails every
// later set too, and a signal means stop.
func aborts(ctx context.Context, err error) bool {
	return ctx.Err() != nil || errors.Is(err, engine.ErrInterrupted) || exitcode.Code(err) == exitcode.Transport
}

func abortErr(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("run interrupted: %w", ctx.Err())
	}
	return err
}
