package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

var day0 = time.Date(2026, 10, 25, 6, 0, 0, 0, time.UTC) // a Sunday

func TestSubsetCoversEveryPartOncePerCycle(t *testing.T) {
	for _, n := range []int{1, 4, 52} {
		seen := map[int]bool{}
		for i := range n {
			s := subset(day0.Add(time.Duration(i)*week), n)
			if s < 1 || s > n {
				t.Errorf("subset %d of %d", s, n)
			}
			seen[s] = true
		}
		if len(seen) != n {
			t.Errorf("one cycle covers %d of %d subsets", len(seen), n)
		}
	}
}

func packs(sizes ...int64) []Pack {
	ps := make([]Pack, len(sizes))
	for i, s := range sizes {
		ps[i] = Pack{ID: string(rune('a' + i)), Size: s, Time: day0.Add(time.Duration(i) * time.Hour)}
	}
	return ps
}

func TestSpotCheckSamplesTheLastDayOfUploads(t *testing.T) {
	ps := packs(make([]int64, 72)...) // one pack an hour over three days
	got := spotCheck(ps)
	seen := map[string]bool{}
	for _, p := range got {
		if !p.Time.After(ps[71].Time.Add(-24 * time.Hour)) {
			t.Errorf("pack of %s is not of the last day of uploads", p.Time)
		}
		seen[p.ID] = true
	}
	if len(got) != spotPacks || len(seen) != spotPacks {
		t.Errorf("sampled %d packs, %d of them distinct; want %d", len(got), len(seen), spotPacks)
	}
	if !slices.IsSortedFunc(ps, func(a, b Pack) int { return a.Time.Compare(b.Time) }) {
		t.Error("the caller's packs were reordered") // ReadBack takes the oldest unverified one from them
	}
	if few := spotCheck(ps[:3]); len(few) != 3 {
		t.Errorf("3 packs: sampled %d", len(few))
	}
	if none := spotCheck(nil); len(none) != 0 {
		t.Errorf("no packs: sampled %v", none)
	}
}

func TestParseEntryRejectsMalformedLines(t *testing.T) {
	tests := []struct {
		line string
		ok   bool
	}{
		{"main\t3/52\t2026-10-25T06:00:00Z\tok", true},
		{"main\t3/52\t2026-10-25T06:00:00Z\tfail", true},
		{"main\t3/52\t2026-10-25T06:00:00Z\tmaybe", false},
		{"main\t0/52\t2026-10-25T06:00:00Z\tok", false},
		{"main\t53/52\t2026-10-25T06:00:00Z\tok", false},
		{"main\t3/52\t2026-10-25\tok", false},
		{"main\t3/52\t2026-10-25T06:0", false}, // torn by a crash
		{"", false},
	}
	for _, tt := range tests {
		if _, ok := parseEntry(tt.line); ok != tt.ok {
			t.Errorf("parseEntry(%q) ok = %v, want %v", tt.line, ok, tt.ok)
		}
	}
}

func ent(repo string, n, t int, at time.Time, ok bool) entry {
	return entry{repo: repo, n: n, t: t, at: at, ok: ok}
}

func TestNextRepeatsAFailedSubsetAndNeverSkipsOne(t *testing.T) {
	now := day0.Add(3 * week)
	this := subset(now, 52)
	tests := []struct {
		name string
		es   []entry
		want int
	}{
		{"no history", nil, this},
		{"last passed", []entry{ent("main", 7, 52, day0, true)}, 8},
		{"last passed T wraps", []entry{ent("main", 52, 52, day0, true)}, 1},
		{"last failed: retry it", []entry{ent("main", 7, 52, day0, false)}, 7},
		{"failed, retry passed, next week moves on", []entry{ent("main", 7, 52, day0, false), ent("main", 7, 52, day0.Add(week), true)}, 8},
		{"other repo failed", []entry{ent("main", 9, 52, day0, true), ent("crit", 7, 52, day0.Add(week), false)}, 10},
		{"failure under old T", []entry{ent("main", 7, 104, day0, false)}, this},
	}
	for _, tt := range tests {
		if got := next(tt.es, "main", 52, now); got != tt.want {
			t.Errorf("%s: next = %d, want %d", tt.name, got, tt.want)
		}
	}
}

func TestCoverageIsTheAgeOfTheOldestSubset(t *testing.T) {
	tests := []struct {
		name string
		t    int
		es   []entry
		now  time.Time
		want int
	}{
		{"no attempts", 3, nil, day0, -1},
		{"never passed counts from first attempt", 3, []entry{ent("m", 1, 3, day0, false)}, day0.Add(5 * week), 5},
		{"all passed", 2, []entry{ent("m", 1, 2, day0, true), ent("m", 2, 2, day0.Add(week), true)}, day0.Add(3 * week), 3},
		{"one missing", 2, []entry{ent("m", 1, 2, day0, true), ent("m", 1, 2, day0.Add(2*week), true)}, day0.Add(3 * week), 3},
		{"latest pass counts", 1, []entry{ent("m", 1, 1, day0, true), ent("m", 1, 1, day0.Add(4*week), true)}, day0.Add(5 * week), 1},
		{"failure does not count", 1, []entry{ent("m", 1, 1, day0, true), ent("m", 1, 1, day0.Add(4*week), false)}, day0.Add(5 * week), 5},
		{"other repo and T ignored", 1, []entry{ent("x", 1, 1, day0, true), ent("m", 1, 2, day0, true)}, day0.Add(5 * week), -1},
		{"partial week floors", 1, []entry{ent("m", 1, 1, day0, true)}, day0.Add(week + 6*24*time.Hour), 1},
	}
	for _, tt := range tests {
		if got := coverageWeeks(tt.es, "m", tt.t, tt.now); got != tt.want {
			t.Errorf("%s: coverage = %d weeks, want %d", tt.name, got, tt.want)
		}
	}
}

func TestReadIDsIgnoresTornLines(t *testing.T) {
	p := filepath.Join(t.TempDir(), "v.txt")
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	if err := os.WriteFile(p, []byte(a+"\nnot-an-id\n"+b+"\n"+"ccc"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err := readIDs(p)
	if err != nil || len(ids) != 2 || !ids[a] || !ids[b] {
		t.Errorf("readIDs = %v, %v", ids, err)
	}
	if ids, err := readIDs(p + ".missing"); err != nil || len(ids) != 0 {
		t.Errorf("missing file: %v, %v", ids, err)
	}
}

// fakeRepo is a Repo whose restic is engine's testdata/fake-restic exiting with code.
func fakeRepo(t *testing.T, code string) *Repo {
	t.Helper()
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Bandwidth.Timetable = "00:00,25M"
	c.Verify.SubsetT = 4
	r, err := New(c, "main")
	if err != nil {
		t.Fatal(err)
	}
	if r.Engine.Restic, err = filepath.Abs("../engine/testdata/fake-restic"); err != nil {
		t.Fatal(err)
	}
	r.Engine.Env = append(r.Engine.Env, "FAKE_DIR="+t.TempDir(), "FAKE_EXIT="+code)
	return r
}

// setExit makes r's fake restic exit with code from now on.
func setExit(r *Repo, code string) { r.Engine.Env = append(r.Engine.Env, "FAKE_EXIT="+code) } // the last one wins

func TestRotateAdvancesOnlyAfterAPass(t *testing.T) {
	r := fakeRepo(t, "0")
	n := subset(day0, 4)
	after := n%4 + 1
	for i, step := range []struct {
		exit string
		want int
	}{{"1", n}, {"1", n}, {"0", n}, {"0", after}, {"0", after%4 + 1}} {
		setExit(r, step.exit)
		label, err := r.Rotate(context.Background(), day0.Add(time.Duration(i)*week))
		if want := strconv.Itoa(step.want) + "/4"; label != want || (err != nil) != (step.exit == "1") {
			t.Fatalf("week %d: checked %s, %v; want %s", i, label, err, want)
		}
	}
	// the fourth subset has not passed since the first attempt
	if w, err := r.CoverageWeeks(day0.Add(5 * week)); err != nil || w != 5 {
		t.Errorf("coverage = %d weeks, %v; want 5", w, err)
	}
}

func TestRotateFailsWhenASubsetIsOlderThanTheCycle(t *testing.T) {
	r := fakeRepo(t, "1")
	if _, err := r.Rotate(context.Background(), day0); err == nil || errors.Is(err, errCoverage) {
		t.Errorf("first failure: %v, want another error than errCoverage", err)
	}
	setExit(r, "0")
	if _, err := r.Rotate(context.Background(), day0.Add(5*week)); !errors.Is(err, errCoverage) || exitcode.Code(err) != exitcode.Fail {
		t.Errorf("a pass after 5 weeks of a 4-week cycle: %v, want errCoverage", err)
	}
}

func TestRotateReadsPackDataPastTheCache(t *testing.T) {
	r := fakeRepo(t, "0")
	dir := t.TempDir()
	r.Engine.Env = append(r.Engine.Env, "FAKE_DIR="+dir)
	args := func() []string {
		label, err := r.Rotate(context.Background(), day0)
		if err != nil {
			t.Fatalf("rotate %s: %v", label, err)
		}
		b, err := os.ReadFile(filepath.Join(dir, "args"))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	part := args()
	if i := slices.Index(part, "--read-data-subset"); i < 0 || part[i+1] != strconv.Itoa(subset(day0, 4))+"/4" || slices.Contains(part, "--with-cache") {
		t.Errorf("subset args = %q", part)
	}
	r.Verify.FullRead = []string{"main"}
	if full := args(); !slices.Contains(full, "--read-data") || slices.Contains(full, "--with-cache") {
		t.Errorf("full read args = %q", full)
	}
}

func TestCheckOfALockedRepoIsNotCritical(t *testing.T) {
	err := fakeRepo(t, "11").Check(context.Background())
	if exitcode.Code(err) != exitcode.Locked || Critical(err) {
		t.Errorf("code %d, critical %v (%v)", exitcode.Code(err), Critical(err), err)
	}
}

// The fake rclone plays one step per call: ok (the full body), eofN (N bytes,
// then rclone's "unexpected EOF") or down.
func TestMatchesTellsTruncationFromADroppedConnection(t *testing.T) {
	const body = "hello world"
	sum := sha256.Sum256([]byte(body))
	id := hex.EncodeToString(sum[:])
	tests := []struct {
		name  string
		steps string
		ok    bool
		code  int // exitcode of the error; OK for none
	}{
		{"intact", "ok", true, exitcode.OK},
		{"whole body of other content", "other", false, exitcode.OK},
		{"truncated: short twice at the same byte", "eof5 eof5", false, exitcode.OK},
		{"connection dropped mid-read, then answered", "eof5 ok", true, exitcode.OK},
		{"connection dropped mid-read and stayed down", "eof5 down", false, exitcode.Transport},
		{"short at different bytes", "eof5 eof7", false, exitcode.Transport},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			script := `#!/bin/sh
n=$(cat "$D/n" 2>/dev/null || echo 0); n=$((n+1)); echo $n >"$D/n"
set -- $STEPS; shift $((n-1)); step=$1
case $step in
ok) cat "$D/body";;
other) echo "hellO world";;
eof*) head -c "${step#eof}" "$D/body"; echo "Failed to cat: unexpected EOF" >&2; exit 1;;
*) echo "Failed to cat: dial tcp: connection refused" >&2; exit 1;;
esac
`
			for name, data := range map[string]string{"rclone": script, "body": body} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			r := fakeRepo(t, "0")
			r.Engine.Rclone = filepath.Join(dir, "rclone")
			r.Engine.Env = append(r.Engine.Env, "D="+dir, "STEPS="+tt.steps)
			ok, err := r.matches(context.Background(), "data/x", id)
			if ok != tt.ok || exitcode.Code(err) != tt.code {
				t.Errorf("matches = %v, %v (code %d); want %v, code %d", ok, err, exitcode.Code(err), tt.ok, tt.code)
			}
		})
	}
}

// Lines that are not "<sha256>  <requested path>" are ignored, and what rclone
// gave no sum for comes back to be read one by one.
func TestHashsumReportsEachRequestedPathOnce(t *testing.T) {
	a, b, c := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
	pa, pb, pc := "data/aa/"+a, "data/bb/"+b, "index/"+c
	dir := t.TempDir()
	script := `#!/bin/sh
cat >"$D/stdin"
echo "$A  $PA"
echo "garbage"
echo "$Z  $PB"
echo "$A  data/aa/other"
echo "$Z  $PA"
echo "ERROR : $PC: failed" >&2
exit 1
`
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte(script), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	r := fakeRepo(t, "0")
	r.Engine.Rclone = filepath.Join(dir, "rclone")
	r.Engine.Env = append(r.Engine.Env, "D="+dir, "A="+a, "Z="+strings.Repeat("0", 64), "PA="+pa, "PB="+pb, "PC="+pc)
	got := map[string]bool{}
	left, err := r.hashsum(context.Background(), []string{pa, pb, pc}, func(p string, ok bool) error {
		got[p] = ok
		return nil
	})
	if err != nil || !slices.Equal(left, []string{pc}) || len(got) != 2 || !got[pa] || got[pb] {
		t.Errorf("hashsum: left %q, %v; recorded %v", left, err, got)
	}
	if in, _ := os.ReadFile(filepath.Join(dir, "stdin")); string(in) != pa+"\n"+pb+"\n"+pc+"\n" {
		t.Errorf("stdin = %q", in)
	}
	// a failing record stops the read and is the error
	stop := errors.New("disk full")
	if _, err := r.hashsum(context.Background(), []string{pa, pb, pc}, func(string, bool) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("record error: %v", err)
	}
}

func TestRcloneFailuresMapToExitCodes(t *testing.T) {
	r := fakeRepo(t, "0")
	r.Engine.Rclone = filepath.Join(t.TempDir(), "rclone")
	if err := os.WriteFile(r.Engine.Rclone, []byte("#!/bin/sh\necho \"$ERR\" >&2\nexit $RC\n"), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	for _, tt := range []struct {
		rc, stderr string
		want       int
	}{
		{"0", "", exitcode.OK},
		{"1", "CRITICAL: x: account requires 2FA - please run: rclone config reconnect inxt:): refresh token: Unauthorized (status 401)", exitcode.Auth},
		{"1", "CRITICAL: x: refresh token: Payment Required (status 402)", exitcode.Auth},
		{"1", "Failed to cat: dial tcp: connection refused", exitcode.Transport},
		{"3", "directory not found", exitcode.Fail},
		{"4", "object not found", exitcode.Fail},
	} {
		r.Engine.Env = append(r.Engine.Env, "ERR="+tt.stderr, "RC="+tt.rc) // the last ones win
		if err := r.Rclone(context.Background(), nil, io.Discard, "cat", "inxt:x"); exitcode.Code(err) != tt.want {
			t.Errorf("exit %s, %q: code %d (%v), want %d", tt.rc, tt.stderr, exitcode.Code(err), err, tt.want)
		}
	}
}

// Nothing is deleted from a repo that is not green (retention.Guard.Verified).
func TestGreenNeedsTheLastCheckAndTheLastRereadToPass(t *testing.T) {
	ctx := context.Background()
	r := fakeRepo(t, "0")
	at := func(n int) time.Time { return day0.Add(time.Duration(n) * week) }
	for _, s := range []struct {
		name string
		do   func()
		want bool
	}{
		{"nothing recorded", func() {}, false},
		{"check passed, no reread yet", func() { _ = r.Check(ctx) }, false},
		{"reread passed", func() { _, _ = r.Rotate(ctx, at(0)) }, true},
		{"check failed", func() { setExit(r, "1"); _ = r.Check(ctx) }, false},
		{"check passed again", func() { setExit(r, "0"); _ = r.Check(ctx) }, true},
		{"reread failed", func() { setExit(r, "1"); _, _ = r.Rotate(ctx, at(1)) }, false},
		{"reread passed again", func() { setExit(r, "0"); _, _ = r.Rotate(ctx, at(2)) }, true},
		{"a locked repo stops both", func() { setExit(r, "11"); _ = r.Check(ctx); _, _ = r.Rotate(ctx, at(3)) }, true},
		{"a signal stops both", func() {
			setExit(r, "1")
			gone, cancel := context.WithCancel(ctx)
			cancel()
			_ = r.Check(gone)
			_, _ = r.Rotate(gone, at(3))
		}, true},
		{"another repo's reread failed", func() {
			other := *r
			other.Name = "crit"
			setExit(&other, "1")
			_, _ = other.Rotate(ctx, at(3))
		}, true},
	} {
		s.do()
		if err := r.Green(); (err == nil) != s.want {
			t.Fatalf("%s: Green = %v, want green %v", s.name, err, s.want)
		}
	}
}
