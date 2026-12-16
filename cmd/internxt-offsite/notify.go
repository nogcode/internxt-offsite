package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"time"

	"github.com/nogcode/internxt-offsite/internal/state"
)

// session runs fn as one action: /start ping on check (none when check is ""),
// fn, the run report, then the outcome ping, which a SIGTERM does not stop.
func (e *env) session(ctx context.Context, action, check string, fn func(context.Context, *env) int) int {
	rid := runID()
	prev, prevProg := e.report, e.prog
	defer func() { // a session nested in the run (the seed's Sunday verify) keeps the run's report
		e.report, e.prog = prev, prevProg
		e.saveProgress()
	}()
	e.prog = progress{Action: action, PID: os.Getpid(), Start: time.Now()}
	e.saveProgress()
	e.report = &state.Report{Action: action, Start: time.Now().UTC()}
	if check != "" && e.n != nil {
		e.warn("notify", e.n.Start(ctx, check, rid))
	}
	code := fn(ctx, e)
	e.report.End, e.report.ExitCode = time.Now().UTC(), code
	_, err := state.WriteReport(e.c.General.BaseDir, e.report)
	e.warn("report", err)
	if check != "" && e.n != nil {
		e.warn("notify", e.n.Finish(context.WithoutCancel(ctx), check, rid, code))
	}
	return code
}

// ping sends a lone outcome to check (seed progress, tripwire audit).
func (e *env) ping(ctx context.Context, check string, code int) {
	if e.n != nil {
		e.warn("notify", e.n.Finish(context.WithoutCancel(ctx), check, runID(), code))
	}
}

func (e *env) warn(what string, err error) {
	if err != nil {
		fmt.Fprintf(e.w, "WARN  %s: %v\n", what, err)
	}
}

// runID is a random UUIDv4, the form Healthchecks accepts as rid.
func runID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
