//go:build integration

package integration

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/retention"
)

// forgetAllButNewest forgets as a person who confirms at the terminal.
func (x *cli) forgetAllButNewest() *retention.ForgetResult {
	x.t.Helper()
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }, Verified: func(string) error { return nil }}
	res, err := retention.Forget(x.t.Context(), x.engine("crit"), x.base, x.load().Sets[0], config.Keep{Daily: 1}, g, func(config.Set, int, int) bool { return true })
	if err != nil {
		x.t.Fatal(err)
	}
	return res
}

func (x *cli) lastPrune(repo string) (ever bool) {
	x.t.Helper()
	r, err := retention.ReadRecord(x.base, repo)
	if err != nil {
		x.t.Fatal(err)
	}
	return !r.LastPrune.IsZero()
}

func TestForgetAndPruneKeepWhatPolicyKeeps(t *testing.T) {
	t.Parallel()
	x := newSeeded(t, "")
	var newest string
	for range 4 {
		engWriteTree(t, filepath.Join(x.src, "crit"), map[string]int{"churn.bin": 256 << 10})
		newest = x.backup("crit", "crit", "nas")
	}
	x.expect(exitcode.OK, "verify")

	x.expect(exitcode.Fail, "forget") // 5 snapshots of one day: too many would go
	if n := len(x.ids("crit", "snapshots")); n != 5 {
		t.Fatalf("%d snapshots after a refused forget, want 5", n)
	}
	if res := x.forgetAllButNewest(); res.Total != 5 || len(res.Removed) != 4 {
		t.Fatalf("confirmed forget = %+v, want 4 of 5 removed", res)
	}
	if left := x.ids("crit", "snapshots"); !slices.Equal(left, []string{newest}) {
		t.Fatalf("snapshots %q, want only the newest %s", left, newest)
	}

	before := len(x.packs())
	for range 2 { // the second one's deletion check knows the tool's own forget and prune
		x.expect(exitcode.OK, "prune")
	}
	if after := len(x.packs()); after >= before {
		t.Fatalf("packs %d -> %d: prune deleted nothing", before, after)
	}
	if _, err := x.engine("crit").Check(t.Context(), "--read-data"); err != nil {
		t.Fatalf("check after prune: %v", err)
	}
	x.expect(exitcode.OK, "restore-test")
	if err := os.RemoveAll(filepath.Join(x.src, "crit")); err != nil {
		t.Fatal(err)
	}
	x.expect(exitcode.Fail, "restore-test") // no file left to compare with: that proves nothing
}

// Someone else's snapshot and a snapshot deleted behind the tool's back each block forget and prune until
// the owner's ack; a listing that fails is no proof that everything is there.
func TestDeletionCheckBlocksDeletesUntilAck(t *testing.T) {
	t.Parallel()
	x := newSeeded(t, "")
	x.expect(exitcode.OK, "verify")
	ack := x.path("state/tripwire.ack")
	refused := func(code int, blocked bool) {
		t.Helper()
		before := append(x.packs(), x.ids("crit", "snapshots")...)
		x.expect(code, "forget")
		x.expect(code, "prune")
		if after := append(x.packs(), x.ids("crit", "snapshots")...); !slices.Equal(after, before) {
			t.Fatalf("a refused forget or prune deleted: %q -> %q", before, after)
		}
		var b struct {
			BlockDeletes bool `json:"block_deletes"`
		}
		if readJSON(t, x.path("state/tripwire.json"), &b); b.BlockDeletes != blocked {
			t.Fatalf("deletes blocked %v, want %v", b.BlockDeletes, blocked)
		}
	}
	reviewed := func() {
		t.Helper()
		runWrite(t, ack, "", 0o600)
		x.expect(exitcode.OK, "prune")
		if _, err := os.Stat(ack); err == nil {
			t.Fatal("the ack was not used up: it would excuse the next loss")
		}
	}

	x.fault("serve", faultTransport)
	refused(exitcode.Transport, false)
	x.fault("serve", "")

	x.backup("crit", "crit", "other")
	refused(exitcode.Tripwire, true)
	x.expect(exitcode.OK, "start") // a block never stops a backup
	x.wantSets("crit ok")
	x.expect(exitcode.OK, "verify")
	reviewed()

	known := x.ids("crit", "snapshots")
	x.expect(exitcode.OK, "start") // its snapshot goes before any check has seen it
	x.expect(exitcode.OK, "verify")
	for _, id := range x.ids("crit", "snapshots") {
		if slices.Contains(known, id) {
			continue
		}
		if err := os.Remove(filepath.Join(x.remote, "offsite", "restic-crit", "snapshots", id)); err != nil {
			t.Fatal(err)
		}
	}
	refused(exitcode.Tripwire, true)
	reviewed()
}

// A repacking prune deletes the packs it replaced for good, so what it wrote is read back; if that comes
// back damaged, no other repo is rewritten.
func TestDamagedRepackStopsThePrune(t *testing.T) {
	t.Parallel()
	x := newSeeded(t, `[repos.main]
remote = "offsite/restic-main"
[[set]]
name = "main"
repo = "main"
order = 2
paths = ["SRC/main"]
`)
	engWriteTree(t, filepath.Join(x.src, "main"), map[string]int{"a": 1 << 10})
	x.expect(exitcode.OK, "init", "main")
	x.seedState("main", `{"k":1,"n":1}`)
	x.backup("main", "main", "nas")
	// a pack shared by a kept and a forgotten snapshot: only a repack frees its space
	engWriteTree(t, filepath.Join(x.src, "crit"), map[string]int{"keep.bin": 512 << 10, "churn.bin": 1 << 20})
	x.backup("crit", "crit", "nas")
	engWriteTree(t, filepath.Join(x.src, "crit"), map[string]int{"churn.bin": 1 << 20})
	x.backup("crit", "crit", "nas")
	x.expect(exitcode.OK, "verify")
	x.forgetAllButNewest()

	// every new file reads back as garbage: hashsum gives no sum, so each file is read again with cat
	x.fault("hashsum", "out\ngarbage\n")
	x.fault("cat", "out\ngarbage\n")
	x.expect(exitcode.Fail, "prune", "--max-repack-size", "1G")
	if !x.lastPrune("crit") || x.lastPrune("main") {
		t.Fatalf("pruned crit %v and main %v, want only crit", x.lastPrune("crit"), x.lastPrune("main"))
	}

	x.fault("hashsum", "")
	x.fault("cat", "")
	x.expect(exitcode.OK, "verify")
	x.expect(exitcode.OK, "prune", "--max-repack-size", "1G")
	if !x.lastPrune("main") {
		t.Fatal("main was not pruned after a clean read-back")
	}
}
