package retention

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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

func ok() bool { return false }

func green(string) error { return nil }

var good = Guard{SeedComplete: true, Blocked: ok, Verified: green}

// red is a repo whose last read-data subset failed.
var red = Guard{SeedComplete: true, Blocked: ok, Verified: func(repo string) error {
	if repo != "crit" {
		panic("verified asked for repo " + repo)
	}
	return errors.New("the last reread 1/4 failed")
}}

const dryDefault = "forget --dry-run --json --group-by host,paths --tag crit --keep-daily 14 --keep-weekly 4 --keep-monthly 12 --keep-yearly 2 --keep-tag pre-upgrade"

// groups is restic forget --dry-run --json output: one group keeping k1-k3, removing r1; one keeping k4, removing r2.
const groups = `[{"host":"nas","paths":["/a"],"keep":[{"id":"k1"},{"id":"k2"},{"id":"k3"}],"remove":[{"id":"r1"}]},
{"host":"nas","paths":["/b"],"keep":[{"id":"k4"}],"remove":[{"id":"r2"}]}]`

func TestForget(t *testing.T) {
	set := config.Set{Name: "crit", Repo: "crit"}
	custom := set
	custom.Retention = &config.Keep{Daily: 60, Yearly: 5}
	yes := func(s config.Set, removed, kept int) bool { return s.Name == "crit" && removed == 2 && kept == 4 }
	no := func(config.Set, int, int) bool { return false }
	never := func(config.Set, int, int) bool { panic("confirm asked under the threshold") }
	tests := []struct {
		name    string
		set     config.Set
		guard   Guard
		confirm func(config.Set, int, int) bool
		files   map[string]string
		code    int    // exitcode of the error; OK for none
		errHas  string // substring of the error
		calls   []string
		removed []string
	}{
		{name: "seed not complete", set: set, guard: Guard{Blocked: ok, Verified: green}, code: exitcode.Fail, errHas: "initial backup"},
		{name: "no tripwire", set: set, guard: Guard{SeedComplete: true, Verified: green}, code: exitcode.Fail, errHas: "no deletion or verification check"},
		{name: "no verification", set: set, guard: Guard{SeedComplete: true, Blocked: ok}, code: exitcode.Fail, errHas: "verification"},
		{
			name: "tripwire blocked", set: set, guard: Guard{SeedComplete: true, Blocked: func() bool { return true }, Verified: green},
			code: exitcode.Tripwire, errHas: "BLOCKED",
		},
		{name: "last subset failed", set: set, guard: red, code: exitcode.Fail, errHas: "repo crit refused: nothing is deleted until a structure check and a reread have passed: the last reread 1/4 failed"},
		{name: "nothing matches", set: set, guard: good, calls: []string{"unlock", dryDefault}},
		{
			name: "nothing to remove", set: set, guard: good, files: map[string]string{"forget.out": `[{"keep":[{"id":"k1"}],"remove":null}]`},
			calls: []string{"unlock", dryDefault},
		},
		{
			name: "25% is allowed", set: set, guard: good, confirm: never,
			files: map[string]string{"forget.out": `[{"keep":[{"id":"k1"},{"id":"k2"},{"id":"k3"}],"remove":[{"id":"r1"}]}]`},
			calls: []string{"unlock", dryDefault, "forget -- r1"}, removed: []string{"r1"},
		},
		{
			name: "over 25% across groups refused", set: set, guard: good, files: map[string]string{"forget.out": groups},
			code: exitcode.Fail, errHas: "would delete 2 of 6", calls: []string{"unlock", dryDefault}, removed: []string{"r1", "r2"},
		},
		{
			name: "over 25% confirmed", set: set, guard: good, confirm: yes, files: map[string]string{"forget.out": groups},
			calls: []string{"unlock", dryDefault, "forget -- r1 r2"}, removed: []string{"r1", "r2"},
		},
		{
			name: "over 25% declined", set: set, guard: good, confirm: no, files: map[string]string{"forget.out": groups},
			code: exitcode.Fail, errHas: "not confirmed; set skipped", calls: []string{"unlock", dryDefault}, removed: []string{"r1", "r2"},
		},
		{
			name: "set policy replaces default", set: custom, guard: good,
			calls: []string{"unlock", "forget --dry-run --json --group-by host,paths --tag crit --keep-daily 60 --keep-weekly 0 --keep-monthly 0 --keep-yearly 5 --keep-tag pre-upgrade"},
		},
		{
			name: "stale lock left", set: set, guard: good, files: map[string]string{"unlock.exit": "11"},
			code: exitcode.Locked, calls: []string{"unlock"},
		},
		{
			name: "bad json", set: set, guard: good, files: map[string]string{"forget.out": "not json"},
			code: exitcode.Fail, errHas: "parse", calls: []string{"unlock", dryDefault},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, dir := fake(t, tt.files)
			base := t.TempDir()
			res, err := Forget(context.Background(), e, base, tt.set, config.Default().Retention.Default, tt.guard, tt.confirm)
			if exitcode.Code(err) != tt.code || (err != nil && !strings.Contains(err.Error(), tt.errHas)) {
				t.Fatalf("err = %v (code %d), want code %d containing %q", err, exitcode.Code(err), tt.code, tt.errHas)
			}
			if errors.Is(err, errUnverified) != (tt.name == "last subset failed") { // only the verification refusal wraps it
				t.Errorf("errors.Is(%v, errUnverified) wrong", err)
			}
			if got := calls(t, dir); !slices.Equal(got, tt.calls) {
				t.Errorf("calls =\n%q\nwant\n%q", got, tt.calls)
			}
			if res != nil && !slices.Equal(res.Removed, tt.removed) {
				t.Errorf("removed = %q, want %q", res.Removed, tt.removed)
			}
			r, err := ReadRecord(base, "crit")
			if err != nil {
				t.Fatal(err)
			}
			executed := len(tt.calls) > 0 && strings.HasPrefix(tt.calls[len(tt.calls)-1], "forget -- ")
			if f := r.Forgot["crit"]; (len(f.IDs) > 0) != executed || !slices.Equal(f.IDs, tt.removed) && executed {
				t.Errorf("record = %+v, want forgot ids %q only when forget ran", r, tt.removed)
			}
		})
	}
}

// TestRefused uses the kept counts of real restic 0.19.1 over 13 monthly
// forgets of daily snapshots (default policy): 4, 17, 18, ... 27, 26 kept of 32-61.
func TestRefused(t *testing.T) {
	tests := []struct {
		name              string
		total, kept, last int
		want              bool
	}{
		{"first forget, 25%", 4, 3, 0, false},
		{"first forget, over 25%", 5, 3, 0, true},
		{"monthly, kept grows", 32, 17, 4, false},
		{"monthly, steady", 53, 26, 25, false},
		{"monthly, kept dips", 55, 26, 27, false},
		{"monthly, 75% kept", 40, 15, 20, false},
		{"policy cut to a week", 40, 14, 20, true},
	}
	for _, tt := range tests {
		if got := refused(tt.total, tt.kept, tt.last); got != tt.want {
			t.Errorf("%s: refused(%d, %d, %d) = %v, want %v", tt.name, tt.total, tt.kept, tt.last, got, tt.want)
		}
	}
}

func TestForgetBaseline(t *testing.T) {
	base := t.TempDir()
	set := config.Set{Name: "crit", Repo: "crit"}
	keep := config.Default().Retention.Default
	// nothing removed still records the baseline (4 kept)
	e, _ := fake(t, map[string]string{"forget.out": `[{"keep":[{"id":"k1"},{"id":"k2"},{"id":"k3"},{"id":"k4"}],"remove":null}]`})
	if _, err := Forget(context.Background(), e, base, set, keep, good, nil); err != nil {
		t.Fatal(err)
	}
	// a month later: 3 of 6 removed, 3 kept of the last 4: 75%, allowed unconfirmed
	e, _ = fake(t, map[string]string{"forget.out": `[{"keep":[{"id":"k1"},{"id":"k5"},{"id":"k6"}],"remove":[{"id":"k2"},{"id":"k3"},{"id":"k4"}]}]`})
	if _, err := Forget(context.Background(), e, base, set, keep, good, nil); err != nil {
		t.Fatal(err)
	}
	if r, err := ReadRecord(base, "crit"); err != nil || r.Forgot["crit"].Kept != 3 || len(r.Forgot["crit"].IDs) != 3 {
		t.Fatalf("record = %+v, %v", r, err)
	}
}

func TestPrune(t *testing.T) {
	tests := []struct {
		name  string
		guard Guard
		files map[string]string
		code  int
		calls []string
	}{
		{name: "seed not complete", guard: Guard{Blocked: ok, Verified: green}, code: exitcode.Fail},
		{name: "tripwire blocked", guard: Guard{SeedComplete: true, Blocked: func() bool { return true }, Verified: green}, code: exitcode.Tripwire},
		{name: "not verified", guard: red, code: exitcode.Fail},
		{name: "delete-only after unlock", guard: good, calls: []string{"unlock", "prune --max-repack-size 0"}},
		{
			name: "prune fails", guard: good, files: map[string]string{"prune.exit": "1"}, code: exitcode.Fail,
			calls: []string{"unlock", "prune --max-repack-size 0"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, dir := fake(t, tt.files)
			base := t.TempDir()
			err := Prune(context.Background(), e, base, "crit", "0", tt.guard)
			if exitcode.Code(err) != tt.code {
				t.Fatalf("err = %v (code %d), want code %d", err, exitcode.Code(err), tt.code)
			}
			if got := calls(t, dir); !slices.Equal(got, tt.calls) {
				t.Errorf("calls = %q, want %q", got, tt.calls)
			}
			r, err := ReadRecord(base, "crit")
			if err != nil {
				t.Fatal(err)
			}
			if r.LastPrune.IsZero() != (tt.calls == nil) {
				t.Errorf("last prune = %v, want set once prune starts", r.LastPrune)
			}
		})
	}
}

func TestUnused(t *testing.T) {
	const tail = "remaining:            18 blobs / 394.562 KiB\nunused size after prune: %s\n\n"
	tests := []struct {
		name string
		out  string
		pct  float64
		high bool
		err  bool
	}{
		{name: "high", out: strings.Replace(tail, "%s", "586.035 KiB (49.92% of remaining size)", 1), pct: 49.92, high: true},
		{name: "zero", out: strings.Replace(tail, "%s", "0 B (0.00% of remaining size)", 1)},
		{name: "at threshold", out: strings.Replace(tail, "%s", "1 GiB (15.00% of remaining size)", 1), pct: 15},
		{name: "missing line", out: "remaining: 0 blobs / 0 B\n", err: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pct, high, err := parseUnused([]byte(tt.out))
			if (err != nil) != tt.err || pct != tt.pct || high != tt.high {
				t.Errorf("= %v, %v, %v; want %v, %v, err %v", pct, high, err, tt.pct, tt.high, tt.err)
			}
		})
	}

	e, dir := fake(t, map[string]string{"prune.out": strings.Replace(tail, "%s", "1 MiB (20.50% of remaining size)", 1)})
	pct, high, err := Unused(context.Background(), e)
	if err != nil || pct != 20.5 || !high {
		t.Errorf("Unused = %v, %v, %v", pct, high, err)
	}
	if got := calls(t, dir); !slices.Equal(got, []string{"prune --dry-run --max-repack-size 0"}) {
		t.Errorf("calls = %q", got)
	}
}
