package main

import (
	"context"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/state"
)

func TestProgress(t *testing.T) {
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	when := func(v time.Time) string { return v.Format(time.TimeOnly) }
	shown := func() string {
		t.Helper()
		var b strings.Builder
		if err := printProgress(&b, c.General.BaseDir, when); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if got := shown(); got != "running: nothing\n" {
		t.Errorf("before: %q", got)
	}
	e := &env{c: c, w: io.Discard}
	ctx := context.Background()
	e.session(ctx, "run", "", func(ctx context.Context, e *env) int {
		advance := e.step("set big, tranche 1/2")
		advance(1, 2) // under a minute: not written
		if got := shown(); !strings.HasPrefix(got, "running: run since ") || !strings.Contains(got, "\n  set big, tranche 1/2 (at ") {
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
		e.session(ctx, "verify", "", func(context.Context, *env) int {
			if got := shown(); !strings.HasPrefix(got, "running: verify since ") {
				t.Errorf("nested: %q", got)
			}
			return 0
		})
		if got := shown(); !strings.HasPrefix(got, "running: run since ") {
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
	if got := shown(); got != "running: nothing\n" {
		t.Errorf("killed run: %q", got)
	}
}
