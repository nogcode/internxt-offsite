package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/state"
)

func TestStatus(t *testing.T) {
	t.Setenv("PATH", t.TempDir()) // no docker: the live quota probe fails, never reaching a real proxy
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	c.Sets = []config.Set{{Name: "crit", Repo: "crit"}, {Name: "main", Repo: "crit"}, {Name: "new", Repo: "crit"}}
	t0 := time.Date(2026, 10, 1, 4, 30, 0, 0, time.UTC)
	for i, r := range []state.Report{
		{Action: "run", Start: t0, End: t0, Quota: &state.Quota{Used: 2 << 30, Limit: 10 << 30}, Verify: &state.VerifyReport{Unverified: 7}},
		{Action: "run", Start: t0.Add(time.Hour), End: t0.Add(time.Hour), ExitCode: 3, Error: "set data: hook failed\ndrift: /x is not covered", Verify: &state.VerifyReport{Unverified: 4, Mismatches: 1}},
		{Action: "verify", Start: t0.Add(-time.Hour), End: t0.Add(-time.Hour)},
	} {
		if _, err := state.WriteReport(base, &r); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := os.WriteFile(filepath.Join(state.ReportDir(base), "torn.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	for set, js := range map[string]string{"crit": `{"k":3,"n":3}`, "main": `{"k":1,"n":4,"orphan_bytes":1073741824}`} {
		if err := state.WriteFile(filepath.Join(base, "state", "seed", set+".json"), []byte(js)); err != nil {
			t.Fatal(err)
		}
	}
	if err := state.WriteFile(filepath.Join(base, "state", "tripwire.json"), []byte(`{"block_deletes":true,"time":"2026-10-01T04:30:00Z","reasons":{"x":"repo crit: snapshot 1234 not made by this tool"}}`)); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	if err := status(context.Background(), c, &b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"run          last never",
		"run          2026-10-01", ", exit 3", // newest run report
		"exit 3\n    set data: hook failed\n    drift: /x is not covered\n", // and why
		"set crit       seed-complete (3/3)",
		"set main       tranche 1/4 landed",
		"set new        not planned",
		"orphan budget: 1.0 GiB",
		"quota: 2.0 of 10.0 GiB used (20%)", "live probe failed", // fallback to the newest report with quota
		"repo crit      coverage age 0 of 52 weeks",
		"unverified packs: 4", "(1 mismatches)",
		"tripwire: deletes BLOCKED", "snapshot 1234 not made by this tool",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
}
