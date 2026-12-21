package retention

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// fake returns an Engine running testdata/fake-restic and its scratch dir;
// files maps "<subcommand>.out" or "<subcommand>.exit" to content.
func fake(t *testing.T, files map[string]string) (*engine.Engine, string) {
	t.Helper()
	c := config.Default()
	c.General.BaseDir = "/base"
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	e, err := engine.New(c, "crit")
	if err != nil {
		t.Fatal(err)
	}
	if e.Restic, err = filepath.Abs("testdata/fake-restic"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e.Env = append(e.Env, "FAKE_DIR="+dir)
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return e, dir
}

// calls returns the subcommand lines the fake logged.
func calls(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "log"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

// deleted returns the IDs restic forget was told to delete: every forget that is no dry run.
func deleted(t *testing.T, dir string) []string {
	t.Helper()
	var ids []string
	for _, c := range calls(t, dir) {
		if f := strings.Fields(c); f[0] == "forget" && !slices.Contains(f, "--dry-run") {
			ids = append(ids, f[slices.Index(f, "--")+1:]...)
		}
	}
	return ids
}

// dryRun is restic forget --dry-run --json output: one group keeps kept
// snapshots, another loses the removed ones.
func dryRun(kept int, removed ...string) map[string]string {
	type snap struct {
		ID string `json:"id"`
	}
	type group struct {
		Keep   []snap `json:"keep"`
		Remove []snap `json:"remove"`
	}
	groups := []group{{Keep: slices.Repeat([]snap{{"k"}}, kept)}, {}}
	for _, id := range removed {
		groups[1].Remove = append(groups[1].Remove, snap{id})
	}
	b, _ := json.Marshal(groups)
	return map[string]string{"forget.out": string(b)}
}

func unblocked() bool { return false }

func green(string) error { return nil }

var good = Guard{SeedComplete: true, Blocked: unblocked, Verified: green}

// refusing guards: each lacks one condition for a delete.
var refusing = []struct {
	name  string
	guard Guard
	code  int
	is    error
}{
	{"initial backup not complete", Guard{Blocked: unblocked, Verified: green}, exitcode.Fail, nil},
	{"no deletion check", Guard{SeedComplete: true, Verified: green}, exitcode.Fail, nil},
	{"no verification", Guard{SeedComplete: true, Blocked: unblocked}, exitcode.Fail, nil},
	{"deletes blocked", Guard{SeedComplete: true, Blocked: func() bool { return true }, Verified: green}, exitcode.Tripwire, nil},
	{"repo not verified", Guard{SeedComplete: true, Blocked: unblocked, Verified: func(repo string) error {
		if repo == "crit" {
			return errors.New("red")
		}
		return nil
	}}, exitcode.Fail, errUnverified},
}

var (
	set  = config.Set{Name: "photos", Repo: "crit"}
	keep = config.Keep{Daily: 1, Weekly: 2, Monthly: 3, Yearly: 4}
)

func TestGuardRefusesBeforeResticRuns(t *testing.T) {
	ctx := context.Background()
	for _, tt := range refusing {
		t.Run(tt.name, func(t *testing.T) {
			e, dir := fake(t, dryRun(100, "r1"))
			_, forget := Forget(ctx, e, t.TempDir(), set, keep, tt.guard, nil)
			prune := Prune(ctx, e, t.TempDir(), "crit", "0", tt.guard)
			for op, err := range map[string]error{"forget": forget, "prune": prune} {
				if exitcode.Code(err) != tt.code || tt.is != nil && !errors.Is(err, tt.is) {
					t.Errorf("%s: %v (code %d), want code %d, %v", op, err, exitcode.Code(err), tt.code, tt.is)
				}
			}
			if got := calls(t, dir); got != nil {
				t.Errorf("restic ran: %q", got)
			}
		})
	}
}

func TestForgetDeletesOnlyWhatTheDryRunListed(t *testing.T) {
	// asked to confirm, it must be told the real counts
	answer := func(yes bool) func(config.Set, int, int) bool {
		return func(s config.Set, removed, kept int) bool {
			if s.Name != set.Name || removed != 3 || kept != 1 {
				t.Errorf("confirm(%s, %d, %d)", s.Name, removed, kept)
			}
			return yes
		}
	}
	few, many := dryRun(100, "r1"), dryRun(1, "r1", "r2", "r3")
	tests := []struct {
		name    string
		files   map[string]string
		confirm func(config.Set, int, int) bool
		code    int
		deleted []string
	}{
		{"nothing matches", nil, nil, exitcode.OK, nil},
		{"nothing to remove", dryRun(1), nil, exitcode.OK, nil},
		{"few need no confirmation", few, answer(false), exitcode.OK, []string{"r1"}},
		{"too many", many, nil, exitcode.Fail, nil},
		{"too many, declined", many, answer(false), exitcode.Fail, nil},
		{"too many, confirmed", many, answer(true), exitcode.OK, []string{"r1", "r2", "r3"}},
		{"unreadable dry run", map[string]string{"forget.out": "not json"}, nil, exitcode.Fail, nil},
		{"snapshot without id", dryRun(100, ""), nil, exitcode.Fail, nil},
		{"locked repo", map[string]string{"forget.out": few["forget.out"], "unlock.exit": "11"}, nil, exitcode.Locked, nil},
		// the record comes first, or a crash here would make the tool's own deletes look foreign
		{"delete fails", map[string]string{"forget.out": few["forget.out"], "forget.exit": "1"}, nil, exitcode.Fail, []string{"r1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, dir := fake(t, tt.files)
			base := t.TempDir()
			_, err := Forget(context.Background(), e, base, set, keep, good, tt.confirm)
			if exitcode.Code(err) != tt.code {
				t.Errorf("err = %v (code %d), want code %d", err, exitcode.Code(err), tt.code)
			}
			if got := deleted(t, dir); !slices.Equal(got, tt.deleted) {
				t.Errorf("deleted %q, want %q", got, tt.deleted)
			}
			if r, err := ReadRecord(base, "crit"); err != nil || !slices.Equal(r.Forgot[set.Name].IDs, tt.deleted) {
				t.Errorf("record = %+v, %v; want the deleted IDs %q", r, err, tt.deleted)
			}
		})
	}
}

func TestForgetAppliesTheSetsPolicyOrTheDefault(t *testing.T) {
	own := set
	own.Retention = &config.Keep{Daily: 60, Yearly: 5}
	for _, tt := range []struct {
		set  config.Set
		want string
	}{
		{set, "--keep-daily 1 --keep-weekly 2 --keep-monthly 3 --keep-yearly 4"},
		{own, "--keep-daily 60 --keep-weekly 0 --keep-monthly 0 --keep-yearly 5"},
	} {
		e, dir := fake(t, nil)
		if _, err := Forget(context.Background(), e, t.TempDir(), tt.set, keep, good, nil); err != nil {
			t.Fatal(err)
		}
		argv := strings.Join(calls(t, dir), "\n")
		for _, want := range []string{tt.want, "--tag photos", "--group-by host,paths", "--keep-tag " + KeepTag} {
			if !strings.Contains(argv, want) {
				t.Errorf("restic calls lack %q:\n%s", want, argv)
			}
		}
	}
}

func TestRefusedComparesWithTheLastForget(t *testing.T) {
	const limit = 100 - MaxRemovePct // % that must stay
	tests := []struct {
		name              string
		total, kept, last int
		want              bool
	}{
		{"first forget, at the limit", 100, limit, 0, false},
		{"first forget, over it", 100, limit - 1, 0, true},
		{"later, at the limit of the last kept", 1000, limit, 100, false},
		{"later, over it", 1000, limit - 1, 100, true},
	}
	for _, tt := range tests {
		if got := refused(tt.total, tt.kept, tt.last); got != tt.want {
			t.Errorf("%s: refused(%d, %d, %d) = %v", tt.name, tt.total, tt.kept, tt.last, got)
		}
	}
}

// A first forget that removes nothing still sets the baseline: a month later
// losing most of the total, but none of what was kept, needs no confirmation.
func TestForgetThatRemovesNothingSetsTheBaseline(t *testing.T) {
	base := t.TempDir()
	for _, files := range []map[string]string{dryRun(2), dryRun(2, "r1", "r2", "r3", "r4", "r5", "r6")} {
		e, _ := fake(t, files)
		if _, err := Forget(context.Background(), e, base, set, keep, good, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPruneIsRecordedEvenWhenItFails(t *testing.T) {
	for _, code := range []int{exitcode.OK, exitcode.Fail} {
		e, dir := fake(t, map[string]string{"prune.exit": strconv.Itoa(code)})
		base := t.TempDir()
		if err := Prune(context.Background(), e, base, "crit", "0", good); exitcode.Code(err) != code {
			t.Errorf("err = %v, want code %d", err, code)
		}
		if got := calls(t, dir); !slices.Contains(got, "prune --max-repack-size 0") {
			t.Errorf("not a delete-only prune: %q", got)
		}
		if r, err := ReadRecord(base, "crit"); err != nil || r.LastPrune.IsZero() {
			t.Errorf("exit %d: record = %+v, %v; want the prune's time", code, r, err)
		}
	}
}

func TestUnusedReadsADryRun(t *testing.T) {
	// restic 0.19.1
	line := func(pct float64) string {
		return fmt.Sprintf("remaining:            18 blobs / 394.562 KiB\nunused size after prune: 586.035 KiB (%.2f%% of remaining size)\n\n", pct)
	}
	tests := []struct {
		name, out string
		pct       float64
		high      bool
		wantErr   bool
	}{
		{"at the threshold", line(HighUnusedPct), HighUnusedPct, false, false},
		{"over it", line(HighUnusedPct + 0.5), HighUnusedPct + 0.5, true, false},
		{"no such line", "remaining: 0 blobs / 0 B\n", 0, false, true},
	}
	for _, tt := range tests {
		e, dir := fake(t, map[string]string{"prune.out": tt.out})
		pct, high, err := Unused(context.Background(), e)
		if (err != nil) != tt.wantErr || pct != tt.pct || high != tt.high {
			t.Errorf("%s: %v, %v, %v; want %v, %v, error %v", tt.name, pct, high, err, tt.pct, tt.high, tt.wantErr)
		}
		if got := calls(t, dir); len(got) != 1 || !strings.Contains(got[0], "--dry-run") {
			t.Errorf("%s: not one dry run: %q", tt.name, got)
		}
	}
}
