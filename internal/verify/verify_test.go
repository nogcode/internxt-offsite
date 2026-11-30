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

func TestSubset(t *testing.T) {
	w := day0.Unix() / 604800
	tests := []struct {
		now  time.Time
		t    int
		want int
	}{
		{day0, 52, int(w%52) + 1},
		{day0.Add(week), 52, int((w+1)%52) + 1},
		{day0, 1, 1},
		{time.Unix(0, 0), 52, 1},
		{time.Unix(604800*51, 0), 52, 52},
		{time.Unix(604800*52, 0), 52, 1},    // wraps to 1, never 0
		{time.Unix(604800*52-1, 0), 52, 52}, // last second of week 51
		{time.Unix(604800*300, 0), 256, 45}, // 300 % 256 + 1
	}
	for _, tt := range tests {
		if got := Subset(tt.now, tt.t); got != tt.want {
			t.Errorf("Subset(%v, %d) = %d, want %d", tt.now, tt.t, got, tt.want)
		}
	}
	// every subset comes up once per cycle
	seen := map[int]bool{}
	for i := range 52 {
		seen[Subset(day0.Add(time.Duration(i)*week), 52)] = true
	}
	if len(seen) != 52 {
		t.Errorf("one cycle covers %d subsets, want 52", len(seen))
	}
}

func packs(sizes ...int64) []Pack {
	ps := make([]Pack, len(sizes))
	for i, s := range sizes {
		ps[i] = Pack{ID: string(rune('a' + i)), Size: s, Time: day0.Add(time.Duration(i) * time.Hour)}
	}
	return ps
}

func TestPick(t *testing.T) {
	tests := []struct {
		name   string
		sizes  []int64
		budget int64
		want   int
	}{
		{"none", nil, 100, 0},
		{"all fit", []int64{10, 20, 30}, 100, 3},
		{"exact fit", []int64{50, 50, 1}, 100, 2},
		{"budget cuts", []int64{40, 40, 40}, 100, 2},
		{"first exceeds: still one", []int64{500, 1}, 100, 1},
		{"zero budget: one", []int64{1, 1}, 0, 1},
	}
	for _, tt := range tests {
		if got := pick(packs(tt.sizes...), tt.budget); len(got) != tt.want {
			t.Errorf("%s: picked %d, want %d", tt.name, len(got), tt.want)
		}
	}
}

func TestAvgUpload(t *testing.T) {
	ps := []Pack{
		{Size: 70, Time: day0.Add(-time.Hour)},
		{Size: 700, Time: day0.Add(-6 * 24 * time.Hour)},
		{Size: 7000, Time: day0.Add(-8 * 24 * time.Hour)}, // older than 7 days
	}
	if got := avgUpload(ps, day0); got != 110 {
		t.Errorf("avgUpload = %d, want 110", got)
	}
}

func TestParseEntry(t *testing.T) {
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

func TestNext(t *testing.T) {
	now := day0.Add(3 * week)
	this := Subset(now, 52)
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

func TestCoverageWeeks(t *testing.T) {
	tests := []struct {
		name string
		t    int
		es   []entry
		now  time.Time
		want int
	}{
		{"no attempts", 3, nil, day0, 0},
		{"never passed counts from first attempt", 3, []entry{ent("m", 1, 3, day0, false)}, day0.Add(5 * week), 5},
		{"all passed", 2, []entry{ent("m", 1, 2, day0, true), ent("m", 2, 2, day0.Add(week), true)}, day0.Add(3 * week), 3},
		{"one missing", 2, []entry{ent("m", 1, 2, day0, true), ent("m", 1, 2, day0.Add(2*week), true)}, day0.Add(3 * week), 3},
		{"latest pass counts", 1, []entry{ent("m", 1, 1, day0, true), ent("m", 1, 1, day0.Add(4*week), true)}, day0.Add(5 * week), 1},
		{"failure does not count", 1, []entry{ent("m", 1, 1, day0, true), ent("m", 1, 1, day0.Add(4*week), false)}, day0.Add(5 * week), 5},
		{"other repo and T ignored", 1, []entry{ent("x", 1, 1, day0, true), ent("m", 1, 2, day0, true)}, day0.Add(5 * week), 0},
		{"partial week floors", 1, []entry{ent("m", 1, 1, day0, true)}, day0.Add(week + 6*24*time.Hour), 1},
	}
	for _, tt := range tests {
		if got := coverageWeeks(tt.es, "m", tt.t, tt.now); got != tt.want {
			t.Errorf("%s: coverage = %d weeks, want %d", tt.name, got, tt.want)
		}
	}
}

func TestReadIDs(t *testing.T) {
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

func TestRotateCursor(t *testing.T) {
	ctx := context.Background()
	r := fakeRepo(t, "1")
	now := day0
	n := Subset(now, 4)
	label, err := r.Rotate(ctx, now)
	if err == nil || label != strconv.Itoa(n)+"/4" {
		t.Fatalf("failing check: %q, %v", label, err)
	}
	// a week later the failed subset is checked again: the cursor did not advance
	if label, _ := r.Rotate(ctx, now.Add(week)); label != strconv.Itoa(n)+"/4" {
		t.Fatalf("after failure: %q, want %d/4 again", label, n)
	}
	r.Engine.Env[len(r.Engine.Env)-1] = "FAKE_EXIT=0"
	if label, err := r.Rotate(ctx, now.Add(2*week)); err != nil || label != strconv.Itoa(n)+"/4" {
		t.Fatalf("retry passes: %q, %v", label, err)
	}
	if label, err := r.Rotate(ctx, now.Add(3*week)); err != nil || label != strconv.Itoa(n%4+1)+"/4" {
		t.Fatalf("after success: %q, %v; want the next subset", label, err)
	}
	b, _ := os.ReadFile(r.subsetsPath())
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 4 || !strings.HasSuffix(lines[0], "\tfail") || !strings.HasSuffix(lines[3], "\tok") ||
		!strings.HasPrefix(lines[0], "main\t"+strconv.Itoa(n)+"/4\t2026-10-25T06:00:00Z") {
		t.Errorf("verify-subsets.tsv:\n%s", b)
	}
	// the cursor finishes the cycle: no subset is skipped for the failed week
	for w := 4; w <= 5; w++ {
		if _, err := r.Rotate(ctx, now.Add(time.Duration(w)*week)); err != nil {
			t.Fatal(err)
		}
	}
	if w, err := r.CoverageWeeks(now.Add(5 * week)); err != nil || w != 3 {
		t.Errorf("coverage = %d, %v; want 3 (subset %d passed in week 2)", w, err, n)
	}

	// no subset passed in more than T weeks
	r = fakeRepo(t, "1")
	if _, err := r.Rotate(ctx, now); errors.Is(err, ErrCoverage) {
		t.Fatalf("first failure: %v", err)
	}
	if _, err := r.Rotate(ctx, now.Add(5*week)); !errors.Is(err, ErrCoverage) {
		t.Errorf("coverage past T: %v, want ErrCoverage", err)
	}
}

func TestRotateArgs(t *testing.T) {
	ctx := context.Background()
	r := fakeRepo(t, "0")
	dir := strings.TrimPrefix(r.Engine.Env[len(r.Engine.Env)-2], "FAKE_DIR=")
	args := func() []string {
		b, _ := os.ReadFile(filepath.Join(dir, "args"))
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}
	if _, err := r.Rotate(ctx, day0); err != nil {
		t.Fatal(err)
	}
	if a := args(); !slices.Equal(a[len(a)-4:], []string{"check", "--with-cache", "--read-data-subset", strconv.Itoa(Subset(day0, 4)) + "/4"}) {
		t.Errorf("subset args = %q", a)
	}
	r.Verify.FullRead = []string{"main"}
	if label, err := r.Rotate(ctx, day0); err != nil || label != "1/1" {
		t.Fatalf("full read: %q, %v", label, err)
	}
	if a := args(); !slices.Equal(a[len(a)-3:], []string{"check", "--with-cache", "--read-data"}) {
		t.Errorf("full read args = %q", a)
	}
	if err := r.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if a := args(); !slices.Equal(a[len(a)-2:], []string{"check", "--with-cache"}) || !strings.Contains(strings.Join(a, " "), "--append-only") {
		t.Errorf("check args = %q, want append-only profile", a)
	}
}

func TestCheckError(t *testing.T) {
	err := fakeRepo(t, "11").Check(context.Background())
	if exitcode.Code(err) != exitcode.Locked || Critical(err) {
		t.Errorf("check exit 11: code %d (%v)", exitcode.Code(err), err)
	}
}

// TestMatches runs matches against a fake rclone that plays one step per call:
// ok (the full body), eofN (N bytes, then rclone's "unexpected EOF") or down.
func TestMatches(t *testing.T) {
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

// TestHashsum: one rclone reads every path from stdin; a wrong sum is a mismatch,
// lines that are not "<sha256>  <requested path>" are ignored, and what rclone
// gave no sum for comes back to be read one by one.
func TestHashsum(t *testing.T) {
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

// A rejected login names the reconnect command in full; a 402 says a reconnect does not help.
func TestRcloneAuth(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "rclone"), []byte("#!/bin/sh\necho \"$ERR\" >&2\nexit 1\n"), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	r := fakeRepo(t, "0")
	r.Engine.Rclone = filepath.Join(dir, "rclone")
	conf := filepath.Join(r.BaseDir, "secrets", "rclone.conf")
	for stderr, want := range map[string]string{
		`CRITICAL: x: account requires 2FA - please run: rclone config reconnect inxt:): refresh token: Unauthorized (status 401)`: `rclone cat: Internxt login failed: run "` + r.Engine.Rclone + ` config reconnect inxt:" with RCLONE_CONFIG=` + conf + ": exit status 1\n",
		`CRITICAL: x: refresh token: Payment Required (status 402)`:                                                                "rclone cat: Internxt refused rclone access (status 402): the plan or account has no rclone access, and a reconnect does not help: exit status 1\n",
	} {
		r.Engine.Env = append(r.Engine.Env, "ERR="+stderr) // the last ERR wins
		err := r.Rclone(context.Background(), nil, io.Discard, "cat", "inxt:x")
		if exitcode.Code(err) != exitcode.Auth || !strings.HasPrefix(err.Error(), want) {
			t.Errorf("%s: %v (code %d)", stderr, err, exitcode.Code(err))
		}
	}
}

// TestGreen: deletes wait until the last structural check and the last
// read-data subset of the repo passed (retention.Guard.Verified).
func TestGreen(t *testing.T) {
	ctx := context.Background()
	r := fakeRepo(t, "0")
	exit := func(code string) { r.Engine.Env[len(r.Engine.Env)-1] = "FAKE_EXIT=" + code }
	other := func() { // another repo's failed subset is not this repo's
		f, err := openAppend(r.subsetsPath())
		if err == nil {
			_, err = f.WriteString("crit\t1/4\t2026-10-25T06:00:00Z\tfail\n")
			err = errors.Join(err, f.Close())
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	steps := []struct {
		name string
		do   func()
		want string // substring of Green's error; "" for green
	}{
		{"nothing recorded", func() {}, "no structural check recorded"},
		{"check passed", func() { _ = r.Check(ctx) }, "no read-data subset recorded"},
		{"subset passed", func() { _, _ = r.Rotate(ctx, day0) }, ""},
		{"check failed", func() { exit("1"); _ = r.Check(ctx) }, "the last structural check failed"},
		{"check passed again", func() { exit("0"); _ = r.Check(ctx) }, ""},
		{"subset failed", func() { exit("1"); _, _ = r.Rotate(ctx, day0.Add(week)) }, "the last read-data subset " + strconv.Itoa(Subset(day0, 4)%4+1) + "/4 failed"},
		{"subset passed again", func() { exit("0"); _, _ = r.Rotate(ctx, day0.Add(2*week)) }, ""},
		{"other repo failed", other, ""},
	}
	for _, s := range steps {
		s.do()
		err := r.Green()
		if (err == nil) != (s.want == "") || err != nil && !strings.Contains(err.Error(), s.want) {
			t.Fatalf("%s: Green = %v, want %q", s.name, err, s.want)
		}
	}
}
