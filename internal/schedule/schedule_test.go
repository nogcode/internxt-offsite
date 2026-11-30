package schedule

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // Europe/Madrid without relying on the host zoneinfo

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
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

func TestDue(t *testing.T) {
	retry := func(next string, conns int) State {
		st := starts("2026-06-03 04:30:10", "2026-05-31 06:00:10", "2026-06-07 07:00:10")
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
		{"missed days collapse", starts("2026-05-30 04:30:10", "2026-05-31 06:00:10", ""), false, "2026-06-03 10:00:00", "run:4"},
		{"seed run ended at window end", starts("2026-06-02 04:30:10", "2026-05-31 06:00:10", ""), false, "2026-06-03 03:45:00", ""},
		{"DST spring at slot", starts("2026-03-28 04:30:10", "2026-03-22 06:00:10", ""), false, "2026-03-29 04:30:05", "run:4"},
		{"DST spring before slot", starts("2026-03-28 04:30:10", "2026-03-22 06:00:10", ""), false, "2026-03-29 04:15:00", ""},
		{"DST fall before slot", starts("2026-10-24 04:30:10", "2026-10-18 06:00:10", ""), false, "2026-10-25 03:45:00", ""},
		{"DST fall at slot", starts("2026-10-24 04:30:10", "2026-10-18 06:00:10", ""), false, "2026-10-25 04:30:05", "run:4"},
		{"verify missed Sunday", starts("2026-06-01 04:30:10", "2026-05-24 06:00:10", ""), false, "2026-06-01 10:00:00", "verify:4"},
		{"first Sunday (day 7)", starts("2026-06-07 04:30:10", "2026-06-07 06:00:10", "2026-05-03 07:00:10"), false, "2026-06-07 07:00:05", "maintenance:4"},
		{"first Sunday while seeding", starts("2026-06-07 04:30:10", "2026-06-07 06:00:10", "2026-05-03 07:00:10"), true, "2026-06-07 07:00:05", ""},
		{"Sunday day 8", starts("2026-11-08 04:30:10", "2026-11-08 06:00:10", "2026-11-01 07:00:10"), false, "2026-11-08 07:00:05", ""},
		{"Sunday day 14", starts("2026-06-14 04:30:10", "2026-06-14 06:00:10", "2026-06-07 07:00:10"), false, "2026-06-14 07:00:05", ""},
		{"maintenance catch-up day 6", starts("2026-06-13 04:30:10", "2026-06-07 06:00:10", "2026-05-03 07:00:10"), false, "2026-06-13 10:00:00", "maintenance:4"},
		{"maintenance catch-up expired", starts("2026-06-14 04:30:10", "2026-06-14 06:00:10", "2026-05-03 07:00:10"), false, "2026-06-14 07:30:00", ""},
		{"maintenance never ran, first Sunday passed", starts("2026-06-08 04:30:10", "2026-06-07 06:00:10", ""), false, "2026-06-08 10:00:00", "maintenance:4"},
		{"retry not yet", retry("2026-06-03 05:30:00", 1), false, "2026-06-03 05:29:59", ""},
		{"retry due", retry("2026-06-03 05:30:00", 1), false, "2026-06-03 05:30:00", "run:1r"},
		{"slot beats retry", retry("2026-06-04 04:00:00", 1), false, "2026-06-04 04:30:05", "run:4"},
		{"last start a year ahead (clock fixed since)", starts("2027-06-03 04:30:10", "2026-05-31 06:00:10", ""), false, "2026-06-03 10:00:00", "run:4"},
		{"verify recorded at the seed window end", starts("2026-05-31 04:30:10", "2026-06-01 03:30:00", ""), false, "2026-05-31 10:00:00", ""},
	}
	c := config.Default()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Due(at(tt.now), c, tt.st, tt.seeding)
			if err != nil || show(got) != tt.want {
				t.Errorf("Due = %q %v, want %q", show(got), err, tt.want)
			}
		})
	}
}

func TestDueNeverFires(t *testing.T) {
	c := config.Default()
	c.Schedule.Run = "0 0 30 2 *" // Feb 30
	if got, err := Due(at("2026-06-03 10:00:00"), c, starts("", "2026-06-03 10:00:00", "2026-06-03 10:00:00"), false); err != nil || len(got) != 0 {
		t.Errorf("Due = %q %v, want none", show(got), err)
	}
	if _, err := WindowEnd(at("2026-06-03 10:00:00"), c); err == nil {
		t.Error("WindowEnd: want error")
	}
	c.Schedule.Verify = "nope"
	if _, err := Due(at("2026-06-03 10:00:00"), c, State{}, false); err == nil || !strings.Contains(err.Error(), "schedule.verify") {
		t.Errorf("bad expr: %v", err)
	}
}

// fatalPartial in TestRecordRetries is a run that returned exitcode.Partial because a set hit restic exit 1.
const fatalPartial = -1

// TestRecordRetries runs the run action through a sequence of exit codes,
// checking Due 29 and 30 minutes after each finish.
func TestRecordRetries(t *testing.T) {
	tests := []struct {
		name  string
		conns int
		codes []int
		want  []string // Due 30 min after each finish
	}{
		{"ok", 2, []int{exitcode.OK}, []string{""}},
		{"partial waits for the slot", 2, []int{exitcode.Partial}, []string{""}},
		{"transport three times", 2, []int{exitcode.Transport, exitcode.Transport, exitcode.Transport}, []string{"run:1r", "run:1r", ""}},
		{"transport steps connections down", 3, []int{exitcode.Transport, exitcode.Transport}, []string{"run:2r", "run:1r"}},
		{"transport then ok", 2, []int{exitcode.Transport, exitcode.OK}, []string{"run:1r", ""}},
		{"locked once", 2, []int{exitcode.Locked, exitcode.Locked}, []string{"run:2r", ""}},
		{"transport then locked", 2, []int{exitcode.Transport, exitcode.Locked, exitcode.Locked}, []string{"run:1r", "run:1r", ""}},
		{"restic exit 1 three times", 2, []int{fatalPartial, fatalPartial, fatalPartial}, []string{"run:1r", "run:1r", ""}},
		{"restic exit 1 and transport share the budget", 3, []int{fatalPartial, exitcode.Transport, fatalPartial}, []string{"run:2r", "run:1r", ""}},
		{"restic exit 1 then ok", 2, []int{fatalPartial, exitcode.OK}, []string{"run:1r", ""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := config.Default()
			c.Bandwidth.Connections = tt.conns
			now := at("2026-06-03 04:30:05")
			st := starts("2026-06-02 04:30:10", now.Format(time.DateTime), now.Format(time.DateTime))
			due, err := Due(now, c, st, false)
			if err != nil || show(due) != fmt.Sprintf("run:%d", tt.conns) {
				t.Fatalf("first Due = %q %v", show(due), err)
			}
			for i, code := range tt.codes {
				finish := now.Add(10 * time.Minute)
				fatal := code == fatalPartial
				if fatal {
					code = exitcode.Partial
				}
				Record(st, due[0], now, finish, code, fatal)
				if got, _ := Due(finish.Add(retryDelay-time.Second), c, st, false); len(got) != 0 {
					t.Fatalf("step %d: early Due = %q", i, show(got))
				}
				now = finish.Add(retryDelay)
				due, _ = Due(now, c, st, false)
				if show(due) != tt.want[i] {
					t.Fatalf("step %d (code %d): Due = %q, want %q", i, code, show(due), tt.want[i])
				}
			}
			// the next slot always starts with full connections and a fresh budget
			due, _ = Due(at("2026-06-04 04:30:05"), c, st, false)
			if show(due) != fmt.Sprintf("run:%d", tt.conns) {
				t.Fatalf("next slot Due = %q", show(due))
			}
			Record(st, due[0], at("2026-06-04 04:30:05"), at("2026-06-04 04:40:00"), exitcode.Transport, false)
			if s := st[Run]; s.Aborts != 1 || s.LockRetried || s.NextRetry.IsZero() {
				t.Fatalf("budget not reset: %+v", s)
			}
		})
	}
}

func TestWindowEnd(t *testing.T) {
	tests := []struct{ name, now, want string }{
		{"daily", "2026-06-03 04:30:10", "2026-06-04 03:30:00"},
		{"DST spring (22 h)", "2026-03-28 04:30:10", "2026-03-29 03:30:00"},
		{"DST fall (24 h)", "2026-10-24 04:30:10", "2026-10-25 03:30:00"},
		{"late retry: window closed", "2026-06-03 03:50:00", "2026-06-03 03:30:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := WindowEnd(at(tt.now), config.Default())
			if err != nil || !got.Equal(at(tt.want)) {
				t.Errorf("WindowEnd = %v %v, want %s", got, err, tt.want)
			}
		})
	}
}

func TestLoadSave(t *testing.T) {
	base := t.TempDir()
	st, err := Load(base)
	if err != nil || len(st) != 0 {
		t.Fatalf("missing file: %v %v", st, err)
	}
	st[Run] = ActionState{LastStart: at("2026-10-24 04:30:10"), LastFinish: at("2026-10-25 03:30:00"), LastResult: 130}
	if err := Save(base, st); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(Path(base)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("stat: %v %v", fi, err)
	}
	got, err := Load(base)
	if err != nil || !got[Run].LastStart.Equal(st[Run].LastStart) || got[Run].LastResult != 130 {
		t.Fatalf("Load = %+v %v", got, err)
	}
	// decoded times carry a fixed +02:00; Due must still use Madrid's DST rules
	got[Verify] = ActionState{LastStart: at("2026-10-25 03:00:00")}
	got[Maintenance] = ActionState{LastStart: at("2026-10-25 03:00:00")}
	if due, err := Due(at("2026-10-25 03:45:00"), config.Default(), got, false); err != nil || len(due) != 0 {
		t.Errorf("Due after reload = %q %v, want none", show(due), err)
	}
	if err := os.WriteFile(Path(base), []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	if st, err := Load(base); err != nil || st == nil {
		t.Errorf("null file: %v %v", st, err)
	}
}
