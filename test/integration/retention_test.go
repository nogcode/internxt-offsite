//go:build integration

package integration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/retention"
)

func TestRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, base := engSetup(t)
	if err := e.Init(ctx); err != nil {
		t.Fatalf("init: %v", err)
	}
	src := filepath.Join(base, "src")
	for range 5 {
		engWriteTree(t, src, map[string]int{"keep.bin": 64 << 10, "churn.bin": 256 << 10})
		if _, err := e.Backup(ctx, engine.BackupOpts{Host: "nas", Tags: []string{"crit"}, Paths: []string{src}}, nil); err != nil {
			t.Fatalf("backup: %v", err)
		}
	}

	set := config.Set{Name: "crit", Repo: "crit", Retention: &config.Keep{Daily: 1}}
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }, Verified: func(string) error { return nil }}
	// five same-day snapshots and keep-daily 1: removing 4 of 5 trips the 25% rule
	if _, err := retention.Forget(ctx, e, base, set, config.Keep{}, g, nil); err == nil || !strings.Contains(err.Error(), "would delete 4 of 5") {
		t.Fatalf("forget without force: %v", err)
	}
	if snaps, err := e.Snapshots(ctx); err != nil || len(snaps) != 5 {
		t.Fatalf("after refused forget: %d snapshots, %v", len(snaps), err)
	}
	res, err := retention.Forget(ctx, e, base, set, config.Keep{}, g, func(config.Set, int, int) bool { return true })
	if err != nil || res.Total != 5 || len(res.Removed) != 4 {
		t.Fatalf("forced forget = %+v, %v", res, err)
	}
	if snaps, err := e.Snapshots(ctx); err != nil || len(snaps) != 1 {
		t.Fatalf("after forget: %d snapshots, %v", len(snaps), err)
	}

	before, err := e.List(ctx, "packs")
	if err != nil {
		t.Fatal(err)
	}
	if err := retention.Prune(ctx, e, base, "crit", "0", g); err != nil {
		t.Fatalf("prune: %v", err)
	}
	after, err := e.List(ctx, "packs")
	if err != nil || len(after) >= len(before) {
		t.Fatalf("packs %d -> %d, %v: prune deleted nothing", len(before), len(after), err)
	}
	if _, err := e.Check(ctx, "--read-data"); err != nil {
		t.Fatalf("check after prune: %v", err)
	}
	pct, high, err := retention.Unused(ctx, e)
	if err != nil {
		t.Fatalf("unused: %v", err)
	}
	t.Logf("packs %d -> %d, unused %.2f%% (high %v)", len(before), len(after), pct, high)
	r, err := retention.ReadRecord(base, "crit")
	if err != nil || r.LastPrune.IsZero() || len(r.Forgot["crit"].IDs) != 4 {
		t.Fatalf("record = %+v, %v", r, err)
	}
}

// TestTripwireCLI, through the CLI: a forged snapshot and a mass
// deletion each block forget and prune (exit 13) until the ack file is
// touched, and forget refuses to remove more than 25% without --force, which
// needs a terminal.
func TestTripwireCLI(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	v := vfySetup(t)
	x, base, remote, c := v.runCLI, v.base, v.remote, v.c
	crit := vfySet(t, c, "crit")
	for range 3 {
		vfyBackup(t, c, crit, "nas")
	}
	vfyReadBack(t, v) // forget needs every pack read back
	code, out := x.run("verify")
	runExpect(t, "verify", code, out, 0) // and a green structural check and read-data subset
	ack := filepath.Join(base, "state", "tripwire.ack")

	// a failed listing is never "all present": nothing is deleted, no block, and tick retries the transport failure
	engFault(t, base, "serve", faultTransport)
	for _, cmd := range []string{"forget", "prune"} {
		code, out := x.run(cmd)
		runExpect(t, cmd+" with a failed listing", code, out, 10, "WARN  deletion check: repo crit: could not list the snapshots", "transport failure", "FAIL  deletion check: not finished")
	}
	engFault(t, base, "serve", "")

	vfyBackup(t, c, crit, "other")
	for _, cmd := range []string{"forget", "prune"} {
		code, out := x.run(cmd)
		runExpect(t, cmd+" after a forged snapshot", code, out, 13, `host "other"`, "deletes BLOCKED")
	}
	runWrite(t, ack, "", 0o600)
	vfyReadBack(t, v)
	// 4 same-day snapshots: restic keeps the newest (daily) and the oldest (yearly), so 2 of 5 is over 25%
	code, out = x.run("forget")
	runExpect(t, "forget after ack", code, out, 1, "OK    deletion check: recorded snapshots and packs still there", "would delete 2 of 5", "--ask")

	e, err := engine.New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := e.Snapshots(ctx, "--host", "nas", "--tag", "crit")
	if err != nil || len(snaps) != 4 {
		t.Fatalf("nas snapshots = %d, %v", len(snaps), err)
	}
	for _, s := range snaps[:2] {
		if err := os.Remove(filepath.Join(remote, "offsite", "restic-crit", "snapshots", s.ID)); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"forget", "prune"} {
		code, out = x.run(cmd)
		runExpect(t, cmd+" after a mass deletion", code, out, 13, "2 of 5 recorded snapshots", "deletes BLOCKED")
	}
	code, out = x.run("status")
	runExpect(t, "status while blocked", code, out, 0, "deletion check: deletes BLOCKED", "are missing and this tool did not delete them")

	runWrite(t, ack, "", 0o600)
	code, out = x.run("status") // without the run lock it only reads: the ack waits for the next audit
	runExpect(t, "status after ack", code, out, 0, "deletion check: deletes BLOCKED; your review is noted")
	vfyBackup(t, c, crit, "nas")
	vfyBackup(t, c, crit, "nas")
	vfyReadBack(t, v)
	code, out = x.run("forget")
	runExpect(t, "forget over 25%", code, out, 1, "would delete 2 of 5")
	// no controlling terminal, as under cron
	force := x.cmd(x.cfg, "forget", "--ask")
	force.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	b, _ := force.CombinedOutput() // the exit code is checked below
	runExpect(t, "forget --force without a terminal", force.ProcessState.ExitCode(), string(b), 2, "needs a terminal")
	// the person at the terminal confirms
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }, Verified: func(string) error { return nil }}
	if res, err := retention.Forget(ctx, e, base, crit, c.Retention.Default, g, func(config.Set, int, int) bool { return true }); err != nil || len(res.Removed) != 2 {
		t.Fatalf("confirmed forget = %+v, %v", res, err)
	}
	code, out = x.run("prune")
	runExpect(t, "prune", code, out, 0, "OK    prune repo crit")
	code, out = x.run("restore-test")
	runExpect(t, "drill", code, out, 0, "OK    restore-test set crit: snapshot ", ": 2 files equal the source, 0 skipped", "WARN  recovery kit crit")
	// every file over restore_test_max_bytes: nothing is compared, which is no proof of a restore
	b, err = os.ReadFile(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, strings.Replace(string(b), "reread_cycle_weeks = 2", "reread_cycle_weeks = 2\nrestore_test_max_bytes = 100", 1), 0o600)
	code, out = x.run("restore-test")
	runExpect(t, "drill with every file over restore_test_max_bytes", code, out, 1, "FAIL  restore-test set crit: nothing compared: 0 skipped; check restore_test_max_bytes and the source")
}

// TestDeleteGates checks the delete gates through the CLI: forget waits for a
// green structural check and read-data subset, and a repacking prune reads
// back what it wrote (the packs it replaced are gone for good).
func TestDeleteGates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	v := vfySetup(t)
	x, base, c := v.runCLI, v.base, v.c
	// T = 1: the read-data check reads every pack, so one corrupted pack fails it
	b, err := os.ReadFile(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, strings.Replace(string(b), "reread_cycle_weeks = 2", "reread_cycle_weeks = 2\nfull_reread_repos = [\"crit\"]", 1), 0o600)
	vfyReadBack(t, v)
	refused := "FAIL  forget set crit: retention: repo crit refused: nothing is deleted until a structure check and a reread have passed: "

	code, out := x.run("forget")
	runExpect(t, "forget before any verify", code, out, 1, refused+"no structure check yet: run verify")
	code, out = x.run("verify")
	runExpect(t, "verify", code, out, 0, "OK    repo crit reread 1/1")
	code, out = x.run("forget")
	runExpect(t, "forget after a green verify", code, out, 0, "OK    forget set crit: removed 0 of 1 snapshots")

	// the largest pack holds file data: the structural check passes, the read-data check does not
	var pack string
	var size int64
	_ = filepath.WalkDir(filepath.Join(v.remote, "offsite", "restic-crit", "data"), func(p string, d os.DirEntry, err error) error {
		if fi, ierr := d.Info(); err == nil && ierr == nil && fi.Mode().IsRegular() && fi.Size() > size {
			pack, size = p, fi.Size()
		}
		return err
	})
	orig, err := os.ReadFile(pack)
	if err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Clone(orig)
	for i := len(flipped) / 2; i < len(flipped)/2+16; i++ {
		flipped[i] ^= 0xff
	}
	runWrite(t, pack, string(flipped), 0o600)
	code, out = x.run("verify")
	runExpect(t, "verify with a corrupted pack", code, out, 1, "FAIL  repo crit reread 1/1")
	code, out = x.run("forget")
	runExpect(t, "forget after a failed read-data check", code, out, 1, refused+"the last reread 1/1 failed")
	runWrite(t, pack, string(orig), 0o600)
	code, out = x.run("verify")
	runExpect(t, "verify after repair", code, out, 0, "OK    repo crit reread 1/1")
	code, out = x.run("forget")
	runExpect(t, "forget after a green verify again", code, out, 0, "OK    forget set crit: removed 0 of 1 snapshots")

	// a pack shared by a kept and a forgotten snapshot: a repacking prune rewrites it
	crit := vfySet(t, c, "crit")
	src := crit.Paths[0]
	engWriteTree(t, src, map[string]int{"keep.bin": 512 << 10, "churn.bin": 1 << 20})
	vfyBackup(t, c, crit, "nas")
	engWriteTree(t, src, map[string]int{"churn.bin": 1 << 20})
	vfyBackup(t, c, crit, "nas")
	vfyReadBack(t, v)
	e, err := engine.New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }, Verified: func(string) error { return nil }}
	if res, err := retention.Forget(ctx, e, base, crit, config.Keep{Daily: 1}, g, func(config.Set, int, int) bool { return true }); err != nil || len(res.Removed) != 2 {
		t.Fatalf("forget = %+v, %v", res, err)
	}
	// a second repo, pruned after crit
	b, err = os.ReadFile(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, strings.Replace(string(b), "[bandwidth]", "[repos.main]\nremote = \"offsite/restic-main\"\n[bandwidth]", 1)+
		"[[set]]\nname = \"main\"\nrepo = \"main\"\npaths = [\""+filepath.Dir(src)+"/main\"]\n", 0o600)
	code, out = x.run("init", "main")
	runExpect(t, "init main", code, out, 0)
	runWrite(t, filepath.Join(base, "state", "seed", "main.json"), `{"k":1,"n":1}`, 0o600)
	// every new file reads back as garbage, as a corrupted upload would: hashsum gives no
	// sum, so each file is read again with cat
	engFault(t, base, "hashsum", "out\ngarbage\n")
	engFault(t, base, "cat", "out\ngarbage\n")
	code, out = x.run("prune", "--max-repack-size", "1G")
	runExpect(t, "repacking prune with corrupted new packs", code, out, 1, "OK    prune repo crit: unused packs deleted, up to 1G repacked",
		"CRIT  repo crit: ", "written by the repacking prune are damaged (content does not match the checksum): data/",
		"the packs they replaced are already deleted for good: run \"restic repair packs\" on them, then start a backup",
		"FAIL  repo crit read-back after repack")
	if strings.Contains(out, "prune repo main") {
		t.Errorf("repo main was pruned after the CRIT on repo crit:\n%s", out)
	}
}
