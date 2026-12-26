package sets

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/state"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestResolveSortsAndRejectsUnknownNames(t *testing.T) {
	c := &config.Config{Sets: []config.Set{{Name: "b", Order: 1}, {Name: "z"}, {Name: "a", Order: 1}, {Name: "c"}}}
	names := func(ss []config.Set) string {
		var n []string
		for _, s := range ss {
			n = append(n, s.Name)
		}
		return strings.Join(n, ",")
	}
	if got, err := Resolve(c); err != nil || names(got) != "c,z,a,b" {
		t.Errorf("all = %s %v", names(got), err)
	}
	if got, err := Resolve(c, "b", "c"); err != nil || names(got) != "c,b" {
		t.Errorf("named = %s %v", names(got), err)
	}
	if _, err := Resolve(c, "c", "nope"); err == nil {
		t.Error("an unknown set name was accepted")
	}
	if c.Sets[0].Name != "b" {
		t.Error("Resolve reordered the config")
	}
}

// start, run-due and forget resolve through ResolveRemote; restore and status use RemoteSets.
func TestDiskOnlySetsStayOutOfTheRemoteCopy(t *testing.T) {
	c := &config.Config{Sets: []config.Set{{Name: "a", Repo: "main"}, {Name: "d"}}}
	if got, err := ResolveRemote(c); err != nil || len(got) != 1 || got[0].Name != "a" {
		t.Errorf("all = %v %v", got, err)
	}
	if _, err := ResolveRemote(c, "a", "d"); err == nil {
		t.Error("a disk-only set was accepted by name")
	}
	if got := c.RemoteSets(); len(got) != 1 || got[0].Name != "a" || len(c.Sets) != 2 {
		t.Errorf("RemoteSets = %v, config %v", got, c.Sets)
	}
}

func TestSanityBand(t *testing.T) {
	last := Stats{Files: 1000, Bytes: 1 << 30}
	tests := []struct {
		name      string
		band      config.Sanity
		cur, last Stats
		wantErr   bool
	}{
		{"min files missed", config.Sanity{MinFiles: 10}, Stats{Files: 9}, Stats{}, true},
		{"min files met", config.Sanity{MinFiles: 10}, Stats{Files: 10}, Stats{}, false},
		{"min bytes missed", config.Sanity{MinBytes: 100}, Stats{Bytes: 99}, Stats{}, true},
		{"shrink within", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 900, Bytes: 1 << 30}, last, false},
		{"files shrink", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 899, Bytes: 1 << 30}, last, true},
		{"bytes shrink", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 1000, Bytes: 1 << 29}, last, true},
		{"no last success", config.Sanity{MaxShrinkPct: 1}, Stats{Files: 1}, Stats{}, false},
		{"no band", config.Sanity{}, Stats{Files: 1}, last, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := checkSanity(tt.band, tt.cur, tt.last); (err != nil) != tt.wantErr {
				t.Errorf("err = %v, want error %v", err, tt.wantErr)
			}
		})
	}
}

func TestExcludePatternsMoveToTheBackedUpPath(t *testing.T) {
	from := []string{"/V1/photos", "/V1/photos/lib"}
	to := []string{"/V1/.offsite-snap/photos/0/photos", "/V1/.offsite-snap/photos/1"}
	tests := []struct{ in, want string }{
		{"/V1/photos/thumbs/*", "/V1/.offsite-snap/photos/0/photos/thumbs/*"},
		{"!/V1/photos/thumbs/.photos", "!/V1/.offsite-snap/photos/0/photos/thumbs/.photos"},
		{"/V1/photos/lib/a", "/V1/.offsite-snap/photos/1/a"}, // longest path wins
		{"/V1/photos2/x", "/V1/photos2/x"},
		{"*.tmp", "*.tmp"},
		{"# /V1/photos/x", "# /V1/photos/x"},
	}
	for _, tt := range tests {
		if got := mapPattern(tt.in, from, to); got != tt.want {
			t.Errorf("mapPattern(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestDriftFindsUncoveredEntries(t *testing.T) {
	root := t.TempDir()
	for _, d := range []string{"photos", "docs", "media", "new", "@eaDir", ".offsite-snap", "app", "tool"} {
		must(t, os.Mkdir(filepath.Join(root, d), 0o700))
	}
	must(t, os.WriteFile(filepath.Join(root, "stray.txt"), nil, 0o600))
	c := &config.Config{
		General: config.General{
			BaseDir:     filepath.Join(root, "tool", "internxt-offsite"),
			DriftRoots:  []string{root, filepath.Join(root, "missing")},
			DriftIgnore: []string{filepath.Join(root, "media")},
		},
		Sets: []config.Set{{Paths: []string{filepath.Join(root, "photos")}}, {Paths: []string{root + "/docs", root + "/app/data"}}},
	}
	got, err := Drift(c)
	if want := []string{root + "/new", root + "/stray.txt"}; !slices.Equal(got, want) {
		t.Errorf("Drift = %q, want %q", got, want)
	}
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing root: err = %v", err)
	}
	c.General.DriftRoots = nil
	if got, err := Drift(c); got != nil || err != nil {
		t.Errorf("no roots = %q %v", got, err)
	}
}

// hook writes a script under base that logs its env to logs/<name> and exits with code.
func hook(t *testing.T, base, name, code string) string {
	t.Helper()
	rel := "etc/" + name + ".sh"
	body := "#!/bin/sh\necho \"$SET_NAME|$SNAPSHOT_PATH|$SET_PATHS|$BASE_DIR|$STATE_DIR|$HOOK_RESULT\" >\"$BASE_DIR/logs/" + name + "\"\nexit " + code + "\n"
	must(t, os.WriteFile(filepath.Join(base, rel), []byte(body), 0o700))
	return rel
}

// fixture makes base_dir and a live source with 2 entries (5 bytes) plus an @eaDir to skip.
func fixture(t *testing.T, preCode string) (*Runner, config.Set) {
	t.Helper()
	dir := t.TempDir()
	base, src := filepath.Join(dir, "base"), filepath.Join(dir, "src")
	for _, d := range []string{filepath.Join(base, "logs"), filepath.Join(base, "etc"), filepath.Join(src, "a", "@eaDir")} {
		must(t, os.MkdirAll(d, 0o700))
	}
	must(t, os.WriteFile(filepath.Join(src, "a", "f"), []byte("12345"), 0o600))
	must(t, os.WriteFile(filepath.Join(src, "a", "@eaDir", "thumb"), []byte("xxxxxxxx"), 0o600))
	must(t, os.Symlink("f", filepath.Join(src, "a", "link")))
	must(t, os.WriteFile(filepath.Join(base, "etc", "x.exclude"), []byte(src+"/a/f\n*.tmp\n"), 0o600))
	s := config.Set{
		Name: "docs", Paths: []string{src}, ExcludeFile: "etc/x.exclude",
		PreHook: hook(t, base, "pre", preCode), PostHook: hook(t, base, "post", "0"),
		HookTimeout: config.Duration(10 * time.Second),
	}
	return &Runner{BaseDir: base}, s
}

func read(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	must(t, err)
	return string(data)
}

func TestHooksRunAroundALiveBackup(t *testing.T) {
	r, s := fixture(t, "0")
	ctx := context.Background()
	p, err := r.Prepare(ctx, s)
	must(t, err)
	if !slices.Equal(p.Paths, s.Paths) || p.Stats.Files != 2 || p.Stats.Bytes != 5 {
		t.Errorf("Prepared = %+v", p)
	}
	stateDir := filepath.Join(r.BaseDir, "state")
	if got, want := read(t, filepath.Join(r.BaseDir, "logs", "pre")), "docs|"+s.Paths[0]+"|"+s.Paths[0]+"|"+r.BaseDir+"|"+stateDir+"|\n"; got != want {
		t.Errorf("pre env = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(r.BaseDir, "logs", "post")); err == nil {
		t.Error("post ran before the backup of a live set")
	}
	ex := read(t, p.ExcludeFile)
	for _, want := range []string{"\n[#]recycle\n", "\n" + s.Paths[0] + "/**/.offsite-snap\n", "\n" + s.Paths[0] + "/a/f\n" + s.Paths[0] + "/**/*.tmp\n"} {
		if !strings.Contains(ex, want) {
			t.Errorf("exclude file lacks %q:\n%s", want, ex)
		}
	}

	must(t, r.Finish(ctx, p, nil))
	if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); !strings.HasSuffix(got, "|ok\n") {
		t.Errorf("post env = %q", got)
	}
	var last Stats
	must(t, state.Read(filepath.Join(stateDir, "set-docs.json"), &last))
	if last.Files != 2 || last.Bytes != 5 {
		t.Errorf("recorded stats = %+v", last)
	}
}

// A missed band backs the set up all the same and fails it afterwards, once:
// the new size is the next baseline.
func TestShrinkFailsTheSetOnce(t *testing.T) {
	r, s := fixture(t, "0")
	s.Sanity.MaxShrinkPct = 10
	run := func() error {
		t.Helper()
		p, err := r.Prepare(context.Background(), s)
		must(t, err)
		return r.Finish(context.Background(), p, nil)
	}
	must(t, run())
	must(t, os.Remove(filepath.Join(s.Paths[0], "a", "link")))
	if err := run(); err == nil {
		t.Error("losing half of the files was not reported")
	}
	if err := run(); err != nil {
		t.Errorf("the same shrink was reported twice: %v", err)
	}
}

// A dry run reads the live paths: no hook runs, no snapshot is made, no stats are recorded.
func TestDryRunRunsNoHookAndRecordsNothing(t *testing.T) {
	r, s := fixture(t, "0")
	r.DryRun, s.Snapshot = true, "btrfs"
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	must(t, r.Finish(context.Background(), p, nil))
	if !slices.Equal(p.Paths, s.Paths) || p.Stats.Files != 2 {
		t.Errorf("Prepared = %+v, want the live paths counted", p)
	}
	for _, f := range []string{"logs/pre", "logs/post", "state/set-docs.json"} {
		if _, err := os.Stat(filepath.Join(r.BaseDir, f)); err == nil {
			t.Errorf("a dry run left %s", f)
		}
	}
}

func TestPostHookRunsAfterACancelledBackup(t *testing.T) {
	r, s := fixture(t, "0")
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // SIGTERM during the backup: post must still run
	must(t, r.Finish(ctx, p, context.Canceled))
	if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); !strings.HasSuffix(got, "|fail\n") {
		t.Errorf("post env = %q", got)
	}
	if _, err := os.Stat(filepath.Join(r.BaseDir, "state", "set-docs.json")); err == nil {
		t.Error("stats recorded for a failed backup")
	}
}

// The post hook starts what pre stopped: when it fails a service may be down.
func TestFailedPostHookFailsTheSet(t *testing.T) {
	r, s := fixture(t, "0")
	s.PostHook = hook(t, r.BaseDir, "post", "1")
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	if err := r.Finish(context.Background(), p, nil); err == nil {
		t.Error("a failed post hook was not reported")
	}
}

func TestPostHookRunsWhenPrepareFails(t *testing.T) {
	tests := []struct {
		name    string
		preCode string
		edit    func(t *testing.T, s *config.Set)
	}{
		{"pre hook fails", "1", func(*testing.T, *config.Set) {}},
		{"empty source", "0", func(t *testing.T, s *config.Set) {
			must(t, os.RemoveAll(s.Paths[0]))
			must(t, os.Mkdir(s.Paths[0], 0o700))
		}},
		{"unreadable dir", "0", func(t *testing.T, s *config.Set) {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			must(t, os.Mkdir(filepath.Join(s.Paths[0], "locked"), 0o000))
		}},
		{"exclude file missing", "0", func(_ *testing.T, s *config.Set) { s.ExcludeFile = "etc/nope" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, s := fixture(t, tt.preCode)
			tt.edit(t, &s)
			p, err := r.Prepare(context.Background(), s)
			if p != nil || err == nil {
				t.Fatalf("Prepare = %v, %v; want an error", p, err)
			}
			if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); !strings.HasSuffix(got, "|fail\n") {
				t.Errorf("post env = %q, want HOOK_RESULT=fail", got)
			}
		})
	}
}

func TestBadPathIsRefusedBeforeHooks(t *testing.T) {
	r, s := fixture(t, "0")
	for _, target := range []string{filepath.Join(r.BaseDir, "etc"), filepath.Dir(r.BaseDir)} {
		link := filepath.Join(t.TempDir(), "sneaky")
		must(t, os.Symlink(target, link))
		s.Paths = []string{link}
		if _, err := r.Prepare(context.Background(), s); err == nil {
			t.Fatalf("a symlink to %s was accepted: it would back up our secrets", target)
		}
	}
	s.Paths = []string{filepath.Join(t.TempDir(), "gone")}
	if _, err := r.Prepare(context.Background(), s); err == nil {
		t.Error("missing path: want error")
	}
	if _, err := os.Stat(filepath.Join(r.BaseDir, "logs", "pre")); err == nil {
		t.Error("pre hook ran for a refused set")
	}
}

// snapFixture is fixture with the source copied onto a real btrfs subvolume.
// Create/snapshot are real; delete and list need root, so a wrapper fakes them
// as in the snapshot package tests. It returns the snapshot location.
func snapFixture(t *testing.T) (*Runner, config.Set, string) {
	t.Helper()
	btrfs, err := exec.LookPath("btrfs")
	if err != nil {
		t.Skip("no btrfs binary")
	}
	r, s := fixture(t, "0")
	vol := t.TempDir()
	share := filepath.Join(vol, "share")
	if out, err := exec.Command(btrfs, "subvolume", "create", share).CombinedOutput(); err != nil {
		t.Skipf("TMPDIR is not on btrfs or create is not allowed: %s", out)
	}
	live := filepath.Join(share, "src")
	if out, err := exec.Command("cp", "-a", s.Paths[0], live).CombinedOutput(); err != nil { // rename cannot cross subvolumes
		t.Fatalf("cp: %v %s", err, out)
	}
	// docs and src are also directories above the files (<vol>/.offsite-snap/docs/0/src): as bare
	// lines they must not leave the set empty, and neither must a variable that is not set
	must(t, os.WriteFile(filepath.Join(r.BaseDir, "etc", "x.exclude"), []byte(live+"/a/f\ndocs\nsrc\n$IXO_NOT_SET\n"), 0o600))
	s.Paths, s.Snapshot = []string{live}, "btrfs"
	r.Snap.Bin = filepath.Join(vol, "fakebtrfs")
	must(t, os.WriteFile(r.Snap.Bin, []byte("#!/bin/sh\ncase \"$1 $2\" in\n\"subvolume list\") ;;\n"+
		"\"subvolume delete\") "+btrfs+" property set \"$3\" ro false && rm -rf \"$3\" ;;\n*) exec "+btrfs+" \"$@\" ;;\nesac\n"), 0o700))
	r.Snap.MountInfo = filepath.Join(vol, "mountinfo")
	must(t, os.WriteFile(r.Snap.MountInfo, []byte("1 1 0:1 / "+vol+" rw - btrfs /dev/x rw\n"), 0o600))
	snap := filepath.Join(vol, ".offsite-snap", "docs", "0")
	t.Cleanup(func() { _ = exec.Command(r.Snap.Bin, "subvolume", "delete", snap).Run() })
	return r, s, snap
}

func TestSnapshotSetIsBackedUpFromItsSnapshot(t *testing.T) {
	r, s, snap := snapFixture(t)
	must(t, os.WriteFile(filepath.Join(s.Paths[0], "g"), []byte("g"), 0o600))
	must(t, os.MkdirAll(filepath.Join(s.Paths[0], ".offsite-snap", "x"), 0o700)) // another tool's leftover: never backed up
	must(t, os.WriteFile(filepath.Join(s.Paths[0], ".offsite-snap", "x", "h"), []byte("h"), 0o600))
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	want := filepath.Join(snap, "src")
	if !slices.Equal(p.Paths, []string{want}) || p.Stats.Files != 3 {
		t.Fatalf("Prepared = %+v", p)
	}
	if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); !strings.Contains(got, "|"+want+"|") || !strings.HasSuffix(got, "|ok\n") {
		t.Errorf("post must run right after the snapshot: %q", got)
	}
	if ex := read(t, p.ExcludeFile); !strings.Contains(ex, "\n"+want+"/a/f\n") {
		t.Errorf("exclude not mapped to the snapshot:\n%s", ex)
	}
	// the snapshot path lies below .offsite-snap: restic must still see its files
	// (g; a/f is excluded, restic does not count the symlink, .offsite-snap/x/h is never)
	if got := resticFiles(t, p); got != 1 {
		t.Errorf("restic processed %d files through the generated excludes, want 1", got)
	}
	must(t, os.Remove(filepath.Join(r.BaseDir, "logs", "post")))
	must(t, r.Finish(context.Background(), p, nil))
	if _, err := os.Stat(filepath.Join(r.BaseDir, "logs", "post")); err == nil {
		t.Error("post ran twice")
	}
	if _, err := os.Lstat(snap); !os.IsNotExist(err) {
		t.Errorf("snapshot left after Finish: %v", err)
	}
}

// A folder's name may hold what restic reads as a pattern or a variable: the excludes still apply.
func TestExcludesBelowAnOddFolderName(t *testing.T) {
	r, s := fixture(t, "0")
	odd := filepath.Join(t.TempDir(), "a[1] *$HOME")
	must(t, os.Rename(s.Paths[0], odd))
	s.Paths = []string{odd}
	must(t, os.WriteFile(filepath.Join(r.BaseDir, "etc", "x.exclude"), []byte(odd+"/a/f\n*.tmp\n"), 0o600))
	for _, f := range []string{"g", "x.tmp"} {
		must(t, os.WriteFile(filepath.Join(odd, f), []byte(f), 0o600))
	}
	p, err := r.Prepare(t.Context(), s)
	must(t, err)
	if got := resticFiles(t, p); got != 1 { // only g
		t.Errorf("restic processed %d files, want 1", got)
	}
	must(t, r.Finish(t.Context(), p, nil))
}

// A SIGTERM during the post hook that follows the snapshot must not kill it:
// Finish skips post afterwards, so whatever pre stopped would stay stopped.
func TestEarlyPostSurvivesCancel(t *testing.T) {
	r, s, snap := snapFixture(t)
	logs := filepath.Join(r.BaseDir, "logs")
	must(t, os.WriteFile(filepath.Join(r.BaseDir, s.PostHook), []byte("#!/bin/sh\ncd \"$BASE_DIR/logs\"\ntouch started\n"+
		"until [ -e go ]; do sleep 0.01; done\necho done >post\n"), 0o700))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prepared := make(chan error, 1)
	go func() { _, err := r.Prepare(ctx, s); prepared <- err }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(logs, "started")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the post hook did not start")
		}
	}
	cancel()
	select {
	case err := <-prepared:
		t.Fatalf("Prepare ended before its post hook: %v", err)
	case <-time.After(200 * time.Millisecond): // a killed hook ends well within this
	}
	must(t, os.WriteFile(filepath.Join(logs, "go"), nil, 0o600))
	if err := <-prepared; !errors.Is(err, context.Canceled) {
		t.Errorf("Prepare after cancel: %v", err)
	}
	if got := read(t, filepath.Join(logs, "post")); got != "done\n" {
		t.Errorf("post log = %q, want the hook to finish", got)
	}
	if _, err := os.Lstat(snap); !os.IsNotExist(err) {
		t.Errorf("snapshot left after a cancelled Prepare: %v", err)
	}
}

// resticFiles runs restic backup --dry-run over p and returns total_files_processed.
func resticFiles(t *testing.T, p *Prepared) int {
	t.Helper()
	bin, err := exec.LookPath("restic")
	if err != nil {
		if bin, err = filepath.Abs("../../.tools/bin/restic"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("no restic binary (make tools)")
	}
	dir := t.TempDir()
	env := append(os.Environ(), "RESTIC_PASSWORD=x", "RESTIC_REPOSITORY="+filepath.Join(dir, "repo"), "RESTIC_CACHE_DIR="+filepath.Join(dir, "cache"))
	run := func(args ...string) []byte {
		cmd := exec.Command(bin, args...)
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("restic %s: %v", args[0], err)
		}
		return out
	}
	run("init", "-q")
	out := run(append([]string{"backup", "--dry-run", "--json", "--exclude-file", p.ExcludeFile, "--"}, p.Paths...)...)
	var sum struct {
		Type  string `json:"message_type"`
		Files int    `json:"total_files_processed"`
	}
	for l := range strings.Lines(string(out)) {
		if json.Unmarshal([]byte(l), &sum) == nil && sum.Type == "summary" {
			return sum.Files
		}
	}
	t.Fatalf("no restic summary:\n%s", out)
	return 0
}

func TestSymlinkedPathIsBackedUpAsItsTarget(t *testing.T) {
	r, s := fixture(t, "0")
	link := filepath.Join(t.TempDir(), "link")
	must(t, os.Symlink(s.Paths[0], link))
	want := s.Paths[0]
	s.Paths = []string{link}
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	if !slices.Equal(p.Paths, []string{want}) || p.Stats.Files != 2 {
		t.Errorf("Prepared paths %q stats %+v, want the resolved %s", p.Paths, p.Stats, want)
	}
	must(t, r.Finish(context.Background(), p, nil))
}

func TestDiskCopyHasItsOwnSnapshotAndStats(t *testing.T) {
	r, s, snap := snapFixture(t)
	r.Copy = "disk"
	p, err := r.Prepare(context.Background(), s)
	must(t, err)
	diskSnap := filepath.Join(filepath.Dir(filepath.Dir(snap)), "docs.disk", "0") // its own slot: the remote's may be in use
	if want := filepath.Join(diskSnap, "src"); !slices.Equal(p.Paths, []string{want}) || p.ExcludeFile != "" {
		t.Fatalf("Prepared = %+v, want paths [%s] and no restic exclude file", p, want)
	}
	must(t, r.Finish(context.Background(), p, nil))
	if _, err := os.Stat(filepath.Join(r.BaseDir, "state", "set-docs.disk.json")); err != nil {
		t.Errorf("disk stats: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.BaseDir, "state", "set-docs.json")); err == nil {
		t.Error("the disk copy wrote the remote's stats")
	}
	if _, err := os.Lstat(diskSnap); !os.IsNotExist(err) {
		t.Errorf("snapshot left after Finish: %v", err)
	}
}

// The remote and the disk copy of a set with hooks never run its hooks at the same time.
func TestSecondCopyWaitsForTheFirstOnesHooks(t *testing.T) {
	remote, s := fixture(t, "0")
	disk := &Runner{BaseDir: remote.BaseDir, Copy: "disk"}
	ctx := context.Background()
	first, err := remote.Prepare(ctx, s)
	must(t, err)

	cancelled, cancel := context.WithCancel(ctx)
	cancel() // gives up at the first wait
	if _, err := disk.Prepare(cancelled, s); !errors.Is(err, context.Canceled) {
		t.Fatalf("Prepare while the other copy holds the hooks: %v", err)
	}
	if _, err := os.Stat(filepath.Join(remote.BaseDir, "logs", "post")); err == nil {
		t.Fatal("the second copy ran post while the first one's hooks held the set")
	}

	must(t, remote.Finish(ctx, first, nil))
	second, err := disk.Prepare(ctx, s)
	must(t, err)
	must(t, disk.Finish(ctx, second, nil))
}

// Only lines that rsync reads as restic does are taken, so both copies hold the same files.
func TestRsyncExcludesTakesOnlyWhatResticReadsTheSame(t *testing.T) {
	base := t.TempDir()
	s := config.Set{Paths: []string{"/V1/photos", "/V1/docs"}}
	always, err := RsyncExcludes(base, s, 0)
	if err != nil || !slices.Contains(always, "--exclude=@eaDir") {
		t.Fatalf("no exclude file: %q %v, want the names never backed up", always, err)
	}
	s.ExcludeFile = "x.exclude"
	excludes := func(lines string) ([]string, error) {
		must(t, os.WriteFile(filepath.Join(base, s.ExcludeFile), []byte(lines), 0o600))
		return RsyncExcludes(base, s, 0)
	}
	got, err := excludes("# note\n\n  *.tmp  \nThumbs.db\n/V1/photos/cache/\n/V1/photos/a b\n/V1/docs/x\n")
	want := append(always, "--exclude=*.tmp", "--exclude=Thumbs.db", "--exclude=/cache", "--exclude=/a b")
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q %v, want %q", got, err, want)
	}
	for _, line := range []string{"*.t?p", "[abc]", "!keep", "$HOME", `a\b`, "**", "a/b", "- tmp", "+ tmp", "/V1/photos/*.jpg", "/V1/photos"} {
		if got, err := excludes("ok\n" + line); err == nil {
			t.Errorf("%q was accepted: %q", line, got)
		}
	}
}
