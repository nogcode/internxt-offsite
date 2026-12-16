package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/schedule"
	"github.com/nogcode/internxt-offsite/internal/seed"
	"github.com/nogcode/internxt-offsite/internal/sets"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// rclone stderr lines captured from rclone 1.76.0 against a fake gateway
const (
	authErr      = `CRITICAL: Failed to create file system for "inxt:": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)`
	transportErr = `CRITICAL: Failed to create file system for "inxt:": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": dial tcp 127.0.0.1:443: connect: connection refused`
)

// fakeRemote is a Remote on internal/transport/testdata/rclone, which prints out and stderr and exits rc.
func fakeRemote(t *testing.T, out, stderr string, rc int) *transport.Remote {
	t.Helper()
	fake, err := filepath.Abs("../../internal/transport/testdata/rclone")
	if err != nil {
		t.Fatal(err)
	}
	r := transport.NewRemote(&config.Config{General: config.General{BaseDir: t.TempDir()}})
	r.Rclone = fake
	r.Env = append(r.Env, "FAKE_RCLONE_LOG="+filepath.Join(t.TempDir(), "rclone.log"), "FAKE_RCLONE_OUT="+out,
		"FAKE_RCLONE_ERR="+stderr, "FAKE_RCLONE_RC="+strconv.Itoa(rc))
	return r
}

func TestWatch(t *testing.T) {
	boom := errors.New("restic failed")
	// stands in for engine.Backup: runs until done or cancelled
	restic := func(d time.Duration, err error) func(context.Context) error {
		return func(ctx context.Context) error {
			select {
			case <-time.After(d):
				return err
			case <-ctx.Done():
				return fmt.Errorf("restic backup: %w", engine.ErrInterrupted)
			}
		}
	}
	tests := []struct {
		name     string
		stderr   string
		rc       int
		fn       func(context.Context) error
		wantCode int
		wantMsg  string
	}{
		{"healthy remote, success", "", 0, restic(200*time.Millisecond, nil), exitcode.OK, ""},
		{"healthy remote, restic error kept", "", 0, restic(200*time.Millisecond, boom), exitcode.Fail, ""},
		{"dead remote cancels restic", transportErr, 1, restic(time.Minute, nil), exitcode.Transport, "the remote did not answer for 50ms (rclone lsjson: exit status 1), stopped restic"},
		{"unclassified failure counts", "directory not found", 3, restic(time.Minute, nil), exitcode.Transport, "the remote did not answer"},
		{"expired login cancels restic", authErr, 1, restic(time.Minute, nil), exitcode.Auth, "rclone config reconnect inxt:"},
		{"dead remote, restic done first", transportErr, 1, restic(10*time.Millisecond, nil), exitcode.OK, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &env{remote: fakeRemote(t, "[]", tt.stderr, tt.rc), probeEvery: 10 * time.Millisecond, downAfter: 50 * time.Millisecond}
			start := time.Now()
			err := e.watch(context.Background(), tt.fn)
			if got := exitcode.Code(err); got != tt.wantCode {
				t.Fatalf("code %d (%v), want %d", got, err, tt.wantCode)
			}
			if tt.wantMsg != "" && (!errors.Is(err, errRemoteDown) || !strings.Contains(firstLine(err), tt.wantMsg)) {
				t.Errorf("error %q lacks %q", firstLine(err), tt.wantMsg)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("took %s", time.Since(start))
			}
		})
	}
}

// The seed's Sunday verify nests a watch in the run's; when the outer one trips, the inner returns the same code and hint.
func TestWatchNested(t *testing.T) {
	e := &env{remote: fakeRemote(t, "[]", authErr, 1), probeEvery: 10 * time.Millisecond, downAfter: 60 * time.Millisecond}
	var innerErr error
	err := e.watch(context.Background(), func(ctx context.Context) error {
		inner := *e
		inner.downAfter = time.Hour // the outer watchdog trips first
		innerErr = inner.watch(ctx, func(ctx context.Context) error {
			<-ctx.Done()
			return fmt.Errorf("restic check: %w", engine.ErrInterrupted)
		})
		return innerErr
	})
	for _, x := range []error{innerErr, err} {
		if exitcode.Code(x) != exitcode.Auth || !errors.Is(x, errRemoteDown) || !strings.Contains(firstLine(x), "rclone config reconnect inxt:") {
			t.Errorf("code %d: %v", exitcode.Code(x), x)
		}
	}
}

// A good Ping ends the outage: failed Pings on both sides of it never add up to downAfter.
func TestWatchReset(t *testing.T) {
	r := fakeRemote(t, "", "", 0)
	r.Rclone = filepath.Join(t.TempDir(), "rclone")
	down := r.Rclone + ".down"
	if err := os.WriteFile(r.Rclone, []byte("#!/bin/sh\n[ -e \"$0.down\" ] && exit 1\necho '[]'\n"), 0o755); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	e := &env{remote: r, probeEvery: 10 * time.Millisecond, downAfter: 500 * time.Millisecond}
	err := e.watch(context.Background(), func(ctx context.Context) error {
		for i, d := range []time.Duration{100 * time.Millisecond, 600 * time.Millisecond, 100 * time.Millisecond} {
			err := os.Remove(down)
			if i%2 == 0 {
				err = os.WriteFile(down, nil, 0o600)
			}
			if err != nil {
				return err
			}
			select {
			case <-time.After(d):
			case <-ctx.Done():
				return fmt.Errorf("restic backup: %w", engine.ErrInterrupted)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("two 100ms outages 600ms apart tripped a 500ms watchdog: %v", err)
	}
}

// A login rejected mid-action reaches the exit code of both callers of watch as 14, with the fix in the output.
func TestWatchdogAuthExit(t *testing.T) {
	for name, act := range map[string]func(context.Context, *env) int{
		"run": func(ctx context.Context, e *env) int { return runAction(ctx, e, e.c.Sets) },
		"withRemote": withRemote(func(ctx context.Context, e *env) int {
			_ = os.WriteFile(filepath.Join(e.c.General.BaseDir, "bin", "rclone.down"), nil, 0o600)
			<-ctx.Done()
			return exitcode.Fail
		}),
	} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
			c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{base}}}
			// rclone answers until bin/rclone.down exists; restic (the run's unlock) drops it and hangs
			for f, sh := range map[string]string{
				"rclone": "[ -e \"$0.down\" ] || { echo '[]'; exit 0; }\necho '" + authErr + "' >&2\nexit 1\n",
				"restic": "touch \"${0%/*}/rclone.down\"\nexec sleep 60\n",
			} {
				if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(base, "bin", f), []byte("#!/bin/sh\n"+sh), 0o755); err != nil { //nolint:gosec // test script
					t.Fatal(err)
				}
			}
			var b strings.Builder
			e := &env{c: c, remote: transport.NewRemote(c), w: &b, report: &state.Report{}, probeEvery: 10 * time.Millisecond, downAfter: 50 * time.Millisecond}
			if code := act(context.Background(), e); code != exitcode.Auth || !strings.Contains(b.String(), "connection: the remote did not answer for 50ms (rclone lsjson: Internxt login failed: run \""+filepath.Join(base, "bin", "rclone")+" config reconnect inxt:\" with RCLONE_CONFIG="+filepath.Join(base, "secrets", "rclone.conf")+": ") {
				t.Errorf("code %d, want 14 from the watchdog; output:\n%s", code, b.String())
			}
		})
	}
}

// An expired login ends verify, forget, prune, drill and maintenance with 14 before the action starts.
func TestWithRemotePreflight(t *testing.T) {
	var b strings.Builder
	e := &env{remote: fakeRemote(t, "", authErr, 1), w: &b, report: &state.Report{}}
	code := withRemote(func(context.Context, *env) int { t.Error("the action ran"); return exitcode.OK })(context.Background(), e)
	if code != exitcode.Auth || !strings.Contains(b.String(), "rclone config reconnect inxt:") {
		t.Errorf("code %d, output:\n%s", code, b.String())
	}
}

// An expired login ends the run with 14 before any set is prepared (no snapshot, no pre hook).
func TestRunPreflight(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{base}}}
	var b strings.Builder
	e := &env{c: c, remote: fakeRemote(t, "", authErr, 1), w: &b, report: &state.Report{}}
	code := runAction(context.Background(), e, c.Sets)
	if code != exitcode.Auth || strings.Contains(b.String(), "set data") ||
		!strings.HasPrefix(b.String(), "FAIL  connection: rclone lsjson: Internxt login failed: run \""+e.remote.Rclone+" config reconnect inxt:\" with RCLONE_CONFIG="+e.remote.Conf+": ") || len(e.report.Sets) != 0 {
		t.Errorf("code %d, sets %+v, output:\n%s", code, e.report.Sets, b.String())
	}
}

func TestSetCode(t *testing.T) {
	live := context.Background()
	done, cancel := context.WithCancel(live)
	cancel()
	tests := []struct {
		ctx  context.Context
		err  error
		want int
	}{
		{live, errors.New("pre hook failed"), exitcode.Partial},
		{live, &exitcode.Error{Code: exitcode.Partial, Err: errors.New("unreadable")}, exitcode.Partial},
		{live, &exitcode.Error{Code: exitcode.Locked, Err: errors.New("locked")}, exitcode.Locked},
		{live, &exitcode.Error{Code: exitcode.Transport, Err: errors.New("down")}, exitcode.Transport},
		{live, &exitcode.Error{Code: exitcode.Auth, Err: errors.New("login")}, exitcode.Auth},
		{live, fmt.Errorf("restic backup: %w", engine.ErrInterrupted), exitcode.Fail},
		{done, errors.New("hook killed"), exitcode.Fail},
	}
	for i, tt := range tests {
		if got := setCode(tt.ctx, tt.err); got != tt.want {
			t.Errorf("%d: setCode(%v) = %d, want %d", i, tt.err, got, tt.want)
		}
	}
}

type fakeNotifier struct{ calls []string }

func (f *fakeNotifier) Start(_ context.Context, check, rid string) error {
	f.calls = append(f.calls, check+" start "+rid)
	return nil
}

func (f *fakeNotifier) Finish(_ context.Context, check, rid string, code int) error {
	f.calls = append(f.calls, fmt.Sprintf("%s %d %s", check, code, rid))
	return nil
}

func TestSession(t *testing.T) {
	uuid := `[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}`
	tests := []struct {
		check string
		code  int
		want  []string // regexps of the pings
	}{
		{"daily", 0, []string{"^daily start (" + uuid + ")$", "^daily 0 " + uuid + "$"}},
		{"verify", 10, []string{"^verify start " + uuid + "$", "^verify 10 " + uuid + "$"}},
		{"", 3, nil},
	}
	for _, tt := range tests {
		base := t.TempDir()
		n := &fakeNotifier{}
		c := config.Default()
		c.General.BaseDir = base
		e := &env{c: c, w: io.Discard, n: n}
		got := e.session(context.Background(), "run", tt.check, func(_ context.Context, e *env) int {
			e.report.Error = "x"
			return tt.code
		})
		if got != tt.code || len(n.calls) != len(tt.want) {
			t.Fatalf("%q: code %d, pings %q", tt.check, got, n.calls)
		}
		for i, re := range tt.want {
			if !regexp.MustCompile(re).MatchString(n.calls[i]) {
				t.Errorf("%q: ping %d = %q, want %s", tt.check, i, n.calls[i], re)
			}
		}
		if len(n.calls) == 2 && n.calls[0][len(n.calls[0])-36:] != n.calls[1][len(n.calls[1])-36:] {
			t.Errorf("start and finish rid differ: %q", n.calls)
		}
		files, _ := filepath.Glob(filepath.Join(state.ReportDir(base), "*-run.json"))
		var r state.Report
		if len(files) != 1 || state.Read(files[0], &r) != nil || r.ExitCode != tt.code || r.Error != "x" || r.End.Before(r.Start) {
			t.Errorf("%q: report %v %+v", tt.check, files, r)
		}
	}
}

func TestTick(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{base}}}
	c.Notify.Type = "none"
	var ran []string
	codes := map[string]int{}
	const fatalPartial = -1 // a set hit restic exit 1
	saved := tickActions
	t.Cleanup(func() { tickActions = saved })
	tickActions = fakeActions(func(name string) func(context.Context, *env) int {
		return func(_ context.Context, e *env) int {
			ran = append(ran, fmt.Sprintf("%s/%d", name, e.c.Bandwidth.Connections))
			if codes[name] == fatalPartial {
				e.fatal = true
				return exitcode.Partial
			}
			return codes[name]
		}
	})
	now := time.Date(2026, 10, 27, 10, 0, 0, 0, time.Local)
	steps := []struct {
		at      time.Time
		codes   map[string]int
		want    []string
		wantErr int
	}{
		// never ran: run and verify due; maintenance waits for the seed; transport stops the tick
		{now, map[string]int{schedule.Run: exitcode.Transport}, []string{"run/4"}, exitcode.Transport},
		// verify was skipped, so it is still due
		{now.Add(10 * time.Minute), map[string]int{schedule.Verify: exitcode.Fail}, []string{"verify/4"}, exitcode.Fail},
		// the retry 30 min after the abort, with one connection less
		{now.Add(31 * time.Minute), nil, []string{"run/3"}, exitcode.OK},
		{now.Add(time.Hour), nil, nil, exitcode.OK},
		// next morning's slot
		{time.Date(2026, 10, 28, 4, 31, 0, 0, time.Local), nil, []string{"run/4"}, exitcode.OK},
		// a partial run waits for the next slot; one with restic exit 1 is retried like an abort
		{time.Date(2026, 10, 29, 4, 31, 0, 0, time.Local), map[string]int{schedule.Run: exitcode.Partial}, []string{"run/4"}, exitcode.Partial},
		{time.Date(2026, 10, 29, 5, 2, 0, 0, time.Local), nil, nil, exitcode.OK},
		{time.Date(2026, 10, 30, 4, 31, 0, 0, time.Local), map[string]int{schedule.Run: fatalPartial}, []string{"run/4"}, exitcode.Partial},
		{time.Date(2026, 10, 30, 5, 2, 0, 0, time.Local), nil, []string{"run/3"}, exitcode.OK},
	}
	for i, s := range steps {
		ran, codes = nil, s.codes
		err := tick(context.Background(), c, io.Discard, s.at)
		if !slices.Equal(ran, s.want) || exitcode.Code(err) != s.wantErr {
			t.Fatalf("step %d: ran %q, err %v; want %q, code %d", i, ran, err, s.want, s.wantErr)
		}
	}
	st, err := schedule.Load(base)
	if err != nil || st[schedule.Run].LastResult != 0 || !st[schedule.Run].NextRetry.IsZero() {
		t.Fatalf("schedule state %+v, %v", st, err)
	}
	if files, _ := filepath.Glob(filepath.Join(state.ReportDir(base), "*.json")); len(files) != 7 {
		t.Fatalf("reports %q, want 7", files)
	}
}

// fakeActions builds tickActions with fake bodies, keeping the real checks.
func fakeActions(fake func(string) func(context.Context, *env) int) map[string]tickAction {
	m := map[string]tickAction{}
	for name, a := range tickActions {
		a.fn = fake(name)
		m[name] = a
	}
	return m
}

// TestTickSundayVerify: while seeding, the verify slot inside the seed window
// runs within the run, before its tranches, and is not due again after it.
func TestTickSundayVerify(t *testing.T) {
	base := t.TempDir()
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
	c.Sets = []config.Set{{Name: "data", Repo: "main", Paths: []string{base}}} // no seed state: seeding
	c.Notify.Type = "none"
	var ran []string
	saved := tickActions
	t.Cleanup(func() { tickActions = saved })
	tickActions = fakeActions(func(name string) func(context.Context, *env) int {
		return func(ctx context.Context, e *env) int {
			ran = append(ran, name)
			if name == schedule.Run && e.beforeSeeds != nil {
				e.beforeSeeds(ctx)
				ran = append(ran, "seeds")
			}
			return exitcode.OK
		}
	})
	at := func(s string) time.Time {
		v, err := time.ParseInLocation(time.DateTime, s, time.Local)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	if err := schedule.Save(base, schedule.State{
		schedule.Run:    {LastStart: at("2026-10-31 04:30:10")},
		schedule.Verify: {LastStart: at("2026-10-25 06:00:10")},
	}); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		at   string
		want []string
	}{
		{"2026-11-01 04:30:05", []string{"run", "verify", "seeds"}}, // Sunday: verify 06:00 lies before the window end (Monday 03:30)
		{"2026-11-01 10:00:00", nil},                                // the run ended early: verify is not due again
		{"2026-11-02 03:45:00", nil},
		{"2026-11-02 04:30:05", []string{"run", "seeds"}}, // Monday: no verify slot in the window
	} {
		ran = nil
		if err := tick(context.Background(), c, io.Discard, at(s.at)); err != nil || !slices.Equal(ran, s.want) {
			t.Fatalf("%s: ran %q, %v; want %q", s.at, ran, err, s.want)
		}
	}
}

func TestQuotaGate(t *testing.T) {
	sets := []config.Set{{Name: "crit", Repo: "crit"}, {Name: "photos", Repo: "main"}, {Name: "extra", Repo: "crit"}}
	usage := func(used string) string { return `{"total":100000000000,"used":` + used + `,"free":0}` }
	tests := []struct {
		name   string
		out    string
		code   int
		closed bool
		want   []string
	}{
		{"under 85%", usage("85000000000"), exitcode.OK, false, []string{"crit", "photos", "extra"}},
		{"over 85%: no tranches", usage("86000000000"), exitcode.Quota, true, []string{"crit", "photos", "extra"}},
		{"over 95%: first repo only", usage("96000000000"), exitcode.Quota, true, []string{"crit", "extra"}},
		{"probe failed: alert, run on", `{"total":100000000000}`, exitcode.Fail, false, []string{"crit", "photos", "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			x := &runState{env: &env{remote: fakeRemote(t, tt.out, "", 0), w: io.Discard, report: &state.Report{}}}
			var got []string
			for _, s := range x.quota(context.Background(), sets) {
				got = append(got, s.Name)
			}
			if !slices.Equal(got, tt.want) || x.worst != tt.code || x.closed != tt.closed || (tt.code != exitcode.Fail) != (x.report.Quota != nil) {
				t.Errorf("sets %q, worst %d, closed %v, quota %+v", got, x.worst, x.closed, x.report.Quota)
			}
		})
	}
}

// TestTranchesCut: batch 2 of 2 is cut mid-upload. At the window end the run
// goes on without more tranches; on a signal it stops with ErrInterrupted. Either
// way batch 1 stays committed and the cut upload counts as orphans.
func TestTranchesCut(t *testing.T) {
	tests := []struct {
		name           string
		window, signal time.Duration // from the start; signal 0: none
		wantErr        error
		closed         bool
	}{
		{"window ends", time.Second, 0, nil, true},
		{"signal", time.Hour, time.Second, engine.ErrInterrupted, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base, src := t.TempDir(), t.TempDir()
			for _, d := range []string{"a", "b"} {
				if err := os.Mkdir(filepath.Join(src, d), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(src, d, "f"), []byte("data"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			// batch 1 (seed-partial) lands; batch 2 reports progress and uploads until stopped
			restic := `case "$*" in
*--dry-run*) echo 'sized without need' >&2; exit 1 ;;
*seed-partial*) echo '{"message_type":"summary","snapshot_id":"5ca1ab1e"}' ;;
*) echo '{"message_type":"status","seconds_elapsed":1,"bytes_done":4096}'; exec sleep 60 ;;
esac
`
			if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(base, "bin", "restic"), []byte("#!/bin/sh\n"+restic), 0o755); err != nil { //nolint:gosec // test script
				t.Fatal(err)
			}
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
			c.Seed.TrancheTarget = config.Duration(time.Nanosecond) // one tranche per directory
			s := config.Set{Name: "big", Repo: "main", Paths: []string{src}}
			eng, err := engine.New(c, "main")
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			x := &runState{
				env:   &env{c: c, remote: fakeRemote(t, `{"total":100,"used":0}`, "", 0), w: &b, report: &state.Report{}},
				store: seed.Store{BaseDir: base}, window: time.Now().Add(tt.window),
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.signal > 0 {
				time.AfterFunc(tt.signal, cancel)
			}
			err = x.tranches(ctx, eng, s, &sets.Prepared{Paths: s.Paths})
			st, serr := x.store.State(s.Name)
			if !errors.Is(err, tt.wantErr) || serr != nil || st.K != 1 || st.N != 2 || st.OrphanBytes != 4096 || x.closed != tt.closed ||
				strings.Contains(b.String(), "BATCH set big: batch 2/2 paused, the upload window ended; the next backup goes on (about 4096 bytes go up again)") != tt.closed {
				t.Errorf("err %v, state %+v (%v), closed %v; output:\n%s", err, st, serr, x.closed, b.String())
			}
			// the report holds the cut tranche too; on a signal jobs adds the failure
			if rs := x.report.Sets; (len(rs) == 2 && rs[1].Status == "cut" && *rs[1].Seed == state.Seed{K: 2, N: 2} && rs[1].Seconds > 0) != tt.closed {
				t.Errorf("report sets %+v", rs)
			}
		})
	}
}

// The quota gate counts a tranche's bytes on disk; when those do not fit, a dry
// run (which leaves out excluded and already uploaded data) decides.
func TestTranchesQuotaSize(t *testing.T) {
	for name, tt := range map[string]struct {
		added int
		k     int
		line  string
	}{
		"fits once measured": {10, 1, "OK    set big: snapshot 5ca1ab1e"},
		"does not fit":       {20, 0, "SKIP  set big: batch 1/1 (about 20 bytes) waits: it would fill the remote to 90% (limit 85%, now 70 bytes of 100 bytes used)"},
	} {
		t.Run(name, func(t *testing.T) {
			base, src := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(src, "f"), make([]byte, 50), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(base, "bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			restic := fmt.Sprintf(`#!/bin/sh
case "$*" in
*--dry-run*) echo '{"message_type":"summary","data_added":%d}' ;;
*) echo '{"message_type":"summary","snapshot_id":"5ca1ab1e"}' ;;
esac
`, tt.added)
			if err := os.WriteFile(filepath.Join(base, "bin", "restic"), []byte(restic), 0o755); err != nil { //nolint:gosec // test script
				t.Fatal(err)
			}
			c := config.Default()
			c.General.BaseDir = base
			c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}}
			s := config.Set{Name: "big", Repo: "main", Paths: []string{src}}
			eng, err := engine.New(c, "main")
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			x := &runState{
				env:   &env{c: c, remote: fakeRemote(t, `{"total":100,"used":70}`, "", 0), w: &b, report: &state.Report{}},
				store: seed.Store{BaseDir: base}, window: time.Now().Add(time.Hour),
			}
			err = x.tranches(context.Background(), eng, s, &sets.Prepared{Paths: s.Paths})
			st, serr := x.store.State(s.Name)
			if err != nil || serr != nil || st.K != tt.k || !strings.Contains(b.String(), tt.line) {
				t.Errorf("err %v, state %+v (%v); output:\n%s", err, st, serr, b.String())
			}
		})
	}
}

func TestStamped(t *testing.T) {
	var b strings.Builder
	w := &stamped{w: &b}
	for _, s := range []string{"OK    a\n", "FAIL  b: x\ntail\n", "half", " line\n"} {
		if n, err := io.WriteString(w, s); n != len(s) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", s, n, err)
		}
	}
	at := `\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2} `
	if re := "^" + at + "OK    a\n" + at + "FAIL  b: x\n" + at + "tail\n" + at + "half line\n$"; !regexp.MustCompile(re).MatchString(b.String()) {
		t.Errorf("output:\n%s", b.String())
	}
}

// A tick that finds the lock held leaves tick.log alone: a long run would fill it with skips.
func TestTickLockedIsQuiet(t *testing.T) {
	c := config.Default()
	c.General.BaseDir = t.TempDir()
	lock, err := schedule.Acquire(c.General.BaseDir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	f, err := os.Create(filepath.Join(t.TempDir(), "tick.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	stdout := os.Stdout
	os.Stdout = f
	err = cmdTick(c, nil)
	os.Stdout = stdout
	if fi, serr := f.Stat(); err != nil || serr != nil || fi.Size() != 0 {
		t.Errorf("tick = %v, log %v %v", err, fi, serr)
	}
}

func TestShort(t *testing.T) {
	for d, want := range map[time.Duration]string{
		45 * time.Second: "45s", 8*time.Hour + 12*time.Second: "8h0m", 13*time.Hour + 40*time.Minute + 43*time.Second: "13h41m", 10 * time.Minute: "10m",
	} {
		if got := short(d); got != want {
			t.Errorf("short(%v) = %q, want %q", d, got, want)
		}
	}
}
