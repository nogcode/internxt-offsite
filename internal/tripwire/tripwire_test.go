package tripwire

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/retention"
	"github.com/nogcode/internxt-offsite/internal/state"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

var now = time.Date(2026, 10, 27, 4, 30, 0, 0, time.UTC)

const (
	id1 = "1111111111111111111111111111111111111111111111111111111111111111"
	id2 = "2222222222222222222222222222222222222222222222222222222222222222"
	id3 = "3333333333333333333333333333333333333333333333333333333333333333"
)

type fake struct {
	c        *config.Config
	src      string // the set's path
	snaps    []engine.Snapshot
	packs    int
	used     int64
	usageErr error
	snapErr  error // of repo main's snapshot listing
	packErr  error // of repo main's pack listing
	now      time.Time
}

func newFake(t *testing.T) *fake {
	t.Helper()
	base := t.TempDir()
	src := filepath.Join(base, "src")
	if err := os.Mkdir(src, 0o700); err != nil {
		t.Fatal(err)
	}
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"main": {Remote: "offsite/restic-main"}, "crit": {Remote: "offsite/restic-crit"}}
	c.Sets = []config.Set{{Name: "photos", Repo: "main", Paths: []string{src}}, {Name: "db", Repo: "crit", Paths: []string{src}}}
	return &fake{c: c, src: src, packs: 100, used: 1 << 40, now: now}
}

func (f *fake) snap(id string) engine.Snapshot {
	return engine.Snapshot{ID: id, Time: f.now.Add(-time.Hour), Hostname: "nas", Tags: []string{"photos"}, Paths: []string{f.src}}
}

func (f *fake) audit(t *testing.T) Result {
	t.Helper()
	res, err := Audit(context.Background(), Deps{
		Config:    f.c,
		Host:      "nas",
		ExtraTags: []string{"seed-partial"},
		Now:       func() time.Time { return f.now },
		Snapshots: func(_ context.Context, repo string) ([]engine.Snapshot, error) {
			if repo != "main" {
				return nil, nil
			}
			return f.snaps, f.snapErr
		},
		Packs: func(_ context.Context, repo string) (int, error) {
			if repo != "main" {
				return 10, nil
			}
			return f.packs, f.packErr
		},
		Usage: func(context.Context) (transport.Usage, error) {
			return transport.Usage{Used: f.used, Limit: 10 << 40}, f.usageErr
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (f *fake) prunedAt(t *testing.T, at time.Time) {
	t.Helper()
	p := filepath.Join(state.Dir(f.c.General.BaseDir), "retention-main.json")
	if err := state.Write(p, retention.Record{LastPrune: at}); err != nil {
		t.Fatal(err)
	}
}

func TestForeignSnapshots(t *testing.T) {
	tests := []struct {
		name  string
		edit  func(f *fake, s *engine.Snapshot)
		block bool
	}{
		{"tool snapshot", func(*fake, *engine.Snapshot) {}, false},
		{"seed tag", func(_ *fake, s *engine.Snapshot) { s.Tags = append(s.Tags, "seed-partial") }, false},
		{"30 min ahead", func(f *fake, s *engine.Snapshot) { s.Time = f.now.Add(30 * time.Minute) }, false},
		{"btrfs snapshot path", func(f *fake, s *engine.Snapshot) {
			s.Paths = []string{filepath.Dir(f.src) + "/.offsite-snap/photos/0/src"}
		}, false},
		{"forged future", func(f *fake, s *engine.Snapshot) { s.Time = f.now.Add(48 * time.Hour) }, true},
		{"foreign host", func(_ *fake, s *engine.Snapshot) { s.Hostname = "laptop" }, true},
		{"unknown tag", func(_ *fake, s *engine.Snapshot) { s.Tags = append(s.Tags, "evil") }, true},
		{"other repo's set", func(_ *fake, s *engine.Snapshot) { s.Tags = []string{"db"} }, true},
		{"no tag", func(_ *fake, s *engine.Snapshot) { s.Tags = nil }, true},
		{"foreign path", func(_ *fake, s *engine.Snapshot) { s.Paths = []string{"/etc"} }, true},
		{"no paths", func(_ *fake, s *engine.Snapshot) { s.Paths = nil }, true},
		{"snapshot of another set index", func(f *fake, s *engine.Snapshot) {
			s.Paths = []string{filepath.Dir(f.src) + "/.offsite-snap/photos/1/src"}
		}, true},
		{"snapshot path of another source", func(f *fake, s *engine.Snapshot) {
			s.Paths = []string{filepath.Dir(f.src) + "/.offsite-snap/photos/0/other"}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			s := f.snap(id1)
			tt.edit(f, &s)
			f.snaps = []engine.Snapshot{s}
			res := f.audit(t)
			if res.Blocked != tt.block {
				t.Fatalf("blocked = %v, want %v; reasons %q", res.Blocked, tt.block, res.Reasons)
			}
			if tt.block && (len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "snapshot 11111111 not made by this tool")) {
				t.Errorf("hits = %q", res.Hits)
			}
			if b, r, _ := Peek(f.c.General.BaseDir); b != tt.block || len(r) != len(res.Reasons) {
				t.Errorf("Peek() = %v %q", b, r)
			}
		})
	}
}

func TestSnapshotsDisappear(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, f *fake)
		block bool
	}{
		{"unchanged", func(*testing.T, *fake) {}, false},
		{"new snapshot", func(_ *testing.T, f *fake) { f.snaps = append(f.snaps, f.snap(id3)) }, false},
		{"mass deletion", func(_ *testing.T, f *fake) { f.snaps = f.snaps[:0] }, true},
		{"one deleted", func(_ *testing.T, f *fake) { f.snaps = f.snaps[:1] }, true},
		{"tool's own forget", func(t *testing.T, f *fake) {
			p := filepath.Join(state.Dir(f.c.General.BaseDir), "retention-main.json")
			r := retention.Record{Forgot: map[string]retention.Forgot{"photos": {Time: f.now, IDs: []string{id2}}}}
			if err := state.Write(p, r); err != nil {
				t.Fatal(err)
			}
			f.snaps = f.snaps[:1]
		}, false},
		{"recorded backup deleted before the audit", func(t *testing.T, f *fake) {
			if err := Record(f.c.General.BaseDir, "main", "photos", id3); err != nil {
				t.Fatal(err)
			}
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2)}
			if res := f.audit(t); res.Blocked {
				t.Fatalf("baseline audit blocked: %q", res.Reasons)
			}
			tt.setup(t, f)
			res := f.audit(t)
			if res.Blocked != tt.block {
				t.Fatalf("blocked = %v, want %v; reasons %q", res.Blocked, tt.block, res.Reasons)
			}
			if tt.block && !strings.Contains(res.Reasons[0], `snapshots of set "photos" disappeared`) {
				t.Errorf("reasons = %q", res.Reasons)
			}
		})
	}
}

func TestPackDrop(t *testing.T) {
	tests := []struct {
		name   string
		counts []int
		prune  bool // a prune after the baseline audit
		block  bool
	}{
		{"growth", []int{100, 150}, false, false},
		{"2% drop", []int{100, 98}, false, false},
		{"3% drop", []int{100, 97}, false, true},
		{"small drops add up", []int{100, 99, 98, 97}, false, true},
		{"prune", []int{100, 50}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			var res Result
			for i, n := range tt.counts {
				if i == 1 && tt.prune {
					f.prunedAt(t, f.now.Add(time.Minute))
				}
				f.now = f.now.Add(time.Hour)
				f.packs = n
				res = f.audit(t)
			}
			if res.Blocked != tt.block {
				t.Fatalf("blocked = %v, want %v; reasons %q", res.Blocked, tt.block, res.Reasons)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	const gib = int64(1) << 30
	tests := []struct {
		name       string
		base, used int64
		err        error
		pruneAgo   time.Duration // 0: never pruned
		block      bool
		alert      bool
	}{
		{"growth", 1024 * gib, 1100 * gib, nil, 0, false, false},
		{"under 50 GiB", 1024 * gib, 980 * gib, nil, 0, false, false},
		{"over 50 GiB", 1024 * gib, 960 * gib, nil, 0, true, false},
		{"under 2% of 10 TiB", 10240 * gib, 10100 * gib, nil, 0, false, false},
		{"over 2% of 10 TiB", 10240 * gib, 9900 * gib, nil, 0, true, false},
		{"2 days after a prune", 1024 * gib, 500 * gib, nil, 48 * time.Hour, false, false},
		{"4 days after a prune", 1024 * gib, 500 * gib, nil, 96 * time.Hour, true, false},
		{"probe fails", 1024 * gib, 0, errors.New("rclone about: exit status 1"), 0, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.used = tt.base
			f.audit(t)
			if tt.pruneAgo > 0 {
				f.prunedAt(t, f.now.Add(time.Minute))
				f.now = f.now.Add(tt.pruneAgo)
			}
			f.used, f.usageErr = tt.used, tt.err
			res := f.audit(t)
			if res.Blocked != tt.block || (len(res.Alerts) > 0) != tt.alert {
				t.Fatalf("blocked = %v, alerts %q; want %v, %v", res.Blocked, res.Alerts, tt.block, tt.alert)
			}
		})
	}
}

// A prune or forget record dated past now+futureSlack excuses no loss and is
// warned about; one within the slack, or in the past, still excuses it.
func TestFutureRecords(t *testing.T) {
	const gib = int64(1) << 30
	losses := map[string]func(t *testing.T, f *fake, at time.Time){
		"pack drop": func(t *testing.T, f *fake, at time.Time) { f.prunedAt(t, at); f.packs = 50 },
		"vanished snapshot": func(t *testing.T, f *fake, at time.Time) {
			p := filepath.Join(state.Dir(f.c.General.BaseDir), "retention-main.json")
			r := retention.Record{Forgot: map[string]retention.Forgot{"photos": {Time: at, IDs: []string{id2}}}}
			if err := state.Write(p, r); err != nil {
				t.Fatal(err)
			}
			f.snaps = f.snaps[:1]
		},
		"used drop": func(t *testing.T, f *fake, at time.Time) { f.prunedAt(t, at); f.used = 500 * gib },
	}
	for _, ahead := range []time.Duration{-time.Minute, 30 * time.Minute, 30 * 24 * time.Hour} {
		future := ahead > futureSlack
		for name, loss := range losses {
			t.Run(fmt.Sprintf("%s %v ahead", name, ahead), func(t *testing.T) {
				f := newFake(t)
				f.snaps, f.used = []engine.Snapshot{f.snap(id1), f.snap(id2)}, 1024*gib
				f.audit(t)
				f.now = f.now.Add(time.Hour)
				loss(t, f, f.now.Add(ahead))
				res := f.audit(t)
				if res.Blocked != future || len(res.Hits) != len(res.Alerts) || future != (len(res.Alerts) == 1) {
					t.Fatalf("blocked %v, hits %q, alerts %q; want blocked %v with one hit and one alert", res.Blocked, res.Hits, res.Alerts, future)
				}
				if future && !strings.Contains(res.Alerts[0], "in the future, ignored") {
					t.Errorf("alert = %q", res.Alerts[0])
				}
			})
		}
	}
}

// A reason that grows alerts again and moves the block's time, so an ack
// given for the smaller loss no longer clears it; an unchanged one is silent.
func TestSnapshotsGoneGrows(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	id4 := strings.Repeat("4", 64)
	f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2), f.snap(id3), f.snap(id4)}
	f.audit(t)
	f.now = f.now.Add(time.Hour)
	t1 := f.now
	f.snaps = f.snaps[1:]
	if res := f.audit(t); len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "1 of 4") {
		t.Fatalf("T1 hits = %q, want 1 of 4", res.Hits)
	}
	f.now = f.now.Add(time.Hour)
	f.snaps = nil
	if res := f.audit(t); len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "4 of 4") {
		t.Fatalf("T2 hits = %q, want 4 of 4", res.Hits)
	}
	var b block
	if err := state.Read(blockPath(base), &b); err != nil || !b.Time.Equal(f.now) {
		t.Fatalf("block time = %v, %v; want T2 %v", b.Time, err, f.now)
	}
	// an ack from between the audits that T2's audit did not apply yet
	ack := t1.Add(30 * time.Minute)
	if err := os.WriteFile(ackPath(base), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ackPath(base), ack, ack); err != nil {
		t.Fatal(err)
	}
	if _, _, pending := Peek(base); pending {
		t.Fatal("an ack older than the grown reason is pending")
	}
	f.now = f.now.Add(time.Hour)
	if res := f.audit(t); !res.Blocked || len(res.Hits) != 0 {
		t.Fatalf("T3 unchanged: %+v, want blocked without hits", res)
	}
}

// The used baseline stays put while blocked: the same drop is silent, a larger one alerts again.
func TestUsageDropGrows(t *testing.T) {
	const gib = int64(1) << 30
	f := newFake(t)
	f.used = 1024 * gib
	f.audit(t)
	for _, tt := range []struct {
		used int64
		hits int
	}{{960 * gib, 1}, {960 * gib, 0}, {900 * gib, 1}} {
		f.now, f.used = f.now.Add(time.Hour), tt.used
		res := f.audit(t)
		var last baseline
		if err := state.Read(lastPath(f.c.General.BaseDir), &last); err != nil {
			t.Fatal(err)
		}
		if !res.Blocked || len(res.Hits) != tt.hits || last.Used != 1024*gib {
			t.Fatalf("used %d GiB: blocked %v, hits %q, base %d GiB; want blocked, %d hits, base 1024 GiB",
				tt.used/gib, res.Blocked, res.Hits, last.Used/gib, tt.hits)
		}
	}
}

// A failed listing is never "all present": the audit is incomplete and keeps
// the baseline, so what disappeared meanwhile is still found afterwards.
func TestListingFails(t *testing.T) {
	down := errors.New("restic: connection refused")
	tests := []struct {
		name             string
		snapErr, packErr error
		alerts           int // the listing that works reports its own drop
	}{
		{"snapshots", down, nil, 1},
		{"packs", nil, down, 1},
		{"both", down, down, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2)}
			f.audit(t)
			f.snaps, f.packs, f.snapErr, f.packErr = nil, 0, tt.snapErr, tt.packErr
			if res := f.audit(t); !errors.Is(res.Incomplete, down) || len(res.Alerts) != tt.alerts || len(res.Reasons) != 2-tt.alerts {
				t.Fatalf("listing failed: %+v, want incomplete, %d alerts, %d drops", res, tt.alerts, 2-tt.alerts)
			}
			f.snapErr, f.packErr = nil, nil
			if res := f.audit(t); res.Incomplete != nil || !res.Blocked || len(res.Reasons) != 2 {
				t.Fatalf("listing back, snapshots and packs gone: %+v, want both drops", res)
			}
		})
	}
}

func TestAck(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	ack := ackPath(base)
	touch := func(at time.Time) {
		t.Helper()
		if err := os.WriteFile(ack, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(ack, at, at); err != nil {
			t.Fatal(err)
		}
	}
	forged := f.snap(id2)
	forged.Time = f.now.Add(48 * time.Hour)
	f.snaps = []engine.Snapshot{f.snap(id1), forged}
	f.audit(t)
	f.snaps = []engine.Snapshot{forged} // id1 deleted: a second reason
	if res := f.audit(t); !res.Blocked || len(res.Reasons) != 2 {
		t.Fatalf("not blocked by 2 reasons: %q", res.Reasons)
	}

	if res := f.audit(t); !res.Blocked || len(res.Hits) != 0 {
		t.Fatalf("block must persist without new hits: %+v", res)
	}
	touch(f.now.Add(-time.Hour)) // older than the block
	if res := f.audit(t); !res.Blocked {
		t.Fatal("an ack older than the block cleared it")
	}
	touch(f.now.Add(time.Hour))
	if b, _, pending := Peek(base); !b || !pending {
		t.Fatalf("Peek applied the ack or does not see it: blocked %v, pending %v", b, pending)
	}
	if res := f.audit(t); res.Blocked || res.Reasons != nil {
		t.Fatalf("ack did not clear: %q", res.Reasons)
	}
	if _, err := os.Stat(ack); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ack file not removed: %v", err)
	}

	if res := f.audit(t); res.Blocked { // the forged snapshot is still there, acknowledged
		t.Fatalf("acknowledged reasons blocked again: %q", res.Reasons)
	}
	f.snaps = append(f.snaps, engine.Snapshot{ID: id3, Time: f.now, Hostname: "evil", Tags: []string{"photos"}, Paths: []string{f.src}})
	if res := f.audit(t); !res.Blocked || len(res.Reasons) != 1 || !strings.Contains(res.Reasons[0], "33333333") {
		t.Fatalf("a new foreign snapshot must block: %q", res.Reasons)
	}
}

// An ack never hides a loss no audit has reported: the audit probes against
// the old baselines first, and applies the ack only when it is complete and
// found nothing larger than what was alerted.
func TestAckBeforeNewLoss(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	touch := func() { // an ack given now, before the next audit
		t.Helper()
		if err := os.WriteFile(ackPath(base), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(ackPath(base), f.now.Add(time.Minute), f.now.Add(time.Minute)); err != nil {
			t.Fatal(err)
		}
		f.now = f.now.Add(time.Hour)
	}
	f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2), f.snap(id3), f.snap(strings.Repeat("4", 64))}
	f.audit(t)
	f.snaps = f.snaps[1:]
	if res := f.audit(t); len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "1 of 4") {
		t.Fatalf("T1 hits = %q, want 1 of 4", res.Hits)
	}
	touch()
	f.snaps = nil // the rest goes after the ack, before the audit that would apply it
	if res := f.audit(t); !res.Blocked || len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "4 of 4") {
		t.Fatalf("T2 with an ack for 1 of 4: %+v, want blocked and alerting 4 of 4", res)
	}
	if _, _, pending := Peek(base); pending {
		t.Fatal("the ack for the smaller loss is still pending")
	}
	touch()
	f.snapErr = errors.New("restic: connection refused")
	if res := f.audit(t); !res.Blocked {
		t.Fatal("an incomplete audit applied the ack")
	}
	f.snapErr = nil
	f.snaps = []engine.Snapshot{f.snap(id1)}
	if res := f.audit(t); res.Blocked || len(res.Hits) != 0 {
		t.Fatalf("a complete audit with nothing new: %+v, want the ack applied", res)
	}
	if _, err := os.Stat(ackPath(base)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ack file not removed: %v", err)
	}
	// what that audit saw is the new baseline
	f.snaps = nil
	if res := f.audit(t); !res.Blocked || len(res.Hits) != 1 || !strings.Contains(res.Hits[0], "1 of 1") {
		t.Fatalf("loss after the ack: %+v, want 1 of 1", res)
	}
}

func TestPeekUnreadable(t *testing.T) {
	base := t.TempDir()
	if b, r, _ := Peek(base); b || r != nil {
		t.Fatalf("no state: %v %q", b, r)
	}
	if err := state.WriteFile(blockPath(base), []byte("{")); err != nil {
		t.Fatal(err)
	}
	if b, r, _ := Peek(base); !b || len(r) != 1 {
		t.Fatalf("corrupt state must read as blocked: %v %q", b, r)
	}
}
