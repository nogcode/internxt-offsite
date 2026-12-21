package tripwire

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	id4 = "4444444444444444444444444444444444444444444444444444444444444444"
	gib = int64(1) << 30

	photosGone = "snapshots:main/photos" // keys of state/tripwire.json
	packsGone  = "packs:main"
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

func (f *fake) deps() Deps {
	return Deps{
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
	}
}

func (f *fake) audit(t *testing.T) Result {
	t.Helper()
	res, err := Audit(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// wantBlock checks that deletes are blocked for exactly these losses, sizes by
// reason key, in the result and in the state later commands read; none means not blocked.
func (f *fake) wantBlock(t *testing.T, res Result, want map[string]int64) {
	t.Helper()
	var b block
	if err := state.Read(blockPath(f.c.General.BaseDir), &b); err != nil {
		t.Fatal(err)
	}
	peeked, reasons, _ := Peek(f.c.General.BaseDir)
	blocked := len(want) > 0
	if res.Blocked != blocked || peeked != blocked || !maps.Equal(b.Sizes, want) ||
		len(b.Reasons) != len(want) || len(res.Reasons) != len(want) || len(reasons) != len(want) {
		t.Fatalf("blocked %v, Peek %v, losses %v, reasons %q; want %v", res.Blocked, peeked, b.Sizes, res.Reasons, want)
	}
}

// record writes repo main's record of the tool's own deletes.
func (f *fake) record(t *testing.T, r retention.Record) {
	t.Helper()
	if err := state.Write(filepath.Join(state.Dir(f.c.General.BaseDir), "retention-main.json"), r); err != nil {
		t.Fatal(err)
	}
}

func forgot(at time.Time, ids ...string) retention.Record {
	return retention.Record{Forgot: map[string]retention.Forgot{"photos": {Time: at, IDs: ids}}}
}

// ack acknowledges the block at the given time.
func (f *fake) ack(t *testing.T, at time.Time) {
	t.Helper()
	p := ackPath(f.c.General.BaseDir)
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestForeignSnapshotBlocks(t *testing.T) {
	tests := []struct {
		name  string
		edit  func(f *fake, s *engine.Snapshot)
		block bool
	}{
		{"tool snapshot", func(*fake, *engine.Snapshot) {}, false},
		{"seed tag", func(_ *fake, s *engine.Snapshot) { s.Tags = append(s.Tags, "seed-partial") }, false},
		{"clock slightly ahead", func(f *fake, s *engine.Snapshot) { s.Time = f.now.Add(futureSlack - time.Minute) }, false},
		{"btrfs snapshot path", func(f *fake, s *engine.Snapshot) {
			s.Paths = []string{filepath.Dir(f.src) + "/.offsite-snap/photos/0/src"}
		}, false},
		{"future date", func(f *fake, s *engine.Snapshot) { s.Time = f.now.Add(futureSlack + time.Minute) }, true},
		{"foreign host", func(_ *fake, s *engine.Snapshot) { s.Hostname = "laptop" }, true},
		{"unknown tag", func(_ *fake, s *engine.Snapshot) { s.Tags = append(s.Tags, "evil") }, true},
		{"other repo's set", func(_ *fake, s *engine.Snapshot) { s.Tags = []string{"db"} }, true},
		{"no tag", func(_ *fake, s *engine.Snapshot) { s.Tags = nil }, true},
		{"tags of two sets", func(f *fake, s *engine.Snapshot) {
			f.c.Sets = append(f.c.Sets, config.Set{Name: "docs", Repo: "main", Paths: []string{f.src}})
			s.Tags = append(s.Tags, "docs")
		}, true},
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
			var want map[string]int64
			if tt.block {
				want = map[string]int64{"snapshot:main/" + id1: 1}
			}
			f.wantBlock(t, f.audit(t), want)
		})
	}
}

func TestMissingSnapshotsBlock(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, f *fake)
		gone  int64
	}{
		{"unchanged", func(*testing.T, *fake) {}, 0},
		{"new snapshot", func(_ *testing.T, f *fake) { f.snaps = append(f.snaps, f.snap(id3)) }, 0},
		{"all deleted", func(_ *testing.T, f *fake) { f.snaps = nil }, 2},
		{"one deleted", func(_ *testing.T, f *fake) { f.snaps = f.snaps[:1] }, 1},
		{"tool's own forget", func(t *testing.T, f *fake) {
			f.record(t, forgot(f.now, id2))
			f.snaps = f.snaps[:1]
		}, 0},
		{"one deleted beside the tool's own forget", func(t *testing.T, f *fake) {
			f.record(t, forgot(f.now, id2))
			f.snaps = nil
		}, 1},
		{"recorded backup deleted before the audit", func(t *testing.T, f *fake) {
			if err := Record(f.c.General.BaseDir, "main", "photos", id3); err != nil {
				t.Fatal(err)
			}
		}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2)}
			f.wantBlock(t, f.audit(t), nil)
			tt.setup(t, f)
			var want map[string]int64
			if tt.gone > 0 {
				want = map[string]int64{photosGone: tt.gone}
			}
			f.wantBlock(t, f.audit(t), want)
		})
	}
}

func TestPackDropBlocks(t *testing.T) {
	tests := []struct {
		name  string
		drops []int // packs missing of 100, audit by audit
		prune bool  // the tool pruned after the baseline audit
		block bool
	}{
		{"growth", []int{-50}, false, false},
		{"small drop", []int{dropPct}, false, false},
		{"large drop", []int{dropPct + 1}, false, true},
		{"small drops add up", []int{1, 2, 3}, false, true},
		{"own prune", []int{50}, true, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			res := f.audit(t)
			if tt.prune {
				f.record(t, retention.Record{LastPrune: f.now.Add(time.Minute)})
			}
			for _, d := range tt.drops {
				f.now, f.packs = f.now.Add(time.Hour), 100-d
				res = f.audit(t)
			}
			var want map[string]int64
			if tt.block {
				want = map[string]int64{packsGone: int64(100 - f.packs)}
			}
			f.wantBlock(t, res, want)
		})
	}
}

func TestUsedSpaceDropBlocks(t *testing.T) {
	const small, large = 1024 * gib, 10240 * gib // where usedDropMin, or dropPct, is the larger limit
	tests := []struct {
		name       string
		base, drop int64
		pruneAgo   time.Duration // 0: never pruned
		block      bool
	}{
		{"growth", small, -gib, 0, false},
		{"at the minimum", small, usedDropMin, 0, false},
		{"over the minimum", small, usedDropMin + 1, 0, true},
		{"at the percentage", large, large * dropPct / 100, 0, false},
		{"over the percentage", large, large*dropPct/100 + 1, 0, true},
		{"soon after a prune", small, 500 * gib, usedLag - time.Hour, false},
		{"long after a prune", small, 500 * gib, usedLag + time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.used = tt.base
			f.audit(t)
			if tt.pruneAgo > 0 {
				f.record(t, retention.Record{LastPrune: f.now})
				f.now = f.now.Add(tt.pruneAgo)
			}
			f.used -= tt.drop
			var want map[string]int64
			if tt.block {
				want = map[string]int64{"used": tt.drop}
			}
			f.wantBlock(t, f.audit(t), want)
		})
	}
}

// The used baseline stays put while blocked, also when the probe fails: the
// same drop is silent, a larger one alerts again.
func TestUsedSpaceDropAlertsAgainOnlyWhenItGrows(t *testing.T) {
	f := newFake(t)
	f.used = 1024 * gib
	f.audit(t)
	for i, tt := range []struct {
		drop, blocked int64
		err           error
		hits, alerts  int
	}{
		{1024 * gib, 0, errors.New("rclone about: exit status 1"), 0, 1},
		{60 * gib, 60 * gib, nil, 1, 0},
		{60 * gib, 60 * gib, nil, 0, 0},
		{100 * gib, 100 * gib, nil, 1, 0},
	} {
		f.now, f.used, f.usageErr = f.now.Add(time.Hour), 1024*gib-tt.drop, tt.err
		res := f.audit(t)
		var want map[string]int64
		if tt.blocked > 0 {
			want = map[string]int64{"used": tt.blocked}
		}
		f.wantBlock(t, res, want)
		if len(res.Hits) != tt.hits || len(res.Alerts) != tt.alerts {
			t.Fatalf("audit %d: hits %q, alerts %q; want %d, %d", i, res.Hits, res.Alerts, tt.hits, tt.alerts)
		}
	}
}

// A prune or forget record dated past now+futureSlack excuses no loss and is
// warned about; one within the slack, or in the past, still excuses it.
func TestFutureRecordsExcuseNoLoss(t *testing.T) {
	losses := map[string]func(t *testing.T, f *fake, at time.Time){
		packsGone:  func(t *testing.T, f *fake, at time.Time) { f.record(t, retention.Record{LastPrune: at}); f.packs = 50 },
		photosGone: func(t *testing.T, f *fake, at time.Time) { f.record(t, forgot(at, id2)); f.snaps = f.snaps[:1] },
		"used": func(t *testing.T, f *fake, at time.Time) {
			f.record(t, retention.Record{LastPrune: at})
			f.used -= 500 * gib
		},
	}
	for _, ahead := range []time.Duration{-time.Minute, futureSlack - time.Minute, futureSlack + time.Minute} {
		future := ahead > futureSlack
		for key, loss := range losses {
			t.Run(fmt.Sprintf("%s %v ahead", key, ahead), func(t *testing.T) {
				f := newFake(t)
				f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2)}
				f.audit(t)
				f.now = f.now.Add(time.Hour)
				loss(t, f, f.now.Add(ahead))
				res := f.audit(t)
				_, reasons, _ := Peek(f.c.General.BaseDir)
				if res.Blocked != future || (len(reasons) == 1) != future || (len(res.Alerts) == 1) != future {
					t.Fatalf("blocked %v, reasons %q, alerts %q; want one of each: %v", res.Blocked, reasons, res.Alerts, future)
				}
			})
		}
	}
}

// A failed listing is never "all present": the audit is incomplete and keeps
// the baseline, so what disappeared meanwhile is still found afterwards.
func TestFailedListingIsIncompleteAndKeepsTheBaseline(t *testing.T) {
	down := errors.New("restic: connection refused")
	gone := map[string]int64{photosGone: 2, packsGone: 100}
	tests := []struct {
		name             string
		snapErr, packErr error
		want             map[string]int64 // the listing that works reports its own drop
	}{
		{"snapshots", down, nil, map[string]int64{packsGone: 100}},
		{"packs", nil, down, map[string]int64{photosGone: 2}},
		{"both", down, down, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2)}
			f.audit(t)
			f.snaps, f.packs, f.snapErr, f.packErr = nil, 0, tt.snapErr, tt.packErr
			res := f.audit(t)
			f.wantBlock(t, res, tt.want)
			if !errors.Is(res.Incomplete, down) || len(res.Alerts) != 2-len(tt.want) {
				t.Fatalf("listing failed: incomplete %v, alerts %q", res.Incomplete, res.Alerts)
			}
			f.snapErr, f.packErr = nil, nil
			res = f.audit(t)
			f.wantBlock(t, res, gone)
			if res.Incomplete != nil {
				t.Fatalf("listing back: still incomplete: %v", res.Incomplete)
			}
		})
	}
}

func TestAckClearsTheBlockAndAcceptsItsSnapshots(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	foreign := f.snap(id2)
	foreign.Hostname = "laptop"
	f.snaps = []engine.Snapshot{f.snap(id1), foreign}
	f.audit(t)
	f.snaps = []engine.Snapshot{foreign} // id1 deleted: a second reason
	both := map[string]int64{"snapshot:main/" + id2: 1, photosGone: 1}
	f.wantBlock(t, f.audit(t), both)

	res := f.audit(t)
	f.wantBlock(t, res, both)
	if len(res.Hits) != 0 {
		t.Fatalf("an unchanged block alerted again: %q", res.Hits)
	}
	f.ack(t, f.now.Add(-time.Hour)) // older than the block
	f.wantBlock(t, f.audit(t), both)
	f.ack(t, f.now.Add(time.Hour))
	if blocked, _, pending := Peek(base); !blocked || !pending {
		t.Fatalf("Peek applied the ack or does not see it: blocked %v, pending %v", blocked, pending)
	}
	f.wantBlock(t, f.audit(t), nil)
	if _, err := os.Stat(ackPath(base)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ack file not removed: %v", err)
	}

	f.wantBlock(t, f.audit(t), nil) // the foreign snapshot is still there, acknowledged
	another := f.snap(id3)
	another.Hostname = "laptop"
	f.snaps = append(f.snaps, another)
	f.wantBlock(t, f.audit(t), map[string]int64{"snapshot:main/" + id3: 1})
}

// An ack never hides a loss no audit has reported: the audit probes against
// the old baselines first, and applies the ack only when it is complete and
// found nothing larger than what was alerted.
func TestAckDoesNotCoverALaterLoss(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	ack := func() { // an ack given now, before the next audit
		f.ack(t, f.now.Add(time.Minute))
		f.now = f.now.Add(time.Hour)
	}
	f.snaps = []engine.Snapshot{f.snap(id1), f.snap(id2), f.snap(id3), f.snap(id4)}
	f.audit(t)
	f.snaps = f.snaps[1:]
	f.wantBlock(t, f.audit(t), map[string]int64{photosGone: 1})
	ack()
	f.snaps = nil // the rest goes after the ack, before the audit that would apply it
	res := f.audit(t)
	f.wantBlock(t, res, map[string]int64{photosGone: 4})
	if len(res.Hits) != 1 {
		t.Fatalf("the grown loss was not alerted: %q", res.Hits)
	}
	if _, _, pending := Peek(base); pending {
		t.Fatal("the ack for the smaller loss is still pending")
	}
	f.now = f.now.Add(time.Hour)
	f.wantBlock(t, f.audit(t), map[string]int64{photosGone: 4}) // nor does a later audit apply it

	ack()
	f.snapErr = errors.New("restic: connection refused")
	f.wantBlock(t, f.audit(t), map[string]int64{photosGone: 4}) // an incomplete audit applies no ack
	f.snapErr = nil
	f.snaps = []engine.Snapshot{f.snap(id1)}
	f.wantBlock(t, f.audit(t), nil)
	// what that audit saw is the new baseline
	f.snaps = nil
	f.wantBlock(t, f.audit(t), map[string]int64{photosGone: 1})
}

func TestUnreadableStateBlocks(t *testing.T) {
	f := newFake(t)
	base := f.c.General.BaseDir
	if blocked, reasons, _ := Peek(base); blocked || reasons != nil {
		t.Fatalf("no state yet: blocked %v, %q", blocked, reasons)
	}
	retentionPath := filepath.Join(state.Dir(base), "retention-main.json")
	for _, p := range []string{blockPath(base), lastPath(base), retentionPath} {
		if err := state.WriteFile(p, []byte("{")); err != nil {
			t.Fatal(err)
		}
		if _, err := Audit(context.Background(), f.deps()); err == nil {
			t.Errorf("the audit passed with a corrupt %s", filepath.Base(p))
		}
		if blocked, reasons, _ := Peek(base); p == blockPath(base) && (!blocked || len(reasons) != 1) {
			t.Errorf("corrupt state must read as blocked: %v %q", blocked, reasons)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}
