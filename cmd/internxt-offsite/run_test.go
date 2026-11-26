package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
	"github.com/NGarate/internxt-offsite/internal/schedule"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/transport"
)

func TestWatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "secrets", "webdav.pw"), []byte("pw\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dav := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusMultiStatus) }))
	defer dav.Close()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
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
		url      string
		fn       func(context.Context) error
		wantCode int
	}{
		{"healthy proxy, success", dav.URL + "/", restic(200*time.Millisecond, nil), exitcode.OK},
		{"healthy proxy, restic error kept", dav.URL + "/", restic(200*time.Millisecond, boom), exitcode.Fail},
		{"dead proxy cancels restic", dead.URL + "/", restic(time.Minute, nil), exitcode.Transport},
		{"dead proxy, restic done first", dead.URL + "/", restic(10*time.Millisecond, nil), exitcode.OK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := &env{proxy: &transport.Proxy{BaseDir: dir, URL: tt.url}, probeEvery: 10 * time.Millisecond, downAfter: 50 * time.Millisecond}
			start := time.Now()
			err := e.watch(context.Background(), tt.fn)
			if got := exitcode.Code(err); got != tt.wantCode {
				t.Fatalf("code %d (%v), want %d", got, err, tt.wantCode)
			}
			if time.Since(start) > 5*time.Second {
				t.Fatalf("took %s", time.Since(start))
			}
		})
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
		err := tick(context.Background(), c, io.Discard, s.at, true)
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
		if err := tick(context.Background(), c, io.Discard, at(s.at), true); err != nil || !slices.Equal(ran, s.want) {
			t.Fatalf("%s: ran %q, %v; want %q", s.at, ran, err, s.want)
		}
	}
}

func TestQuotaGate(t *testing.T) {
	docker, err := filepath.Abs("../../internal/transport/testdata/docker")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_DOCKER_LOG", filepath.Join(t.TempDir(), "docker.log"))
	sets := []config.Set{{Name: "crit", Repo: "crit"}, {Name: "photos", Repo: "main"}, {Name: "extra", Repo: "crit"}}
	usage := func(used string) string {
		return `{"success":true,"config":{"Used space":"` + used + `","Available space":"100.00 GB"}}`
	}
	tests := []struct {
		name   string
		out    string
		code   int
		closed bool
		want   []string
	}{
		{"under 85%", usage("85.00 GB"), exitcode.OK, false, []string{"crit", "photos", "extra"}},
		{"over 85%: no tranches", usage("86.00 GB"), exitcode.Quota, true, []string{"crit", "photos", "extra"}},
		{"over 95%: first repo only", usage("96.00 GB"), exitcode.Quota, true, []string{"crit", "extra"}},
		{"probe failed: alert, run on", usage("-"), exitcode.Fail, false, []string{"crit", "photos", "extra"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("FAKE_DOCKER_OUT", tt.out)
			x := &runState{env: &env{proxy: &transport.Proxy{Docker: docker}, w: io.Discard, report: &state.Report{}}}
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
