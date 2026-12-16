//go:build integration

package integration

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
)

// vfy is a CLI with repo crit initialised, set crit backed up and seed-complete, and reread_cycle_weeks = 2.
type vfy struct {
	*runCLI
	base, remote string // base_dir and the remote's root dir
	c            *config.Config
}

func vfySetup(t *testing.T) vfy {
	t.Helper()
	x, base, src, remote := runSetup(t)
	// one repo and one set: every restic call here is paced by --tpslimit 3
	runWrite(t, x.cfg, strings.NewReplacer("BASE", base, "SRC", src).Replace(`[general]
base_dir = "BASE"
monitored_folders = ["SRC"]
[repos.crit]
remote = "offsite/restic-crit"
[bandwidth]
speed_limits = "00:00,100M 23:59,100M"
[[set]]
name = "crit"
repo = "crit"
paths = ["SRC/crit"]
[alerts]
type = "none"
[verify]
reread_cycle_weeks = 2
`), 0o600)
	code, out := x.run("init", "crit")
	runExpect(t, "init crit", code, out, 0)
	c, err := config.Load(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range c.Sets {
		runWrite(t, filepath.Join(base, "state", "seed", s.Name+".json"), `{"k":1,"n":1}`, 0o600)
		vfyBackup(t, c, s, "nas")
	}
	return vfy{x, base, remote, c}
}

// vfyBackup backs up set s as host, the way run does for an incremental.
func vfyBackup(t *testing.T, c *config.Config, s config.Set, host string) string {
	t.Helper()
	e, err := engine.New(c, s.Repo)
	if err != nil {
		t.Fatal(err)
	}
	sum, err := e.Backup(context.Background(), engine.BackupOpts{Host: host, Tags: []string{s.Name}, Paths: s.Paths}, nil)
	if err != nil {
		t.Fatalf("backup %s as %s: %v", s.Name, host, err)
	}
	return sum.SnapshotID
}

func vfySet(t *testing.T, c *config.Config, name string) config.Set {
	t.Helper()
	i := slices.IndexFunc(c.Sets, func(s config.Set) bool { return s.Name == name })
	if i < 0 {
		t.Fatalf("no set %s", name)
	}
	return c.Sets[i]
}

// vfyLastSubset returns the last verify-subsets.tsv line of repo.
func vfyLastSubset(t *testing.T, base, repo string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(base, "state", "verify-subsets.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	var last []string
	for l := range strings.Lines(string(b)) {
		if f := strings.Split(strings.TrimSpace(l), "\t"); f[0] == repo {
			last = f
		}
	}
	if len(last) != 4 {
		t.Fatalf("no subset line for %s in\n%s", repo, b)
	}
	return last
}

// TestVerifyCLI: read-back alone catches a truncated and a
// byte-flipped pack (exit 1, critical), records neither, the rotation cursor
// stays on the failed subset and passes after the repair.
func TestVerifyCLI(t *testing.T) {
	t.Parallel()
	v := vfySetup(t)
	x, base := v.runCLI, v.base
	data := filepath.Join(v.remote, "offsite", "restic-crit", "data")
	var packs []string
	_ = filepath.WalkDir(data, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			packs = append(packs, p)
		}
		return err
	})
	if len(packs) < 2 {
		t.Fatalf("want 2 packs in crit, got %d", len(packs))
	}
	trunc, flip := packs[0], packs[1]
	orig := map[string][]byte{}
	for _, p := range []string{trunc, flip} {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		orig[p] = b
	}
	if err := os.Truncate(trunc, int64(len(orig[trunc])/2)); err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Clone(orig[flip])
	for i := len(flipped) / 2; i < len(flipped)/2+16; i++ {
		flipped[i] ^= 0xff
	}
	runWrite(t, flip, string(flipped), 0o600)

	code, out := x.run("verify")
	runExpect(t, "verify with corrupted packs", code, out, 1, "CRIT  repo crit: 2 file(s) in the remote are damaged",
		filepath.Base(trunc), filepath.Base(flip))
	verified := filepath.Join(base, "state", "verified-packs-crit.txt")
	b, err := os.ReadFile(verified)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{trunc, flip} {
		if strings.Contains(string(b), filepath.Base(p)) {
			t.Fatalf("corrupted pack %s recorded as verified", filepath.Base(p))
		}
	}
	failed := vfyLastSubset(t, base, "crit")
	if failed[3] != "fail" {
		t.Fatalf("subset after corruption = %q, want fail", failed)
	}

	// repair: the original bytes come back (as a re-upload would bring them)
	for p, data := range orig {
		runWrite(t, p, string(data), 0o600)
	}
	code, out = x.run("verify")
	runExpect(t, "verify after repair", code, out, 0, "OK    repo crit read-back: 2 packs", "OK    repo crit check",
		"OK    repo crit reread "+failed[1])
	b, err = os.ReadFile(verified)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{trunc, flip} {
		if !strings.Contains(string(b), filepath.Base(p)) {
			t.Fatalf("repaired pack %s not recorded", filepath.Base(p))
		}
	}
	if ok := vfyLastSubset(t, base, "crit"); ok[1] != failed[1] || ok[3] != "ok" {
		t.Fatalf("subset after repair = %q, want %s ok (cursor held on the failed subset)", ok, failed[1])
	}

	code, out = x.run("status")
	runExpect(t, "status", code, out, 0, "set crit       1 of 1 batches uploaded", "quota: 1.0 of 10240.0 GiB used",
		"repo crit      oldest reread: 0 weeks (limit 2)", "unverified packs: 0", "deletion check: deletes allowed")
}

// vfyReadBack records every pack on the remote as read back, which the
// verify run would do; forget and prune need it for seed-complete.
func vfyReadBack(t *testing.T, v vfy) {
	t.Helper()
	var ids strings.Builder
	_ = filepath.WalkDir(filepath.Join(v.remote, "offsite", "restic-crit", "data"), func(_ string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			ids.WriteString(d.Name() + "\n")
		}
		return err
	})
	runWrite(t, filepath.Join(v.base, "state", "verified-packs-crit.txt"), ids.String(), 0o600)
}

// TestVerifySpotWhileSeeding: a set added to a seeded repo seeds again. While
// it does, uploading comes first: verify reads back only a spot check of the
// new packs. Once the seed has landed, verify reads back everything.
func TestVerifySpotWhileSeeding(t *testing.T) {
	t.Parallel()
	v := vfySetup(t)
	x, base := v.runCLI, v.base
	src := filepath.Dir(v.c.Sets[0].Paths[0])
	cfg, err := os.ReadFile(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, string(cfg)+"\n[[set]]\nname = \"new\"\nrepo = \"crit\"\npaths = [\""+src+"/new\"]\n", 0o600)
	c, err := config.Load(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 { // two packs or more each: more than one spot check reads
		runWrite(t, filepath.Join(src, "new", "f"), "new set "+strconv.Itoa(i), 0o600)
		vfyBackup(t, c, vfySet(t, c, "new"), "nas")
	}

	code, out := x.run("verify")
	runExpect(t, "verify while new seeds", code, out, 0, "OK    repo crit read-back: 8 packs", "only a sample, the rest is read once the initial backup is uploaded")
	if strings.Contains(out, " 0 packs unverified") {
		t.Fatalf("verify while new seeds read everything back:\n%s", out)
	}
	runWrite(t, filepath.Join(base, "state", "seed", "new.json"), `{"k":1,"n":1}`, 0o600)
	code, out = x.run("verify")
	runExpect(t, "verify after new seeded", code, out, 0, "OK    repo crit read-back", " 0 packs unverified")
	if strings.Contains(out, "only a sample") {
		t.Fatalf("verify after the seed still spot checks:\n%s", out)
	}
}
