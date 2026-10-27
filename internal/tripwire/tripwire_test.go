package tripwire

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
	"github.com/NGarate/internxt-offsite/internal/retention"
	"github.com/NGarate/internxt-offsite/internal/state"
	"github.com/NGarate/internxt-offsite/internal/transport"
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
	trash    transport.Listing
	cfgErr   error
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
			return f.snaps, nil
		},
		Packs: func(_ context.Context, repo string) (int, error) {
			if repo != "main" {
				return 10, nil
			}
			return f.packs, nil
		},
		Usage: func(context.Context) (transport.Usage, error) {
			return transport.Usage{Used: f.used, Limit: 10 << 40}, f.usageErr
		},
		Trash:       func(context.Context) (transport.Listing, error) { return f.trash, nil },
		CheckConfig: func() error { return f.cfgErr },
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
			if b, r := Blocked(f.c.General.BaseDir); b != tt.block || len(r) != len(res.Reasons) {
				t.Errorf("Blocked() = %v %q", b, r)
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
		{"probe -", 1024 * gib, 0, errors.New(`internxt config: used space: unparsable size "-"`), 0, false, true},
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

func TestTrash(t *testing.T) {
	file := func(name string, size int64) transport.Item {
		return transport.Item{UUID: "u-" + name, PlainName: name, Size: size}
	}
	tests := []struct {
		name     string
		l        transport.Listing
		pruneAgo time.Duration // 0: never pruned
		block    bool
	}{
		{"lock files", transport.Listing{Files: []transport.Item{file(id1, 179), file(id2, 180)}}, 0, false},
		{"locks folder", transport.Listing{Folders: []transport.Item{{UUID: "u", PlainName: "locks", Type: "folder"}}}, 0, false},
		{"user files", transport.Listing{Files: []transport.Item{{UUID: "u", PlainName: "photo", Type: "jpg", Size: 5 << 20}, {UUID: "v", PlainName: id1, Type: "bin", Size: 5 << 20}}}, 0, false},
		{"pack", transport.Listing{Files: []transport.Item{file(id1, 64<<20)}}, 0, true},
		{"known snapshot file", transport.Listing{Files: []transport.Item{file(id3, 400)}}, 0, true},
		{"repo config", transport.Listing{Files: []transport.Item{file("config", 155)}}, 0, true},
		{"data folder", transport.Listing{Folders: []transport.Item{{UUID: "u", PlainName: "data"}}}, 0, true},
		{"pack folder", transport.Listing{Folders: []transport.Item{{UUID: "u", PlainName: "3f"}}}, 0, true},
		{"repo folder", transport.Listing{Folders: []transport.Item{{UUID: "u", PlainName: "restic-crit"}}}, 0, true},
		{"pack 2 days after a prune", transport.Listing{Files: []transport.Item{file(id1, 64<<20)}}, 48 * time.Hour, false},
		{"pack 4 days after a prune", transport.Listing{Files: []transport.Item{file(id1, 64<<20)}}, 96 * time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(t)
			f.snaps = []engine.Snapshot{f.snap(id3)}
			f.audit(t) // id3 becomes a known snapshot
			f.snaps = []engine.Snapshot{f.snap(id3)}
			if tt.pruneAgo > 0 {
				f.prunedAt(t, f.now.Add(time.Minute))
				f.now = f.now.Add(tt.pruneAgo)
			}
			f.trash = tt.l
			res := f.audit(t)
			if res.Blocked != tt.block {
				t.Fatalf("blocked = %v, want %v; reasons %q", res.Blocked, tt.block, res.Reasons)
			}
		})
	}
}

func TestProxyDeleteMode(t *testing.T) {
	f := newFake(t)
	f.c.Proxy.TrashMode = false
	if res := f.audit(t); !res.Blocked || !strings.Contains(res.Reasons[0], "trash_mode is off") {
		t.Fatalf("trash_mode off: %+v", res)
	}
	f = newFake(t)
	f.cfgErr = errors.New("proxy config: deleteFilesPermanently is not false although trash_mode is on")
	if res := f.audit(t); !res.Blocked || !strings.Contains(res.Reasons[0], "deleteFilesPermanently") {
		t.Fatalf("permanent deletes: %+v", res)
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
	f.trash = transport.Listing{Files: []transport.Item{{UUID: "u", PlainName: id1, Size: 64 << 20}}}
	if res := f.audit(t); !res.Blocked || len(res.Reasons) != 3 {
		t.Fatalf("not blocked by 3 reasons: %q", res.Reasons)
	}

	f.trash = transport.Listing{}
	if res := f.audit(t); !res.Blocked || len(res.Hits) != 0 {
		t.Fatalf("block must persist without new hits: %+v", res)
	}
	touch(f.now.Add(-time.Hour)) // older than the block
	if b, _ := Blocked(base); !b {
		t.Fatal("an ack older than the block cleared it")
	}
	touch(f.now.Add(time.Hour))
	if b, r := Blocked(base); b || r != nil {
		t.Fatalf("ack did not clear: %q", r)
	}
	if _, err := os.Stat(ack); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("ack file not removed: %v", err)
	}

	f.trash = transport.Listing{Files: []transport.Item{{UUID: "u", PlainName: id1, Size: 64 << 20}}}
	if res := f.audit(t); res.Blocked {
		t.Fatalf("acknowledged reasons blocked again: %q", res.Reasons)
	}
	f.snaps = append(f.snaps, engine.Snapshot{ID: id3, Time: f.now, Hostname: "evil", Tags: []string{"photos"}, Paths: []string{f.src}})
	if res := f.audit(t); !res.Blocked || len(res.Reasons) != 1 || !strings.Contains(res.Reasons[0], "33333333") {
		t.Fatalf("a new foreign snapshot must block: %q", res.Reasons)
	}
}

func TestAckLeavesProxyCheck(t *testing.T) {
	f := newFake(t)
	f.cfgErr = errors.New("proxy config: deleteFilesPermanently is not false")
	f.audit(t)
	ack, at := ackPath(f.c.General.BaseDir), f.now.Add(time.Hour)
	if err := os.WriteFile(ack, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(ack, at, at); err != nil {
		t.Fatal(err)
	}
	f.now = at.Add(time.Hour)
	if res := f.audit(t); !res.Blocked {
		t.Fatal("an ack must not silence a proxy still deleting permanently")
	}
}

func TestBlockedUnreadable(t *testing.T) {
	base := t.TempDir()
	if b, r := Blocked(base); b || r != nil {
		t.Fatalf("no state: %v %q", b, r)
	}
	if err := state.WriteFile(blockPath(base), []byte("{")); err != nil {
		t.Fatal(err)
	}
	if b, r := Blocked(base); !b || len(r) != 1 {
		t.Fatalf("corrupt state must block: %v %q", b, r)
	}
}
