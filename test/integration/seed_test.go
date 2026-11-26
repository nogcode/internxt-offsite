//go:build integration

package integration

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/schedule"
	"github.com/NGarate/internxt-offsite/internal/seed"
)

// seedConfig is one set of 4 directories of 6 MiB with 8 MiB tranches
// (tranche_target 8s at the 1 MiB/s cap): 4 tranches of about 6 s each.
func seedConfig(base, src string) string {
	return strings.NewReplacer("BASE", base, "SRC", src).Replace(`[general]
base_dir = "BASE"
drift_roots = ["SRC/seed"]
[proxy]
image = "internxt/webdav:v1.6.10@sha256:0000"
[repos.main]
remote = "offsite/restic-main"
[bandwidth]
timetable = "1M"
[seed]
tranche_target = "8s"
[schedule]
run = "0 0 1 1 *"
verify = "0 0 2 1 *"
[[set]]
name = "big"
repo = "main"
paths = ["SRC/seed/data"]
[notify]
type = "none"
`)
}

// seedSchedule makes run the only due action of the next tick: verify and
// maintenance count as just run.
func seedSchedule(t *testing.T, base string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339)
	runWrite(t, filepath.Join(base, "state", "schedule.json"),
		fmt.Sprintf(`{"verify":{"last_start":%q},"maintenance":{"last_start":%q}}`, now, now), 0o600)
}

// seedRun edits the run's schedule state the way time would: fn moves its last start or retry into the past.
func seedRun(t *testing.T, base string, fn func(*schedule.ActionState)) schedule.ActionState {
	t.Helper()
	st, err := schedule.Load(base)
	if err != nil {
		t.Fatal(err)
	}
	a := st[schedule.Run]
	if fn != nil {
		fn(&a)
		st[schedule.Run] = a
		if err := schedule.Save(base, st); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func seedState(t *testing.T, base string) seed.State {
	t.Helper()
	var st seed.State
	b, err := os.ReadFile(filepath.Join(base, "state", "seed", "big.json"))
	if err != nil || json.Unmarshal(b, &st) != nil {
		t.Fatalf("seed state: %v %s", err, b)
	}
	return st
}

// seedTick starts a tick; at fires once when a line containing marker appears.
// It returns the exit code and the output.
func seedTick(t *testing.T, x *runCLI, marker string, at func()) (int, string) {
	t.Helper()
	cmd := x.cmd(x.cfg, "tick")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	read := make(chan struct{})
	go func() {
		defer close(read)
		sc := bufio.NewScanner(pr)
		fired := marker == ""
		for sc.Scan() {
			out.WriteString(sc.Text() + "\n")
			if !fired && strings.Contains(sc.Text(), marker) {
				fired = true
				go at()
			}
		}
	}()
	start := time.Now()
	err := cmd.Wait()
	_ = pw.Close()
	<-read
	t.Logf("tick (%s) -> %v after %s\n%s", marker, err, time.Since(start).Round(time.Second), out.String())
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	if ee != nil {
		return ee.ExitCode(), out.String()
	}
	return 0, out.String()
}

// TestSeed is M3 Done: a set seeds in 4 tranches across ticks that lose restic,
// the proxy and the network mid-tranche; the next due tick (next slot, or the
// scheduler's retry) resumes, and the final snapshot restores to the source.
func TestSeed(t *testing.T) {
	ctx := context.Background()
	addr := engFreeAddr(t)
	x, base, src := runSetup(t, addr)
	runWrite(t, x.cfg, seedConfig(base, src), 0o600)
	rclone := filepath.Join(base, "bin", "rclone")
	remote := t.TempDir()
	dav := engStartStandIn(t, rclone, remote, addr, "offsite", runPass)
	data := filepath.Join(src, "seed", "data")
	for i := range 4 {
		engWriteTree(t, filepath.Join(data, fmt.Sprintf("d%d", i)), map[string]int{"a": 2 << 20, "b": 2 << 20, "c": 2 << 20})
	}
	code, out := x.run("init", "main")
	runExpect(t, "init", code, out, 0)
	killRestic := func() {
		time.Sleep(2 * time.Second)
		// only restic's argv names the rclone program; rclone itself runs as bin/rclone
		_ = exec.Command("pkill", "-KILL", "-f", "rclone.program="+rclone).Run()
	}

	// 1. restic killed mid-tranche 2: the set fails (3), tranche 1 stays committed; no retry, the next slot resumes
	seedSchedule(t, base)
	code, out = seedTick(t, x, "tranche 2/4 started", killRestic)
	runExpect(t, "tick with restic killed", code, out, 3, "dry run would add", "OK    set big: snapshot", "tranche 1/4", "FAIL  set big")
	if st := seedState(t, base); st.K != 1 || st.N != 4 {
		t.Fatalf("after restic kill: %+v, want k 1 of 4", st)
	}
	if a := seedRun(t, base, nil); !a.NextRetry.IsZero() || a.LastResult != 3 {
		t.Fatalf("after restic kill: run state %+v, want no retry", a)
	}

	// 2. next slot (a year on: schedule.run fires on Jan 1); proxy killed mid-tranche 3: the watchdog stops restic within its threshold (10)
	seedRun(t, base, func(a *schedule.ActionState) { a.LastStart = a.LastStart.AddDate(-1, 0, 0) })
	start := time.Now()
	code, out = seedTick(t, x, "tranche 3/4 started", func() { time.Sleep(2 * time.Second); dav.kill() })
	runExpect(t, "tick with proxy killed", code, out, 10, "TICK  run: start (4 connections, retry false)", "OK    set big: snapshot", "tranche 2/4", "watchdog: proxy unreachable")
	if d := time.Since(start); d > 4*time.Minute {
		t.Fatalf("watchdog took %s", d)
	}
	if st := seedState(t, base); st.K != 2 {
		t.Fatalf("after proxy kill: %+v, want k 2", st)
	}
	if a := seedRun(t, base, nil); a.NextRetry.IsZero() || a.RetryConnections != 3 || a.Aborts != 1 {
		t.Fatalf("after proxy kill: run state %+v, want a retry with 3 connections", a)
	}

	// 3. the retry 30 min later (moved into the past); the network hangs for 3 s mid-tranche 3,
	// shorter than the watchdog threshold: rclone waits it out and the tick finishes the seed
	dav = engStartStandIn(t, rclone, remote, addr, "offsite", runPass)
	seedRun(t, base, func(a *schedule.ActionState) { a.NextRetry = time.Now().Add(-time.Minute) })
	code, out = seedTick(t, x, "tranche 3/4 started", func() {
		time.Sleep(2 * time.Second)
		_ = dav.cmd.Process.Signal(syscall.SIGSTOP)
		time.Sleep(3 * time.Second)
		_ = dav.cmd.Process.Signal(syscall.SIGCONT)
	})
	runExpect(t, "retry tick with a network hang", code, out, 0, "TICK  run: start (3 connections, retry true)", "tranche 3/4", "tranche 4/4")
	if st := seedState(t, base); st.K != 4 || st.N != 4 {
		t.Fatalf("after the retry: %+v, want 4 of 4", st)
	}

	// 4. the next slot: incremental of the whole set, read-back sweep and the structural check
	seedRun(t, base, func(a *schedule.ActionState) { a.LastStart = a.LastStart.AddDate(-1, 0, 0) })
	code, out = seedTick(t, x, "", nil)
	runExpect(t, "final tick", code, out, 0, "OK    set big: snapshot", "OK    repo main read-back", "OK    repo main check")

	c, err := config.Load(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(c, "main")
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := e.Snapshots(ctx, "--tag", seed.TagComplete, "--host", "nas")
	if err != nil || len(snaps) == 0 {
		t.Fatalf("seed-complete snapshots = %+v, %v", snaps, err)
	}
	target := filepath.Join(t.TempDir(), "restore")
	if err := e.Restore(ctx, snaps[len(snaps)-1].ID, target); err != nil {
		t.Fatalf("restore: %v", err)
	}
	engCompare(t, data, filepath.Join(target, data))
	if reports, _ := filepath.Glob(filepath.Join(base, "logs", "runs", "*-run.json")); len(reports) != 4 {
		t.Fatalf("run reports = %q, want 4", reports)
	}
}
