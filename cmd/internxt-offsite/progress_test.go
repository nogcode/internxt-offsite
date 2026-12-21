package main

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// Time is synctest's: the sleeps cost nothing and the rates are exact.
func TestProgressFile(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := testConfig(t)
		base := c.General.BaseDir
		saved := func() (p progress) {
			t.Helper()
			mustDo(t, state.Read(progressPath(base), &p))
			return p
		}
		ctx, e := context.Background(), &env{c: c, w: io.Discard}
		e.session(ctx, "run", "", func(ctx context.Context, e *env) int {
			advance := e.step("set big")
			advance(1, 2) // too early to be written
			if p := saved(); p.Action != "run" || p.PID != os.Getpid() || p.Step != "set big" || p.Total != 0 {
				t.Errorf("new step: %+v", p)
			}
			time.Sleep(progressEvery)
			advance(6000, 24000)
			rate := 6000 / progressEvery.Seconds()
			if p := saved(); p.Done != 6000 || p.Total != 24000 || p.Rate != rate {
				t.Errorf("figures: %+v, want rate %v", p, rate)
			}
			time.Sleep(progressSpan / 2)
			advance(6000, 24000) // a stall of half the span halves the rate
			if p := saved(); p.Rate != rate/2 {
				t.Errorf("after a stall: %+v, want rate %v", p, rate/2)
			}
			e.session(ctx, "verify", "", func(context.Context, *env) int {
				if p := saved(); p.Action != "verify" {
					t.Errorf("nested session: %+v", p)
				}
				return exitcode.OK
			})
			if p := saved(); p.Action != "run" || p.Step != "set big" {
				t.Errorf("after the nested session: %+v", p)
			}
			return exitcode.OK
		})
		if _, err := os.Stat(progressPath(base)); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("the file outlived its action: %v", err)
		}
	})
}

func TestKilledActionIsNotRunning(t *testing.T) {
	base := t.TempDir()
	for pid, want := range map[int]bool{os.Getpid(): true, 1 << 30: false} { // above any pid_max
		mustDo(t, state.Write(progressPath(base), progress{Action: "run", PID: pid}))
		if action, _, err := running(base); err != nil || (action != "") != want {
			t.Errorf("pid %d: running %q, %v", pid, action, err)
		}
	}
}

func TestBusyLockNamesWhatRuns(t *testing.T) {
	base := t.TempDir()
	mustDo(t, state.Write(progressPath(base), progress{Action: "run", PID: os.Getpid(), Step: "set big"}))
	lock, err := schedule.Acquire(base)
	mustDo(t, err)
	defer lock.Close()
	if _, err := acquire(base); exitcode.Code(err) != exitcode.Locked || !strings.Contains(err.Error(), "set big") {
		t.Errorf("acquire: %v", err)
	}
}
