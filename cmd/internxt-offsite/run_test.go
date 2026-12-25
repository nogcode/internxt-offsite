package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/notify"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// fake rclones failing with stderr lines captured from rclone 1.76.0 against a fake gateway
const (
	loginRejected = `echo 'CRITICAL: Failed to create file system for "inxt:": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)' >&2; exit 1`
	networkDown   = `echo 'CRITICAL: Failed to create file system for "inxt:": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": dial tcp 127.0.0.1:443: connect: connection refused' >&2; exit 1`
)

// fakeRemote is c's Remote with the sh script rclone as its rclone.
func fakeRemote(t *testing.T, c *config.Config, rclone string) *transport.Remote {
	t.Helper()
	script(t, filepath.Join(c.General.BaseDir, "bin"), "rclone", rclone)
	return transport.NewRemote(c)
}

// onWrite calls fn once a fake tool writes to the FIFO it makes at path.
func onWrite(t *testing.T, path string, fn func()) {
	t.Helper()
	mustDo(t, syscall.Mkfifo(path, 0o600))
	go func() {
		_, _ = os.ReadFile(path)
		fn()
	}()
}

// The watchdog tests run on synctest's clock, with the real probe interval and limit.

func TestWatchStopsTheActionWhenTheRemoteIsGone(t *testing.T) {
	boom := errors.New("restic failed")
	untilStopped := func(ctx context.Context) error {
		<-ctx.Done()
		return engine.ErrInterrupted
	}
	for _, tt := range []struct {
		name, rclone string
		fn           func(context.Context) error
		wantCode     int
		wantErr      error
	}{
		{"remote answers: the action's own error", "echo '[]'", func(ctx context.Context) error {
			time.Sleep(2 * downAfter)
			return cmp.Or(ctx.Err(), boom)
		}, exitcode.Fail, boom},
		{"network down", networkDown, untilStopped, exitcode.Transport, errRemoteDown},
		{"failure of no known class", "exit 3", untilStopped, exitcode.Transport, errRemoteDown},
		{"login rejected", loginRejected, untilStopped, exitcode.Auth, errRemoteDown},
		{"action done all the same", networkDown, func(ctx context.Context) error { <-ctx.Done(); return nil }, exitcode.OK, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &env{remote: fakeRemote(t, testConfig(t), tt.rclone)}
				ctx, cancel := context.WithTimeout(context.Background(), 10*downAfter)
				defer cancel()
				start := time.Now()
				err := e.watch(ctx, tt.fn)
				if exitcode.Code(err) != tt.wantCode || !errors.Is(err, tt.wantErr) || ctx.Err() != nil {
					t.Errorf("code %d (%v), want %d", exitcode.Code(err), err, tt.wantCode)
				}
				if d := time.Since(start); d < downAfter {
					t.Errorf("stopped after %s, before the limit", d)
				}
			})
		})
	}
}

// The seed's Sunday verify nests a watch in the run's: when the outer one trips, the inner returns the same class.
func TestWatchNestedKeepsTheCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &env{remote: fakeRemote(t, testConfig(t), loginRejected)}
		inner := *e
		inner.downAfter = time.Hour // the outer watchdog trips first
		var innerErr error
		err := e.watch(context.Background(), func(ctx context.Context) error {
			innerErr = inner.watch(ctx, func(ctx context.Context) error {
				<-ctx.Done()
				return engine.ErrInterrupted
			})
			return innerErr
		})
		for _, err := range []error{innerErr, err} {
			if exitcode.Code(err) != exitcode.Auth || !errors.Is(err, errRemoteDown) {
				t.Errorf("code %d: %v", exitcode.Code(err), err)
			}
		}
	})
}

// Failed probes on both sides of a good one never add up to the limit.
func TestWatchGoodProbeEndsTheOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := testConfig(t)
		e := &env{remote: fakeRemote(t, c, `[ -e "$0.down" ] && exit 1; echo '[]'`)}
		down := e.remote.Rclone + ".down"
		if err := e.watch(context.Background(), func(ctx context.Context) error {
			for range 2 {
				mustDo(t, os.WriteFile(down, nil, 0o600))
				time.Sleep(downAfter * 2 / 3)
				mustDo(t, os.Remove(down))
				time.Sleep(2 * probeEvery)
			}
			return ctx.Err()
		}); err != nil {
			t.Fatalf("two short outages tripped the watchdog: %v", err)
		}
	})
}

// A login rejected mid-action is the exit code and the report of both callers of watch.
func TestLoginRejectedMidAction(t *testing.T) {
	for name, act := range map[string]func(context.Context, *env) int{
		"run": func(ctx context.Context, e *env) int { return runAction(ctx, e, e.c.Sets) },
		"withRemote": withRemote(func(ctx context.Context, e *env) int {
			_ = os.WriteFile(e.remote.Rclone+".down", nil, 0o600)
			<-ctx.Done()
			return exitcode.Fail
		}),
	} {
		t.Run(name, func(t *testing.T) {
			c := testConfig(t, "data")
			remote := fakeRemote(t, c, `[ -e "$0.down" ] || { echo '[]'; exit 0; }; `+loginRejected)
			// restic (the run's unlock) takes the login down and hangs
			script(t, filepath.Join(c.General.BaseDir, "bin"), "restic", `touch "${0%/*}/rclone.down"; exec sleep 60`)
			e := &env{c: c, remote: remote, w: io.Discard, report: &state.Report{}, probeEvery: time.Millisecond, downAfter: time.Millisecond}
			if code := act(context.Background(), e); code != exitcode.Auth || e.report.Error == "" {
				t.Errorf("code %d, report %+v, want code %d", code, e.report, exitcode.Auth)
			}
		})
	}
}

// A login rejected at the start ends an action before it does anything.
func TestLoginRejectedAtTheStart(t *testing.T) {
	c := testConfig(t, "data")
	e := &env{c: c, remote: fakeRemote(t, c, loginRejected), w: io.Discard, report: &state.Report{}}
	code := withRemote(func(context.Context, *env) int { t.Error("the action ran"); return exitcode.OK })(context.Background(), e)
	if code != exitcode.Auth || e.report.Error == "" {
		t.Errorf("withRemote: code %d, report %+v", code, e.report)
	}
	e.report = &state.Report{}
	if code := runAction(context.Background(), e, c.Sets); code != exitcode.Auth || e.report.Error == "" || len(e.report.Sets) != 0 {
		t.Errorf("run: code %d, report %+v", code, e.report)
	}
}

// A failed set lets the run go on with exit 3, unless its cause would fail every later set too.
func TestSetFailure(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(live)
	cancel()
	coded := func(code int) error { return &exitcode.Error{Code: code, Err: errors.New("x")} }
	for i, tt := range []struct {
		ctx        context.Context
		err        error
		wantCode   int
		wantAborts bool
	}{
		{live, errors.New("hook failed"), exitcode.Partial, false},
		{live, coded(exitcode.Partial), exitcode.Partial, false},
		{live, coded(exitcode.Locked), exitcode.Locked, false},
		{live, coded(exitcode.Transport), exitcode.Transport, true},
		{live, errors.Join(errors.New("post hook"), coded(exitcode.Transport)), exitcode.Transport, true},
		{live, coded(exitcode.Auth), exitcode.Auth, true},
		{live, fmt.Errorf("restic: %w", engine.ErrInterrupted), exitcode.Fail, true},
		{done, errors.New("hook killed"), exitcode.Fail, true},
	} {
		if code, ab := setCode(tt.ctx, tt.err), aborts(tt.ctx, tt.err); code != tt.wantCode || ab != tt.wantAborts {
			t.Errorf("%d: %v: code %d, aborts %v; want %d, %v", i, tt.err, code, ab, tt.wantCode, tt.wantAborts)
		}
	}
}

type ping struct {
	check, rid string
	code       int // -1: start
}

// fakeNotifier keeps the pings; like the real one it sends none on a cancelled context.
type fakeNotifier struct{ calls []ping }

func (f *fakeNotifier) Start(ctx context.Context, check, rid string) error {
	return f.Finish(ctx, check, rid, -1)
}

func (f *fakeNotifier) Finish(ctx context.Context, check, rid string, code int) error {
	if ctx.Err() == nil {
		f.calls = append(f.calls, ping{check, rid, code})
	}
	return ctx.Err()
}

// The outcome is reported and pinged under the start's run id, also when a signal stopped the action.
func TestSessionReportsAndPings(t *testing.T) {
	c, n := testConfig(t), &fakeNotifier{}
	e := &env{c: c, w: io.Discard, n: n}
	ctx, cancel := context.WithCancel(context.Background())
	if code := e.session(ctx, "run", notify.CheckDaily, func(_ context.Context, e *env) int {
		e.report.Error = "x"
		cancel()
		return exitcode.Transport
	}); code != exitcode.Transport {
		t.Errorf("code %d", code)
	}
	if len(n.calls) != 2 || n.calls[0] != (ping{notify.CheckDaily, n.calls[0].rid, -1}) || n.calls[1] != (ping{notify.CheckDaily, n.calls[0].rid, exitcode.Transport}) {
		t.Fatalf("pings %+v", n.calls)
	}
	// Healthchecks takes only a UUID; a wrong bit shows only in some of the random ones
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for i, id := 0, n.calls[0].rid; i < 100; i, id = i+1, runID() {
		if !uuid.MatchString(id) {
			t.Fatalf("run id %q", id)
		}
	}
	files, _ := filepath.Glob(filepath.Join(state.ReportDir(c.General.BaseDir), "*-run.json"))
	var r state.Report
	if len(files) != 1 || state.Read(files[0], &r) != nil || r.ExitCode != exitcode.Transport || r.Error != "x" || r.Start.IsZero() || r.End.Before(r.Start) {
		t.Errorf("reports %q: %+v", files, r)
	}

	e.session(context.Background(), "run", "", func(context.Context, *env) int { return exitcode.OK })
	if len(n.calls) != 2 {
		t.Errorf("a session without a check pinged: %+v", n.calls)
	}
}

// fakeActions replaces the bodies of tickActions for the test, keeping the real checks.
func fakeActions(t *testing.T, fake func(ctx context.Context, name string, e *env) int) {
	t.Helper()
	saved := tickActions
	t.Cleanup(func() { tickActions = saved })
	tickActions = map[string]tickAction{}
	for name, a := range saved {
		a.fn = func(ctx context.Context, e *env) int { return fake(ctx, name, e) }
		tickActions[name] = a
	}
}

func at(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.DateTime, s)
	mustDo(t, err)
	return v
}

func TestTickRunsWhatIsDue(t *testing.T) {
	c := testConfig(t, "data")
	base := c.General.BaseDir
	c.Schedule = config.Schedule{Run: "30 4 * * *", Verify: "0 6 * * 0", Maintenance: "0 6 1 * *", MaxRetries: 2}
	c.Bandwidth.Connections = 4
	const (
		fatalPartial = -1 // a set hit restic exit 1
		stopped      = -2 // SIGTERM came meanwhile
	)
	var ctx context.Context
	var reboot context.CancelFunc
	var ran []string
	var codes map[string]int
	fakeActions(t, func(_ context.Context, name string, e *env) int {
		ran = append(ran, fmt.Sprintf("%s/%d", name, e.c.Bandwidth.Connections))
		if codes[name] == fatalPartial {
			e.fatal = true
			return exitcode.Partial
		}
		if codes[name] == stopped {
			reboot()
			return exitcode.Fail
		}
		return codes[name]
	})
	reports := 0
	for _, s := range []struct {
		name, at string // at "": when the last step planned its retry
		codes    map[string]int
		want     []string
		wantCode int
	}{
		{"never ran: transport stops the tick; no maintenance while seeding", "2026-10-27 10:00:00", map[string]int{schedule.Run: exitcode.Transport}, []string{"run/4"}, exitcode.Transport},
		{"the skipped verify is still due", "2026-10-27 10:10:00", map[string]int{schedule.Verify: exitcode.Fail}, []string{"verify/4"}, exitcode.Fail},
		{"the retry, with one connection less", "", nil, []string{"run/3"}, exitcode.OK},
		{"nothing due", "2026-10-27 12:00:00", nil, nil, exitcode.OK},
		{"next slot", "2026-10-28 04:31:00", nil, []string{"run/4"}, exitcode.OK},
		{"partial run", "2026-10-29 04:31:00", map[string]int{schedule.Run: exitcode.Partial}, []string{"run/4"}, exitcode.Partial},
		{"it waits for the next slot", "2026-10-29 12:00:00", nil, nil, exitcode.OK},
		{"partial run with restic exit 1", "2026-10-30 04:31:00", map[string]int{schedule.Run: fatalPartial}, []string{"run/4"}, exitcode.Partial},
		{"it is retried", "", nil, []string{"run/3"}, exitcode.OK},
		{"stopped by a reboot", "2026-10-31 04:31:00", map[string]int{schedule.Run: stopped}, []string{"run/4"}, exitcode.Fail},
		{"it goes on after it", "2026-10-31 04:46:00", nil, []string{"run/4"}, exitcode.OK},
		{"stopped again and again", "2026-11-02 04:31:00", map[string]int{schedule.Run: stopped}, []string{"run/4"}, exitcode.Fail},
		{"first retry", "", map[string]int{schedule.Run: stopped}, []string{"run/4"}, exitcode.Fail},
		{"last retry", "", map[string]int{schedule.Run: stopped}, []string{"run/4"}, exitcode.Fail},
		{"no more until the next slot, only the verify still due", "2026-11-02 05:46:00", nil, []string{"verify/4"}, exitcode.OK},
		{"next slot after it", "2026-11-03 04:31:00", nil, []string{"run/4"}, exitcode.OK},
	} {
		st, err := schedule.Load(base)
		mustDo(t, err)
		now := st[schedule.Run].NextRetry.UTC()
		if s.at != "" {
			now = at(t, s.at)
		}
		ran, codes = nil, s.codes
		ctx, reboot = context.WithCancel(context.Background())
		err = tick(ctx, c, io.Discard, now)
		reboot()
		if !slices.Equal(ran, s.want) || exitcode.Code(err) != s.wantCode {
			t.Fatalf("%s: ran %q, err %v; want %q, code %d", s.name, ran, err, s.want, s.wantCode)
		}
		reports += len(ran)
	}
	if files, _ := filepath.Glob(filepath.Join(state.ReportDir(base), "*.json")); len(files) != reports {
		t.Errorf("%d reports of %d actions", len(files), reports)
	}
}

// While seeding, the verify slot inside the seed window runs within the run,
// before its tranches, and is not due again after it.
func TestTickRunsVerifyInsideTheSeedRun(t *testing.T) {
	c := testConfig(t, "data") // no seed state: seeding
	c.Schedule = config.Schedule{Run: "30 4 * * *", Verify: "0 6 * * 0", Maintenance: "0 6 1 * *", MaxRetries: 2}
	var ran []string
	fakeActions(t, func(ctx context.Context, name string, e *env) int {
		ran = append(ran, name)
		if name == schedule.Run && e.beforeSeeds != nil {
			e.beforeSeeds(ctx)
			ran = append(ran, "seeds")
		}
		return exitcode.OK
	})
	mustDo(t, schedule.Save(c.General.BaseDir, schedule.State{
		schedule.Run:    {LastStart: at(t, "2026-10-31 04:30:10")},
		schedule.Verify: {LastStart: at(t, "2026-10-25 06:00:10")},
	}))
	for _, s := range []struct {
		at   string
		want []string
	}{
		{"2026-11-01 04:30:05", []string{"run", "verify", "seeds"}}, // Sunday
		{"2026-11-01 10:00:00", nil},                                // the run ended early: verify is not due again
		{"2026-11-02 03:45:00", nil},
		{"2026-11-02 04:30:05", []string{"run", "seeds"}}, // Monday: no verify slot in the window
	} {
		ran = nil
		if err := tick(context.Background(), c, io.Discard, at(t, s.at)); err != nil || !slices.Equal(ran, s.want) {
			t.Fatalf("%s: ran %q, %v; want %q", s.at, ran, err, s.want)
		}
	}
}

func TestQuotaGate(t *testing.T) {
	selected := []config.Set{{Name: "crit", Repo: "crit"}, {Name: "photos", Repo: "main"}, {Name: "extra", Repo: "crit"}}
	used := func(pct int) string { return fmt.Sprintf(`echo '{"total":100,"used":%d}'`, pct) }
	for _, tt := range []struct {
		name, rclone string
		wantCode     int
		wantClosed   bool // no tranches
		wantSets     []string
	}{
		{"at the first limit", used(quotaNoTranches), exitcode.OK, false, []string{"crit", "photos", "extra"}},
		{"over it: no tranches", used(quotaNoTranches + 1), exitcode.Quota, true, []string{"crit", "photos", "extra"}},
		{"over the second: first repo only", used(quotaFirstRepo + 1), exitcode.Quota, true, []string{"crit", "extra"}},
		{"unknown: alert, back up all", "exit 1", exitcode.Fail, false, []string{"crit", "photos", "extra"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			x := &runState{env: &env{remote: fakeRemote(t, testConfig(t), tt.rclone), w: io.Discard, report: &state.Report{}}}
			var got []string
			for _, s := range x.quota(context.Background(), selected) {
				got = append(got, s.Name)
			}
			if !slices.Equal(got, tt.wantSets) || x.worst != tt.wantCode || x.closed != tt.wantClosed {
				t.Errorf("sets %q, code %d, closed %v", got, x.worst, x.closed)
			}
			if len(x.report.Sets) != len(selected)-len(got) {
				t.Errorf("report misses the sets left out: %+v", x.report.Sets)
			}
		})
	}
}

// seedRun is a run that seeds the set big, one tranche per file of files, with
// a fake restic and the given percentage of the remote used.
func seedRun(t *testing.T, restic string, usedPct int, files ...string) (*runState, func(context.Context) error) {
	t.Helper()
	c, src := testConfig(t), t.TempDir()
	for _, f := range files {
		mustDo(t, os.MkdirAll(filepath.Dir(filepath.Join(src, f)), 0o700))
		mustDo(t, os.WriteFile(filepath.Join(src, f), make([]byte, 50), 0o600))
	}
	c.Seed.TrancheTarget = config.Duration(time.Nanosecond)
	s := config.Set{Name: "big", Repo: "main", Paths: []string{src}}
	script(t, filepath.Join(c.General.BaseDir, "bin"), "restic", restic)
	eng, err := engine.New(c, "main")
	mustDo(t, err)
	x := &runState{
		env:   &env{c: c, remote: fakeRemote(t, c, fmt.Sprintf(`echo '{"total":100,"used":%d}'`, usedPct)), w: io.Discard, report: &state.Report{}},
		store: seed.Store{BaseDir: c.General.BaseDir}, window: time.Now().Add(time.Hour),
	}
	return x, func(ctx context.Context) error { return x.tranches(ctx, eng, s, &sets.Prepared{Paths: s.Paths}) }
}

// Batch 2 of 2 is cut twice, by a signal and by the end of the window. Batch 1
// stays committed, the next run goes on at batch 2 and each cut upload counts as orphans.
func TestSeedCutMidUpload(t *testing.T) {
	uploading := filepath.Join(t.TempDir(), "uploading")
	x, tranches := seedRun(t, `case "$*" in
*seed-partial*) echo run >> "${0%/*}/batch1"; echo '{"message_type":"summary","snapshot_id":"5ca1ab1e"}' ;;
*) echo '{"message_type":"status","seconds_elapsed":1,"bytes_done":4096}'; echo > '`+uploading+`'; exec sleep 60 ;;
esac`, 0, "a/f", "b/f")
	ctx, cancel := context.WithCancel(context.Background())
	onWrite(t, uploading, cancel)
	err := tranches(ctx)
	st, serr := x.store.State("big")
	if !errors.Is(err, engine.ErrInterrupted) || serr != nil || st.K != 1 || st.N != 2 || st.OrphanBytes != 4096 || x.closed {
		t.Fatalf("signal: err %v, state %+v (%v), closed %v", err, st, serr, x.closed)
	}
	if len(x.report.Sets) != 1 { // batch 1; jobs adds the failure
		t.Errorf("signal: report %+v", x.report.Sets)
	}

	x.window = time.Now().Add(2 * time.Second) // time enough to start restic
	err = tranches(context.Background())
	st, serr = x.store.State("big")
	if err != nil || serr != nil || st.K != 1 || st.OrphanBytes != 2*4096 || !x.closed {
		t.Fatalf("window end: err %v, state %+v (%v), closed %v", err, st, serr, x.closed)
	}
	if rs := x.report.Sets; len(rs) != 2 || rs[1].Status != "cut" || *rs[1].Seed != (state.Seed{K: 2, N: 2}) || rs[1].Seconds <= 0 {
		t.Errorf("window end: report %+v", rs)
	}
	if b, err := os.ReadFile(filepath.Join(x.c.General.BaseDir, "bin", "batch1")); string(b) != "run\n" {
		t.Errorf("batch 1 uploads: %q, %v", b, err)
	}
}

// The gate counts a tranche's bytes on disk; when those do not fit, a dry run
// (which leaves out excluded and already uploaded data) decides.
func TestSeedQuotaGateMeasuresTheBatch(t *testing.T) {
	for name, tt := range map[string]struct{ added, wantK int }{
		"fits once measured": {15, 1},
		"does not fit":       {16, 0},
	} {
		t.Run(name, func(t *testing.T) {
			x, tranches := seedRun(t, fmt.Sprintf(`case "$*" in
*--dry-run*) echo '{"message_type":"summary","data_added":%d}' ;;
*) echo '{"message_type":"summary","snapshot_id":"5ca1ab1e"}' ;;
esac`, tt.added), quotaNoTranches-15, "f")
			err := tranches(context.Background())
			st, serr := x.store.State("big")
			if err != nil || serr != nil || st.K != tt.wantK || len(x.report.Sets) != tt.wantK || x.closed != (tt.wantK == 0) {
				t.Errorf("err %v, state %+v (%v), closed %v, report %+v", err, st, serr, x.closed, x.report.Sets)
			}
		})
	}
}

// A tick that finds the lock held leaves tick.log alone: a long run would fill it with skips.
func TestTickLockedIsQuiet(t *testing.T) {
	c := testConfig(t)
	lock, err := schedule.Acquire(c.General.BaseDir)
	mustDo(t, err)
	defer lock.Close()
	f, err := os.Create(filepath.Join(t.TempDir(), "tick.log"))
	mustDo(t, err)
	defer f.Close()
	stdout := os.Stdout
	os.Stdout = f
	err = cmdTick(c, nil)
	os.Stdout = stdout
	if fi, serr := f.Stat(); err != nil || serr != nil || fi.Size() != 0 {
		t.Errorf("tick = %v, log %v %v", err, fi, serr)
	}
}
