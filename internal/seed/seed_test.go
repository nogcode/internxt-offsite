package seed

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// fakeRestic returns an engine whose dry run adds added bytes and exits with code, and its scratch dir.
func fakeRestic(t *testing.T, added, code int) (*engine.Engine, string) {
	t.Helper()
	fake, err := filepath.Abs("../engine/testdata/fake-restic")
	must(t, err)
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "stdout"), fmt.Appendf(nil, `{"message_type":"summary","data_added":%d}`+"\n", added), 0o600))
	return &engine.Engine{Restic: fake, Repo: "r", Env: []string{"FAKE_DIR=" + dir, fmt.Sprintf("FAKE_EXIT=%d", code)}}, dir
}

var opts = engine.BackupOpts{Host: "nas", Paths: []string{"/src"}}

func TestSizeIsADryRunKeptUntilItExpires(t *testing.T) {
	ctx := context.Background()
	s := Store{BaseDir: t.TempDir()}
	e, dir := fakeRestic(t, 100, exitcode.OK)
	if n, err := s.Size(ctx, e, "photos", opts); err != nil || n != 100 {
		t.Fatalf("size = %d, %v", n, err)
	}
	args, err := os.ReadFile(filepath.Join(dir, "args"))
	must(t, err)
	if !slices.Contains(strings.Split(string(args), "\n"), "--dry-run") {
		t.Errorf("not a dry run: %s", args)
	}
	// unreadable files (exit 3) still give a size
	e, _ = fakeRestic(t, 200, exitcode.Partial)
	if n, err := s.Size(ctx, e, "photos", opts); err != nil || n != 100 {
		t.Errorf("before it expires: %d, %v; want the kept 100", n, err)
	}
	must(t, s.update("photos", func(st *State) error { st.SizedAt = st.SizedAt.Add(-sizeFor); return nil }))
	if n, err := s.Size(ctx, e, "photos", opts); err != nil || n != 200 {
		t.Errorf("expired: %d, %v; want a new 200", n, err)
	}
}

func TestSizeFailsWithoutASummary(t *testing.T) {
	e, dir := fakeRestic(t, 0, exitcode.OK)
	must(t, os.Remove(filepath.Join(dir, "stdout")))
	if _, err := (Store{BaseDir: t.TempDir()}).Size(context.Background(), e, "photos", opts); err == nil {
		t.Error("want error")
	}
}

// planned returns a store with a plan of one tranche per folder of src: 2026, 2025, 2024, "odd [x]".
func planned(t *testing.T) (s Store, src string) {
	t.Helper()
	src = tree(t, file{"2024/f", 10, 300}, file{"2025/f", 10, 100}, file{"2026/f", 10, 1}, file{"odd [x]/f", 1, 500})
	s = Store{BaseDir: t.TempDir()}
	p, err := s.Plan(context.Background(), "photos", []string{src}, 2*time.Second, 5)
	must(t, err)
	if got := shape(src, p); !slices.Equal(got, []string{"10:2026", "10:2025", "10:2024", "1:odd [x]"}) {
		t.Fatalf("plan = %q", got)
	}
	return s, src
}

func TestStoredPlanStaysPut(t *testing.T) {
	ctx := context.Background()
	s, src := planned(t)
	must(t, os.WriteFile(filepath.Join(src, "2024", "g"), make([]byte, 50), 0o600))
	must(t, os.Mkdir(filepath.Join(src, "2027"), 0o700))
	// a crash after the plan was written, before its N was recorded
	must(t, os.Remove(s.statePath("photos")))
	p, err := s.Plan(ctx, "photos", []string{src}, time.Hour, 1e9)
	must(t, err)
	if got := shape(src, p); !slices.Equal(got, []string{"10:2026", "10:2025", "10:2024", "1:odd [x]"}) {
		t.Errorf("replanned: %q", got)
	}
	if st, err := s.State("photos"); err != nil || st.N != 4 {
		t.Errorf("state = %+v, %v; want N 4", st, err)
	}

	// a path in no tranche would go up whole
	other := []string{src, t.TempDir()}
	if _, err := s.Plan(ctx, "photos", other, time.Hour, 1e9); err == nil {
		t.Error("Plan for other paths: want error")
	}
	if _, err := s.Excludes("photos", 1, other); err == nil {
		t.Error("Excludes for other paths: want error")
	}
}

func TestExcludeFileHoldsBackLaterTranches(t *testing.T) {
	s, src := planned(t)
	must(t, os.Mkdir(filepath.Join(src, "2027"), 0o700)) // newer than the plan: waits for the last tranche
	for k, want := range map[int][]string{
		1: {"/2025", "/2024", `/odd \[x]`, "/2027"},
		4: nil,
	} {
		path, err := s.Excludes("photos", k, []string{src})
		must(t, err)
		data, err := os.ReadFile(path)
		must(t, err)
		var got []string
		for l := range strings.Lines(string(data)) {
			if !strings.HasPrefix(l, "#") {
				got = append(got, strings.TrimPrefix(strings.TrimSuffix(l, "\n"), src))
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("after tranche %d: excludes %q, want %q", k, got, want)
		}
	}
	if _, err := s.Excludes("unplanned", 1, []string{src}); err == nil {
		t.Error("no plan: want error")
	}
}

func TestCompleteOnlyWhenEveryTrancheLanded(t *testing.T) {
	s, src := planned(t)
	must(t, s.update("photos", func(st *State) error { st.AddedBytes, st.SizedAt = 7, time.Now(); return nil }))
	for _, k := range []int{1, 1, 3, 4} { // a retried commit is a no-op
		if ok, err := s.Complete("photos"); ok || err != nil {
			t.Errorf("complete before tranche %d landed (%v)", k, err)
		}
		must(t, s.Commit("photos", k))
		if (Tag(k, 4) == TagComplete) != (k == 4) {
			t.Errorf("tranche %d of 4 is tagged %s", k, Tag(k, 4))
		}
	}
	if ok, err := s.Complete("photos"); !ok || err != nil {
		t.Errorf("complete = %v, %v", ok, err)
	}
	if st, err := s.State("photos"); err != nil || st.AddedBytes != 0 || !st.SizedAt.IsZero() {
		t.Errorf("the size of a landed tranche is kept for the next: %+v, %v", st, err)
	}
	for _, k := range []int{3, 5} {
		if err := s.Commit("photos", k); err == nil {
			t.Errorf("commit %d after 4 of 4: want error", k)
		}
	}

	// deleting the plan starts again: the old count must not mark the new plan landed
	must(t, os.Remove(s.planPath("photos")))
	_, err := s.Plan(context.Background(), "photos", []string{src}, time.Hour, 1e9)
	must(t, err)
	if ok, err := s.Complete("photos"); ok || err != nil {
		t.Errorf("a new plan is complete at once (%v)", err)
	}
}

func TestRateIsMeasuredThenCapped(t *testing.T) {
	const mib = 1 << 20
	s := Store{BaseDir: t.TempDir()}
	rate := func(timetable string) float64 {
		t.Helper()
		r, err := s.Rate(timetable, time.Date(2026, 10, 27, 12, 0, 0, 0, time.UTC))
		must(t, err)
		return r
	}
	observe := func(added int64, d time.Duration) {
		t.Helper()
		must(t, s.Observe(&engine.Summary{DataAdded: added}, d))
	}
	// too short or too small to measure an upload
	observe(1<<40, time.Second)
	observe(1, time.Hour)
	must(t, s.Observe(nil, time.Hour))
	if off, capped := rate("off"), rate("00:00,2M"); off != DefaultRate || capped != 2*mib {
		t.Errorf("unmeasured: %v uncapped, %v under 2M", off, capped)
	}
	observe(3600*mib, time.Hour)
	if r := rate("off"); r != mib {
		t.Errorf("first sample: %v, want it as it is", r)
	}
	observe(2*3600*mib, time.Hour)
	if r := rate("off"); r <= mib || r >= 2*mib {
		t.Errorf("second sample: %v, want an average of both", r)
	}
	if r := rate("512k"); r != mib/2 {
		t.Errorf("measured above the cap: %v", r)
	}
}

func TestAdmitStartsWhatFitsOrHasTimeToSave(t *testing.T) {
	tests := []struct {
		estimate, left time.Duration
		want           bool
	}{
		{time.Minute, time.Minute, true},
		{time.Minute, -time.Hour, false},
		{100 * minStart, minStart, true}, // does not fit: the window end cuts it
		{100 * minStart, minStart - 1, false},
	}
	for _, tt := range tests {
		if got := Admit(tt.estimate, tt.left); got != tt.want {
			t.Errorf("Admit(%v, %v) = %v", tt.estimate, tt.left, got)
		}
	}
}

func TestCutAddsUpTheLostUploads(t *testing.T) {
	const rate = 1000
	s := Store{BaseDir: t.TempDir()}
	window := int64(orphanWindow / time.Second)
	var total int64
	for _, tt := range []struct{ seconds, read, want int64 }{
		{10 * window, 1 << 40, window * rate}, // only what restic had not indexed yet
		{1, 1 << 40, rate},
		{10 * window, 5, 5}, // never more than was read
	} {
		got, err := s.Cut("photos", engine.Status{SecondsElapsed: tt.seconds, BytesDone: tt.read}, rate)
		if err != nil || got != tt.want {
			t.Errorf("cut after %d s, %d bytes: %d, %v; want %d", tt.seconds, tt.read, got, err, tt.want)
		}
		total += tt.want
	}
	if st, err := s.State("photos"); err != nil || st.OrphanBytes != total {
		t.Errorf("orphan bytes = %d, %v; want %d", st.OrphanBytes, err, total)
	}
}
