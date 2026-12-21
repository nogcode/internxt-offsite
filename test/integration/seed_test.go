//go:build integration

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
)

// bigSet is seeded in batches of 8 s of upload: at the slow speed, one for each 6 MiB folder of newSeeding.
const bigSet = `[initial_backup]
batch_upload_time = "8s"
[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "big"
repo = "main"
paths = ["SRC/big"]
[alerts]
type = "none"
`

func newSeeding(t *testing.T) *cli {
	t.Helper()
	x := newCLI(t, bigSet)
	x.config(slow, bigSet)
	for i := range 4 {
		engWriteTree(t, filepath.Join(x.src, "big", fmt.Sprintf("d%d", i)), map[string]int{"a": 3 << 20, "b": 3 << 20})
	}
	x.expect(exitcode.OK, "init", "main")
	x.onlyRunDue()
	return x
}

// onlyRunDue makes the backup the only due action: verify and maintenance count as just run.
func (x *cli) onlyRunDue() {
	x.t.Helper()
	now := schedule.ActionState{LastStart: time.Now()}
	if err := schedule.Save(x.base, schedule.State{schedule.Verify: now, schedule.Maintenance: now}); err != nil {
		x.t.Fatal(err)
	}
}

// runState edits the backup's schedule state the way time would and returns it.
func (x *cli) runState(edit func(*schedule.ActionState)) schedule.ActionState {
	x.t.Helper()
	st, err := schedule.Load(x.base)
	if err != nil {
		x.t.Fatal(err)
	}
	a := st[schedule.Run]
	edit(&a)
	st[schedule.Run] = a
	if err := schedule.Save(x.base, st); err != nil {
		x.t.Fatal(err)
	}
	return a
}

func yearPasses(a *schedule.ActionState) { a.LastStart = a.LastStart.AddDate(-1, 0, 0) } // the backup is due on Jan 1

func (x *cli) seeded() seed.State {
	st, _ := seed.Store{BaseDir: x.base}.State("big") // no state yet: zero
	return st
}

func (x *cli) wantSeeded(k, n int) {
	x.t.Helper()
	if st := x.seeded(); st.K != k || st.N != n {
		x.t.Fatalf("seed state %+v, want batch %d of %d", st, k, n)
	}
}

// batchUploading holds while the batch after k uploads.
func (x *cli) batchUploading(k int) func() bool { return func() bool { return x.seeded().K == k } }

// The initial backup loses restic in batch 2 and the remote in batch 3; each due run goes on from the
// last batch that landed, and the result restores to the source.
func TestInitialBackupResumesAfterCuts(t *testing.T) {
	t.Parallel()
	x := newSeeding(t)

	// restic killed: the set fails, with no retry before the next slot
	code := x.midUpload(x.cmd("run-due"), x.batchUploading(1), func() {
		x.expect(exitcode.OK, "status")
		x.expect(exitcode.Locked, "start")
		// only restic's argv names the rclone program; rclone itself runs as bin/rclone
		if err := exec.Command("pkill", "-KILL", "-f", "rclone.program="+x.path("bin/rclone")).Run(); err != nil {
			t.Errorf("pkill: %v", err)
		}
	})
	if a := x.runState(yearPasses); code != exitcode.Partial || a.LastResult != code || !a.NextRetry.IsZero() {
		t.Fatalf("restic killed: exit %d, schedule %+v, want 3 and no retry", code, a)
	}
	x.wantSeeded(1, 4)
	x.wantSets("big ok", "big fail")
	x.dropCutPacks()

	// the remote stops answering: restic alone would retry for long, the watchdog stops it and a retry is planned
	down := x.cmd("run-due")
	down.Env = append(slices.Clip(x.env), "INTERNXT_OFFSITE_WATCHDOG=1s,1s") // the last value wins
	code = x.midUpload(down, x.batchUploading(2), func() { x.fault("lsjson", faultTransport) })
	x.fault("lsjson", "")
	if a := x.runState(func(*schedule.ActionState) {}); code != exitcode.Transport || a.LastResult != code || a.NextRetry.IsZero() {
		t.Fatalf("remote down: exit %d, schedule %+v, want 10 and a retry", code, a)
	}
	x.runState(func(a *schedule.ActionState) { a.NextRetry = a.LastStart }) // its time comes
	x.wantSeeded(2, 4)
	x.wantSets("big ok", "big ok", "big fail") // the incremental of batch 1, batch 2, batch 3
	if x.seeded().OrphanBytes == 0 {
		t.Error("the cut upload is not counted as orphaned")
	}
	x.dropCutPacks()

	// the retry finishes, and reads back every pack once nothing is left to upload
	x.config(fast, bigSet)
	x.expect(exitcode.OK, "run-due")
	x.wantSeeded(4, 4)
	if r, _ := x.report(); r.Verify == nil || r.Verify.Unverified != 0 {
		t.Fatalf("verify figures %+v, want no pack unverified", r.Verify)
	}
	e := x.engine("main")
	snaps, err := e.Snapshots(t.Context(), "--tag", seed.TagComplete, "--host", "nas")
	if err != nil || len(snaps) != 1 {
		t.Fatalf("complete snapshots = %+v, %v, want 1", snaps, err)
	}
	target := filepath.Join(t.TempDir(), "restore")
	if err := e.Restore(t.Context(), snaps[0].ID, target); err != nil {
		t.Fatal(err)
	}
	engCompare(t, filepath.Join(x.src, "big"), filepath.Join(target, x.src, "big"))

	// from then on a run checks the structure: a pack lost on the remote fails it
	size := func(p string) int { return len(readFile(t, p)) }
	largest := slices.MaxFunc(x.packs(), func(a, b string) int { return size(a) - size(b) }) // a small one may be in no index, left by a cut
	if err := os.Remove(largest); err != nil {
		t.Fatal(err)
	}
	x.runState(yearPasses)
	x.expect(exitcode.Fail, "run-due")
	x.wantSets("big ok")
}
