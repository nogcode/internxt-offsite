package schedule

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // Europe/Madrid without relying on the host zoneinfo

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/state"
)

var madrid = func() *time.Location {
	l, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		panic(err)
	}
	return l
}()

// at parses a Madrid wall-clock time.
func at(s string) time.Time {
	t, err := time.ParseInLocation("2006-01-02 15:04:05", s, madrid)
	if err != nil {
		panic(err)
	}
	return t
}

// fixed is t as JSON decodes it: a fixed offset, no DST rules.
func fixed(s string) time.Time {
	t := at(s)
	_, off := t.Zone()
	return t.In(time.FixedZone("", off))
}

// testConfig runs every action with conns connections: backup daily at 04:30,
// verify on Sundays at 06:00, maintenance at 07:00.
func testConfig(conns int) *config.Config {
	return &config.Config{
		Schedule:  config.Schedule{Run: "30 4 * * *", Verify: "0 6 * * 0", Maintenance: "0 7 * * 0", MaxRetries: 3},
		Bandwidth: config.Bandwidth{Connections: conns},
	}
}

func show(as []Action) string {
	var s []string
	for _, a := range as {
		r := ""
		if a.Retry {
			r = "r"
		}
		s = append(s, fmt.Sprintf("%s:%d%s", a.Name, a.Connections, r))
	}
	return strings.Join(s, ",")
}

func starts(run, verify, maint string) State {
	st := State{}
	for name, v := range map[string]string{Run: run, Verify: verify, Maintenance: maint} {
		if v != "" {
			st[name] = ActionState{LastStart: fixed(v)}
		}
	}
	return st
}

func TestDueRunsMissedSlotsOnceAndRetriesOnTime(t *testing.T) {
	retry := func(next string, conns int) State {
		st := starts("2026-06-03 04:30:10", "2026-05-31 06:00:10", "2026-05-31 07:00:10")
		st[Run] = ActionState{LastStart: fixed("2026-06-03 05:00:00"), NextRetry: fixed(next), RetryConnections: conns, Aborts: 1}
		return st
	}
	tests := []struct {
		name    string
		st      State
		seeding bool
		now     string
		want    string
	}{
		{"never ran", State{}, false, "2026-06-03 10:00:00", "run:4,verify:4"},
		{"before slot", starts("2026-06-02 04:30:10", "2026-05-31 06:00:10", ""), false, "2026-06-03 04:15:00", ""},
		{"at slot", starts("2026-06-02 04:30:10", "2026-05-31 06:00:10", ""), false, "2026-06-03 04:30:05", "run:4"},
		{"missed days collapse", starts("2026-05-30 04:30:10", "2026-05-31 06:00:10", "2026-05-31 07:00:10"), false, "2026-06-03 10:00:00", "run:4"},
		{"DST spring at slot", starts("2026-03-28 04:30:10", "2026-03-22 06:00:10", ""), false, "2026-03-29 04:30:05", "run:4"},
		{"DST spring before slot", starts("2026-03-28 04:30:10", "2026-03-22 06:00:10", ""), false, "2026-03-29 04:15:00", ""},
		{"DST fall before slot", starts("2026-10-24 04:30:10", "2026-10-18 06:00:10", ""), false, "2026-10-25 03:45:00", ""},
		{"DST fall at slot", starts("2026-10-24 04:30:10", "2026-10-18 06:00:10", ""), false, "2026-10-25 04:30:05", "run:4"},
		{"verify missed Sunday", starts("2026-06-01 04:30:10", "2026-05-24 06:00:10", ""), false, "2026-06-01 10:00:00", "verify:4"},
		{"maintenance at its slot, any week of the month", starts("2026-06-14 04:30:10", "2026-06-14 06:00:10", "2026-06-07 07:00:10"), false, "2026-06-14 07:00:05", "maintenance:4"},
		{"maintenance while seeding", starts("2026-06-07 04:30:10", "2026-06-07 06:00:10", "2026-05-03 07:00:10"), true, "2026-06-07 07:00:05", ""},
		{"missed maintenance", starts("2026-06-13 04:30:10", "2026-06-07 06:00:10", "2026-05-31 07:00:10"), false, "2026-06-13 10:00:00", "maintenance:4"},
		{"the first maintenance waits for its slot", starts("2026-06-12 04:30:10", "2026-06-07 06:00:10", ""), false, "2026-06-12 10:00:00", ""},
		{"the first maintenance at its slot", starts("2026-06-14 04:30:10", "2026-06-14 06:00:10", ""), false, "2026-06-14 07:00:05", "maintenance:4"},
		{"retry not yet", retry("2026-06-03 05:30:00", 1), false, "2026-06-03 05:29:59", ""},
		{"retry due", retry("2026-06-03 05:30:00", 1), false, "2026-06-03 05:30:00", "run:1r"},
		{"slot beats retry", retry("2026-06-04 04:00:00", 1), false, "2026-06-04 04:30:05", "run:4"},
		{"last start a year ahead (clock fixed since)", starts("2027-06-03 04:30:10", "2026-05-31 06:00:10", "2026-05-31 07:00:10"), false, "2026-06-03 10:00:00", "run:4"},
		{"verify recorded at the seed window end", starts("2026-05-31 04:30:10", "2026-06-01 03:30:00", "2026-05-31 07:00:10"), false, "2026-05-31 10:00:00", ""},
	}
	c := testConfig(4)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Due(at(tt.now), c, tt.st, tt.seeding)
			if err != nil || show(got) != tt.want {
				t.Errorf("Due = %q %v, want %q", show(got), err, tt.want)
			}
		})
	}
}

func TestDueWithAnUnusableSchedule(t *testing.T) {
	now := at("2026-06-03 10:00:00")
	c := testConfig(4)
	c.Schedule.Run = "0 0 30 2 *" // Feb 30
	if got, err := Due(now, c, starts("", "2026-06-03 10:00:00", "2026-06-03 10:00:00"), false); err != nil || len(got) != 0 {
		t.Errorf("never fires: Due = %q %v, want none", show(got), err)
	}
	if _, err := WindowEnd(now, c); err == nil {
		t.Error("never fires: WindowEnd: want error")
	}
	c.Schedule.Verify = "nope"
	if _, err := Due(now, c, State{}, false); err == nil {
		t.Error("bad expression: want error")
	}
}

// attempt is how a run ended; fatal: a set hit restic exit 1.
type attempt struct {
	code  int
	fatal bool
}

var (
	transport = attempt{exitcode.Transport, false}
	locked    = attempt{exitcode.Locked, false}
	fatal     = attempt{exitcode.Partial, true}
)

// play records a new slot's run with 3 connections and then its retries, ending
// as given, and returns what is due when each retry delay has passed.
func play(t *testing.T, st State, attempts ...attempt) []string {
	t.Helper()
	c := testConfig(3)
	now := at("2026-06-03 04:30:05")
	a := Action{Name: Run, Connections: 3}
	var got []string
	for _, end := range attempts {
		finish := now.Add(10 * time.Minute)
		Begin(st, a, now, c.Schedule.MaxRetries)
		Record(st, a, now, finish, end.code, end.fatal, c.Schedule.MaxRetries)
		if early, err := Due(finish.Add(retryDelay-time.Second), c, st, false); err != nil || len(early) != 0 {
			t.Fatalf("due before the retry delay: %q %v", show(early), err)
		}
		now = finish.Add(retryDelay)
		due, err := Due(now, c, st, false)
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, show(due))
		if len(due) > 0 {
			a = due[0]
		}
	}
	return got
}

func TestRecordPlansRetries(t *testing.T) {
	tests := []struct {
		name     string
		attempts []attempt
		want     []string
	}{
		{"ok", []attempt{{exitcode.OK, false}}, []string{""}},
		{"partial waits for the slot", []attempt{{exitcode.Partial, false}}, []string{""}},
		{"transport, one connection less", []attempt{transport, {exitcode.OK, false}}, []string{"run:2r", ""}},
		{"restic exit 1, one connection less", []attempt{fatal, {exitcode.OK, false}}, []string{"run:2r", ""}},
		{"locked, retried once", []attempt{locked, locked}, []string{"run:3r", ""}},
		{"locked after transport", []attempt{transport, locked, locked}, []string{"run:2r", "run:2r", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := play(t, starts("", "2026-06-03 04:30:05", "2026-06-03 04:30:05"), tt.attempts...); !slices.Equal(got, tt.want) {
				t.Errorf("due = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRetriesStopAfterTheBudgetUntilTheNextSlot(t *testing.T) {
	maxRetries := testConfig(3).Schedule.MaxRetries
	st := starts("", "2026-06-03 04:30:05", "2026-06-03 04:30:05")
	for range 2 { // the second slot starts with a fresh budget
		var attempts []attempt
		for i := range maxRetries + 1 { // both kinds share the budget
			attempts = append(attempts, []attempt{transport, fatal}[i%2])
		}
		got := play(t, st, attempts...)
		for i, due := range got {
			if retried := due != ""; retried != (i < maxRetries) {
				t.Errorf("after abort %d with %d retries: due %q", i+1, maxRetries, due)
			}
		}
	}
	Record(st, Action{Name: Run, Connections: 1}, at("2026-06-04 04:30:00"), at("2026-06-04 04:40:00"), exitcode.Transport, false, maxRetries+1)
	if n := st[Run].RetryConnections; n != 1 {
		t.Errorf("a retry of 1 connection gets %d, want 1", n)
	}
}

func TestWindowEndsBeforeTheNextRun(t *testing.T) {
	tests := []struct{ name, now, next string }{
		{"daily", "2026-06-03 04:30:10", "2026-06-04 04:30:00"},
		{"DST spring", "2026-03-28 04:30:10", "2026-03-29 04:30:00"},
		{"DST fall", "2026-10-24 04:30:10", "2026-10-25 04:30:00"},
		{"late retry: window closed", "2026-06-03 04:29:00", "2026-06-03 04:30:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := WindowEnd(at(tt.now), testConfig(4))
			if want := at(tt.next).Add(-windowMargin); err != nil || !got.Equal(want) {
				t.Errorf("WindowEnd = %v %v, want %v", got, err, want)
			}
		})
	}
}

func TestLoadGivesAUsableState(t *testing.T) {
	base := t.TempDir()
	if st, err := Load(base); err != nil || st == nil {
		t.Errorf("no file: %v %v", st, err)
	}
	if err := state.WriteFile(Path(base), []byte("null")); err != nil {
		t.Fatal(err)
	}
	if st, err := Load(base); err != nil || st == nil {
		t.Errorf("null file: %v %v", st, err)
	}
	retry := at("2026-10-25 05:00:00")
	if err := Save(base, State{Run: {NextRetry: retry, RetryConnections: 2, Aborts: 1}}); err != nil {
		t.Fatal(err)
	}
	if st, err := Load(base); err != nil || !st[Run].NextRetry.Equal(retry) || st[Run].RetryConnections != 2 || st[Run].Aborts != 1 {
		t.Errorf("a pending retry is lost: %+v %v", st, err)
	}
}
