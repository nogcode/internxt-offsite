//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/retention"
)

func TestRetention(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	addr := engFreeAddr(t)
	e, base := engSetup(t, addr)
	engStartStandIn(t, e.Rclone, t.TempDir(), addr, "ixo", "ixo-test-pass")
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
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }}
	// five same-day snapshots and keep-daily 1: removing 4 of 5 trips the 25% rule
	if _, err := retention.Forget(ctx, e, base, set, config.Keep{}, g, nil); err == nil || !strings.Contains(err.Error(), "would remove 4 of 5") {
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

// TestTripwireCLI is M5 Done through the CLI: a forged snapshot and a mass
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
	ack := filepath.Join(base, "state", "tripwire.ack")

	vfyBackup(t, c, crit, "other")
	for _, cmd := range []string{"forget", "prune"} {
		code, out := x.run(cmd)
		runExpect(t, cmd+" after a forged snapshot", code, out, 13, `host "other"`, "deletes blocked")
	}
	runWrite(t, ack, "", 0o600)
	vfyReadBack(t, v)
	// 4 same-day snapshots: restic keeps the newest (daily) and the oldest (yearly), so 2 of 5 is over 25%
	code, out := x.run("forget")
	runExpect(t, "forget after ack", code, out, 1, "OK    tripwire", "would remove 2 of 5", "--force")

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
	v.restart()
	for _, cmd := range []string{"forget", "prune"} {
		code, out = x.run(cmd)
		runExpect(t, cmd+" after a mass deletion", code, out, 13, "2 of 5 recorded snapshots", "deletes blocked")
	}
	code, out = x.run("status")
	runExpect(t, "status while blocked", code, out, 0, "tripwire: deletes BLOCKED", "disappeared outside the tool's forget")

	runWrite(t, ack, "", 0o600)
	vfyBackup(t, c, crit, "nas")
	vfyBackup(t, c, crit, "nas")
	vfyReadBack(t, v)
	code, out = x.run("forget")
	runExpect(t, "forget over 25%", code, out, 1, "would remove 2 of 5")
	// no controlling terminal, as under cron
	force := x.cmd(x.cfg, "forget", "--force")
	force.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	b, _ := force.CombinedOutput() // the exit code is checked below
	runExpect(t, "forget --force without a terminal", force.ProcessState.ExitCode(), string(b), 2, "needs a terminal")
	// the person at the terminal confirms
	g := retention.Guard{SeedComplete: true, Blocked: func() bool { return false }}
	if res, err := retention.Forget(ctx, e, base, crit, c.Retention.Default, g, func(config.Set, int, int) bool { return true }); err != nil || len(res.Removed) != 2 {
		t.Fatalf("confirmed forget = %+v, %v", res, err)
	}
	code, out = x.run("prune")
	runExpect(t, "prune", code, out, 0, "OK    prune repo crit")
	code, out = x.run("drill")
	runExpect(t, "drill", code, out, 0, "OK    drill set crit:", "WARN  escrow crit")
}
