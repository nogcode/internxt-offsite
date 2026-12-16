package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/state"
)

func TestProgress(t *testing.T) {
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	shown := func() string {
		t.Helper()
		action, step, err := running(c.General.BaseDir)
		if err != nil {
			t.Fatal(err)
		}
		return action + "|" + step
	}
	if got := shown(); got != "|" {
		t.Errorf("before: %q", got)
	}
	e := &env{c: c, w: io.Discard}
	ctx := context.Background()
	e.session(ctx, "run", "", func(ctx context.Context, e *env) int {
		advance := e.step("set big, tranche 1/2")
		advance(1, 2) // under a minute: not written
		if got := shown(); !strings.HasPrefix(got, "backup since ") || !strings.Contains(got, "|set big, tranche 1/2 (at ") {
			t.Errorf("step: %q", got)
		}
		e.prog.Updated = e.prog.Updated.Add(-100 * time.Second)
		advance(1<<30, 4<<30) // 1 GiB in 100 s: 10.7 MB/s, 300 s left
		if want := ": 25% of 4.0 GiB, 10.7 MB/s, done about " + when(e.prog.Updated.Add(300*time.Second)) + " (at "; !strings.Contains(shown(), want) {
			t.Errorf("figures: %q lacks %q", shown(), want)
		}
		e.prog.Updated = e.prog.Updated.Add(-5 * time.Minute)
		advance(1<<30, 4<<30) // a stall of half the span halves the rate
		if !strings.Contains(shown(), ", 5.4 MB/s, ") {
			t.Errorf("after a stall: %q", shown())
		}
		// the lock error names what runs
		lock, err := schedule.Acquire(c.General.BaseDir)
		if err != nil {
			t.Fatal(err)
		}
		_, err = acquire(c.General.BaseDir)
		if exitcode.Code(err) != exitcode.Locked || !strings.Contains(err.Error(), "did nothing: backup since ") || !strings.Contains(err.Error(), "now: set big, tranche 1/2: 25% of 4.0 GiB") {
			t.Errorf("acquire: %v", err)
		}
		_ = lock.Close()
		e.session(ctx, "verify", "", func(context.Context, *env) int {
			if got := shown(); !strings.HasPrefix(got, "verify since ") {
				t.Errorf("nested: %q", got)
			}
			return 0
		})
		if got := shown(); !strings.HasPrefix(got, "backup since ") {
			t.Errorf("after the nested session: %q", got)
		}
		return 0
	})
	if _, err := os.Stat(progressPath(c.General.BaseDir)); err == nil {
		t.Error("the file outlived its action")
	}
	// killed before it could remove the file
	if err := state.Write(progressPath(c.General.BaseDir), progress{Action: "run", PID: 1 << 30}); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got != "|" {
		t.Errorf("killed run: %q", got)
	}
}
