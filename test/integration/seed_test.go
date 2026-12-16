//go:build integration

package integration

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
)

// seedConfig is one set of 4 directories of 6 MiB with 8 MiB tranches
// (batch_upload_time 8s at the 1 MiB/s cap): 4 tranches of about 6 s each.
func seedConfig(base, src string) string {
	return strings.NewReplacer("BASE", base, "SRC", src).Replace(`[general]
base_dir = "BASE"
monitored_folders = ["SRC/seed"]
[repos.main]
remote = "offsite/restic-main"
[bandwidth]
speed_limits = "1M"
[initial_backup]
batch_upload_time = "8s"
[schedule]
backup = "0 0 1 1 *"
verify = "0 0 2 1 *"
[[set]]
name = "big"
repo = "main"
paths = ["SRC/seed/data"]
[alerts]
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

// seedFast lifts cfg's 1 MiB/s cap, which only exists to make a tranche last long enough to be cut.
func seedFast(cfg string) string {
	return strings.Replace(cfg, `speed_limits = "1M"`, `speed_limits = "100M"`, 1)
}

// seedTick starts a tick; at fires once when a line containing marker appears.
// It returns the exit code and the output.
func seedTick(t *testing.T, x *runCLI, marker string, at func()) (int, string) {
	t.Helper()
	cmd := x.cmd(x.cfg, "run-due")
	pr, pw := io.Pipe()
	cmd.Stdout, cmd.Stderr = pw, pw
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	var atDone sync.WaitGroup // at uses t: it must end before the test does
	read := make(chan struct{})
	go func() {
		defer close(read)
		sc := bufio.NewScanner(pr)
		fired := marker == ""
		for sc.Scan() {
			out.WriteString(sc.Text() + "\n")
			if !fired && strings.Contains(sc.Text(), marker) {
				fired = true
				atDone.Go(at)
			}
		}
	}()
	start := time.Now()
	err := cmd.Wait()
	_ = pw.Close()
	<-read
	atDone.Wait()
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

// seedDropCut deletes the packs a stopped upload left cut short under remote. Internxt
// keeps no partial upload; rclone's local backend writes in place and
// leaves them under their final name, which the next read-back would report as corrupt.
func seedDropCut(t *testing.T, remote string) {
	t.Helper()
	err := filepath.WalkDir(filepath.Join(remote, "offsite", "restic-main", "data"), func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if err == nil && fmt.Sprintf("%x", sha256.Sum256(b)) != d.Name() {
			t.Logf("dropping cut pack %s (%d bytes)", d.Name(), len(b))
			err = os.Remove(p)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestSeed: a set seeds in 4 tranches across ticks that lose restic,
// the remote and the network mid-tranche; the next due tick (next slot, or the
// scheduler's retry) resumes, and the final snapshot restores to the source.
func TestSeed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x, base, src, remote := runSetup(t)
	runWrite(t, x.cfg, seedConfig(base, src), 0o600)
	rclone := filepath.Join(base, "bin", "rclone")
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
	runExpect(t, "tick with restic killed", code, out, 3, "OK    set big: snapshot", "tranche 1/4", "FAIL  set big")
	if st := seedState(t, base); st.K != 1 || st.N != 4 {
		t.Fatalf("after restic kill: %+v, want k 1 of 4", st)
	}
	if a := seedRun(t, base, nil); !a.NextRetry.IsZero() || a.LastResult != 3 {
		t.Fatalf("after restic kill: run state %+v, want no retry", a)
	}
	seedDropCut(t, remote)

	// 2. next slot (a year on: schedule.backup fires on Jan 1); the remote stops answering mid-tranche 3:
	// the watchdog stops restic within its threshold (10). restic still uploads here, so a 3 s
	// threshold keeps the trip inside the 6 s tranche.
	seedRun(t, base, func(a *schedule.ActionState) { a.LastStart = a.LastStart.AddDate(-1, 0, 0) })
	env := x.env
	x.env = append(slices.Clip(env), "INTERNXT_OFFSITE_WATCHDOG=1s,3s") // the last value wins
	start := time.Now()
	code, out = seedTick(t, x, "tranche 3/4 started", func() { engFault(t, base, "lsjson", faultTransport) })
	x.env = env
	engFault(t, base, "lsjson", "")
	runExpect(t, "tick with the remote down", code, out, 10, "TICK  run: start, scheduled, 4 connections", "OK    set big: snapshot", "tranche 2/4", "watchdog: remote unreachable")
	if d := time.Since(start); d > 4*time.Minute {
		t.Fatalf("watchdog took %s", d)
	}
	if st := seedState(t, base); st.K != 2 {
		t.Fatalf("after the remote went down: %+v, want k 2", st)
	}
	if a := seedRun(t, base, nil); a.NextRetry.IsZero() || a.RetryConnections != 3 || a.Aborts != 1 {
		t.Fatalf("after the remote went down: run state %+v, want a retry with 3 connections", a)
	}
	seedDropCut(t, remote)

	// 3. the retry 30 min later (moved into the past); the remote fails probes for 3 s mid-tranche 3,
	// shorter than the watchdog threshold: the watchdog lets restic go on and the tick finishes the seed
	seedRun(t, base, func(a *schedule.ActionState) { a.NextRetry = time.Now().Add(-time.Minute) })
	code, out = seedTick(t, x, "tranche 3/4 started", func() {
		time.Sleep(2 * time.Second)
		if code, out := x.run("status"); code != 0 || !strings.Contains(out, "running: backup since ") || !strings.Contains(out, "\n  set big, tranche 3/4") {
			t.Errorf("status during tranche 3: exit %d\n%s", code, out)
		}
		engFault(t, base, "lsjson", faultTransport)
		time.Sleep(3 * time.Second)
		engFault(t, base, "lsjson", "")
	})
	runExpect(t, "retry tick with a network hang", code, out, 0, "TICK  run: start, another try after the last failure, 3 connections", "tranche 3/4", "tranche 4/4")
	if st := seedState(t, base); st.K != 4 || st.N != 4 {
		t.Fatalf("after the retry: %+v, want 4 of 4", st)
	}
	// uploading comes first: one read-back before the tranches, and everything is read back once none is left
	first, last := strings.Index(out, "OK    repo main read-back"), strings.LastIndex(out, "OK    repo main read-back")
	if first < 0 || first > strings.Index(out, "tranche 3/4 started") || last < strings.LastIndex(out, "tranche 4/4") ||
		!strings.Contains(out[last:], " 0 packs unverified") {
		t.Fatalf("read-back order in the tick that ends the seed:\n%s", out)
	}

	// 4. the next slot: incremental of the whole set, read-back and the structural check
	seedRun(t, base, func(a *schedule.ActionState) { a.LastStart = a.LastStart.AddDate(-1, 0, 0) })
	code, out = seedTick(t, x, "", nil)
	runExpect(t, "final tick", code, out, 0, "OK    set big: snapshot", "OK    repo main read-back", "OK    repo main check")

	runWrite(t, x.cfg, seedFast(seedConfig(base, src)), 0o600) // nothing is cut any more: restore at full speed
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

// TestSeedQuota: the plan's used space grows while tranche 1 uploads; the quota
// read before tranche 2 refuses it and the seed waits for the next run.
func TestSeedQuota(t *testing.T) {
	t.Parallel()
	x, base, src, _ := runSetup(t)
	runWrite(t, x.cfg, seedConfig(base, src), 0o600)
	for i := range 4 {
		engWriteTree(t, filepath.Join(src, "seed", "data", fmt.Sprintf("d%d", i)), map[string]int{"a": 2 << 20, "b": 2 << 20, "c": 2 << 20})
	}
	code, out := x.run("init", "main")
	runExpect(t, "init", code, out, 0)
	about := func(used int) string { return fmt.Sprintf("out\n{\"total\":%d,\"used\":%d}\n", 100<<20, used<<20) }
	engFault(t, base, "about", about(70)) // 70 MiB of 100 + a 6 MiB tranche: admitted
	seedSchedule(t, base)
	code, out = seedTick(t, x, "tranche 1/4 started", func() { engFault(t, base, "about", about(80)) }) // 80 + 6: above 85 %
	runExpect(t, "tick", code, out, 0, "tranche 1/4", "SKIP  set big: tranche 2/4 (about 6.0 MiB) waits: it would fill the Internxt account to 86% (limit 85%, now 80.0 MiB of 100.0 MiB used)")
	if strings.Contains(out, "tranche 2/4 started") {
		t.Fatalf("tranche 2 admitted above the quota\n%s", out)
	}
	if st := seedState(t, base); st.K != 1 {
		t.Fatalf("seed state %+v, want k 1", st)
	}
}

// TestSeedCutCount: the window ends in a tranche. The run lists the repo again
// without reading, so status counts that tranche's packs as unverified, not the
// count from before the uploads.
func TestSeedCutCount(t *testing.T) {
	t.Parallel()
	x, base, src, _ := runSetup(t)
	runWrite(t, x.cfg, seedConfig(base, src), 0o600)
	dir := filepath.Join(src, "seed", "data", "d0")
	engWriteTree(t, dir, map[string]int{"a": 2 << 20, "b": 2 << 20, "c": 2 << 20})
	code, out := x.run("init", "main")
	runExpect(t, "init", code, out, 0)
	about := func(used int) string { return fmt.Sprintf("out\n{\"total\":%d,\"used\":%d}\n", 100<<20, used<<20) }
	engFault(t, base, "about", about(80)) // 80 MiB of 100 + the 6 MiB tranche: planned, not started
	code, out = x.run("start")
	runExpect(t, "run that plans", code, out, 0, "tranche 1/1 (about 6.0 MiB) waits")
	engFault(t, base, "about", about(0))
	engWriteTree(t, dir, map[string]int{"big": 24 << 20}) // the plan keeps its 6 s estimate; the upload takes 30 s

	// cron has minute resolution: the window ends at a minute boundary, lead after the run starts
	const lead = 20 * time.Second
	end := time.Now().Add(lead + time.Minute).Truncate(time.Minute)
	next := end.Add(time.Hour) // the window ends 1 h before the next run
	runWrite(t, x.cfg, strings.Replace(seedConfig(base, src), `backup = "0 0 1 1 *"`,
		fmt.Sprintf(`backup = "%d %d %d %d *"`, next.Minute(), next.Hour(), next.Day(), int(next.Month())), 1), 0o600)
	time.Sleep(time.Until(end) - lead)
	code, out = x.run("start")
	runExpect(t, "run cut by the window", code, out, 0, "tranche 1/1 paused, the upload window ended", "out of time, the next run goes on with the rest")

	code, out = x.run("status")
	if code != 0 || !regexp.MustCompile(`unverified packs: [1-9][0-9]* at`).MatchString(out) {
		t.Fatalf("status after the cut run: exit %d, want the tranche's packs unverified\n%s", code, out)
	}
}

// TestSeedNewPath: a path added to a half-seeded set is not in its tranche
// plan; the incremental refuses instead of uploading it whole outside the
// seed window, until the owner deletes the plan and a run replans.
func TestSeedNewPath(t *testing.T) {
	t.Parallel()
	x, base, src, _ := runSetup(t)
	runWrite(t, x.cfg, seedConfig(base, src), 0o600)
	data, more := filepath.Join(src, "seed", "data"), filepath.Join(src, "seed", "more")
	for i := range 4 {
		engWriteTree(t, filepath.Join(data, fmt.Sprintf("d%d", i)), map[string]int{"a": 2 << 20, "b": 2 << 20, "c": 2 << 20})
	}
	code, out := x.run("init", "main")
	runExpect(t, "init", code, out, 0)
	about := func(used int) string { return fmt.Sprintf("out\n{\"total\":%d,\"used\":%d}\n", 100<<20, used<<20) }
	engFault(t, base, "about", about(70))
	seedSchedule(t, base)
	code, out = seedTick(t, x, "tranche 1/4 started", func() { engFault(t, base, "about", about(80)) }) // tranche 2 waits
	runExpect(t, "tick", code, out, 0, "tranche 1/4")
	if st := seedState(t, base); st.K != 1 || st.N != 4 {
		t.Fatalf("seed state %+v, want k 1 of 4", st)
	}
	engFault(t, base, "about", "")

	engWriteTree(t, more, map[string]int{"m": 6 << 20})
	cfg := strings.Replace(seedConfig(base, src), fmt.Sprintf("paths = [%q]", data), fmt.Sprintf("paths = [%q, %q]", data, more), 1)
	runWrite(t, x.cfg, cfg, 0o600)
	code, out = x.run("start")
	runExpect(t, "run with a new path", code, out, 3, "FAIL  set big: seed plan big: built for paths", "to replan")
	if strings.Contains(out, "OK    set big: snapshot") {
		t.Fatalf("the incremental backed up a path outside the plan\n%s", out)
	}

	// the way forward the message names
	if err := os.Remove(filepath.Join(base, "state", "seed", "big.plan")); err != nil {
		t.Fatal(err)
	}
	// nothing is cut any more: the replanned seed and its read-back go at full speed
	runWrite(t, x.cfg, seedFast(cfg), 0o600)
	x.run("start") // the incremental still fails (no plan, k from the old one) and the seed replans
	if st := seedState(t, base); st.K != st.N || st.N == 0 {
		t.Fatalf("seed state after the replan %+v, want a complete new plan", st)
	}
	code, out = x.run("start")
	runExpect(t, "run after the seed", code, out, 0, "OK    set big: snapshot")
}
