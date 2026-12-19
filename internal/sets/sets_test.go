package sets

import (
	"context"
	"encoding/json"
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

func TestResolve(t *testing.T) {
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
	if _, err := Resolve(c, "c", "nope"); err == nil || !strings.Contains(err.Error(), `unknown set "nope"`) {
		t.Errorf("unknown: %v", err)
	}
	if c.Sets[0].Name != "b" {
		t.Error("Resolve reordered the config")
	}
}

// start, run-due and forget resolve through ResolveRemote; restore and status use RemoteSets.
func TestResolveRemote(t *testing.T) {
	c := &config.Config{Sets: []config.Set{{Name: "a", Repo: "main"}, {Name: "d"}}}
	if got, err := ResolveRemote(c); err != nil || len(got) != 1 || got[0].Name != "a" {
		t.Errorf("all = %v %v", got, err)
	}
	if _, err := ResolveRemote(c, "a", "d"); err == nil || !strings.Contains(err.Error(), `set "d" goes only to the disk`) {
		t.Errorf("disk-only named: %v", err)
	}
	if got := c.RemoteSets(); len(got) != 1 || got[0].Name != "a" || len(c.Sets) != 2 {
		t.Errorf("RemoteSets = %v, config %v", got, c.Sets)
	}
}

func TestCheckSanity(t *testing.T) {
	last := Stats{Files: 1000, Bytes: 1 << 30}
	tests := []struct {
		name string
		band config.Sanity
		cur  Stats
		last Stats
		want string // "" means ok
	}{
		{"no band", config.Sanity{}, Stats{Files: 1}, Stats{}, ""},
		{"min files", config.Sanity{MinFiles: 10}, Stats{Files: 9, Bytes: 1}, Stats{}, "9 files, min_files is 10"},
		{"min files met", config.Sanity{MinFiles: 10}, Stats{Files: 10}, Stats{}, ""},
		{"min bytes", config.Sanity{MinBytes: 100}, Stats{Files: 1, Bytes: 99}, Stats{}, "min_bytes is 100"},
		{"shrink within", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 900, Bytes: 1 << 30}, last, ""},
		{"files shrink", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 899, Bytes: 1 << 30}, last, "files shrank from 1000 to 899"},
		{"bytes shrink", config.Sanity{MaxShrinkPct: 10}, Stats{Files: 1000, Bytes: 1 << 29}, last, "bytes shrank"},
		{"growth", config.Sanity{MaxShrinkPct: 1}, Stats{Files: 5000, Bytes: 1 << 40}, last, ""},
		{"no last success", config.Sanity{MaxShrinkPct: 1}, Stats{Files: 1}, Stats{}, ""},
		{"shrink off", config.Sanity{}, Stats{Files: 1}, last, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkSanity(tt.band, tt.cur, tt.last)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestMapPattern(t *testing.T) {
	from := []string{"/V1/photos", "/V1/photos/lib"}
	to := []string{"/V1/.offsite-snap/photos/0/photos", "/V1/.offsite-snap/photos/1"}
	tests := []struct{ in, want string }{
		{"/V1/photos/thumbs/*", "/V1/.offsite-snap/photos/0/photos/thumbs/*"},
		{"!/V1/photos/thumbs/.photos", "!/V1/.offsite-snap/photos/0/photos/thumbs/.photos"},
		{"  /V1/photos/x  ", "/V1/.offsite-snap/photos/0/photos/x"},
		{"/V1/photos/lib/a", "/V1/.offsite-snap/photos/1/a"}, // longest path wins
		{"/V1/photos", "/V1/.offsite-snap/photos/0/photos"},
		{"/V1/photos2/x", "/V1/photos2/x"},
		{"*.tmp", "*.tmp"},
		{"# /V1/photos/x", "# /V1/photos/x"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := mapPattern(tt.in, from, to); got != tt.want {
			t.Errorf("mapPattern(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestDrift(t *testing.T) {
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
	if err == nil || !strings.Contains(err.Error(), "missing") {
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
	body := "#!/bin/sh\necho \"$SET_NAME|$SNAPSHOT_PATH|$SET_PATHS|$BASE_DIR|$STATE_DIR|$HOOK_RESULT\" >\"$BASE_DIR/logs/" + name + "\"\necho " + name + " says hi\nexit " + code + "\n"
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

func TestPrepareFinish(t *testing.T) {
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
	for _, want := range []string{"\n@eaDir\n", "\n[#]recycle\n", "\n" + s.Paths[0] + "/**/.offsite-snap\n", "\n" + s.Paths[0] + "/a/f\n*.tmp\n"} {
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

	// the next run compares with that success: losing the file breaks a 10% band.
	// The set is backed up all the same, fails afterwards and the new size is the next baseline.
	s.Sanity.MaxShrinkPct = 10
	must(t, os.Remove(filepath.Join(s.Paths[0], "a", "link")))
	p, err = r.Prepare(ctx, s)
	must(t, err)
	if err := r.Finish(ctx, p, nil); err == nil || !strings.Contains(err.Error(), "files shrank from 2 to 1") {
		t.Errorf("shrink: err = %v", err)
	}
	must(t, state.Read(filepath.Join(stateDir, "set-docs.json"), &last))
	if last.Files != 1 {
		t.Errorf("stats after a shrink = %+v, want the new size", last)
	}
}

// A dry run reads the live paths: no hook runs, no snapshot is made, no stats are recorded.
func TestDryRun(t *testing.T) {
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

func TestFinishAfterFailedBackup(t *testing.T) {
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

func TestPrepareFailureRunsPost(t *testing.T) {
	tests := []struct {
		name    string
		preCode string
		edit    func(t *testing.T, r *Runner, s *config.Set)
		want    string
	}{
		{"pre hook fails", "1", func(*testing.T, *Runner, *config.Set) {}, "pre hook"},
		{"empty source", "0", func(t *testing.T, _ *Runner, s *config.Set) {
			must(t, os.RemoveAll(s.Paths[0]))
			must(t, os.Mkdir(s.Paths[0], 0o700))
		}, "source is empty"},
		{"unreadable dir", "0", func(t *testing.T, _ *Runner, s *config.Set) {
			if os.Geteuid() == 0 {
				t.Skip("root reads everything")
			}
			must(t, os.RemoveAll(filepath.Join(s.Paths[0], "a")))
			must(t, os.Mkdir(filepath.Join(s.Paths[0], "a"), 0o000)) // unreadable
		}, "count files"},
		{"exclude file missing", "0", func(_ *testing.T, _ *Runner, s *config.Set) { s.ExcludeFile = "etc/nope" }, "exclude_file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, s := fixture(t, tt.preCode)
			tt.edit(t, r, &s)
			p, err := r.Prepare(context.Background(), s)
			if p != nil || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Prepare = %v, %v; want error %q", p, err, tt.want)
			}
			if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); !strings.HasSuffix(got, "|fail\n") {
				t.Errorf("post env = %q, want HOOK_RESULT=fail", got)
			}
		})
	}
}

func TestPrepareRefusesBeforeHooks(t *testing.T) {
	r, s := fixture(t, "0")
	link := filepath.Join(t.TempDir(), "sneaky")
	must(t, os.Symlink(filepath.Join(r.BaseDir, "etc"), link))
	s.Paths = []string{link}
	if _, err := r.Prepare(context.Background(), s); err == nil || !strings.Contains(err.Error(), "overlaps never-backed-up") {
		t.Errorf("symlink into base_dir: err = %v", err)
	}
	s.Paths = []string{"/nonexistent-ixo-test"}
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
	must(t, os.WriteFile(filepath.Join(r.BaseDir, "etc", "x.exclude"), []byte(live+"/a/f\n"), 0o600))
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

func TestPrepareSnapshot(t *testing.T) {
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

// A SIGTERM during the post hook that follows the snapshot must not kill it:
// Finish skips post afterwards, so whatever pre stopped would stay stopped.
func TestEarlyPostSurvivesCancel(t *testing.T) {
	r, s, snap := snapFixture(t)
	must(t, os.WriteFile(filepath.Join(r.BaseDir, s.PostHook), []byte("#!/bin/sh\nsleep 1\necho done >\"$BASE_DIR/logs/post\"\n"), 0o700))
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(500 * time.Millisecond); cancel() }()
	if _, err := r.Prepare(ctx, s); err == nil {
		t.Error("Prepare after cancel: want error")
	}
	if got := read(t, filepath.Join(r.BaseDir, "logs", "post")); got != "done\n" {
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

func TestPrepareResolvesSymlinkedPath(t *testing.T) {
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

func TestDiskPrepare(t *testing.T) {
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
func TestHooksSerialized(t *testing.T) {
	remote, s := fixture(t, "0")
	disk := &Runner{BaseDir: remote.BaseDir, Copy: "disk"}
	ctx := context.Background()
	first, err := remote.Prepare(ctx, s)
	must(t, err)
	done := make(chan *Prepared)
	go func() {
		p, err := disk.Prepare(ctx, s)
		if err != nil {
			t.Error(err)
		}
		done <- p
	}()
	select {
	case <-done:
		t.Fatal("the second Prepare ran while the first one's hooks held the set")
	case <-time.After(300 * time.Millisecond):
	}
	must(t, remote.Finish(ctx, first, nil))
	select {
	case p := <-done:
		if p != nil {
			must(t, disk.Finish(ctx, p, nil))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the second Prepare did not start after the first finished")
	}
}

func TestRsyncExcludes(t *testing.T) {
	base := t.TempDir()
	s := config.Set{Paths: []string{"/V1/photos", "/V1/docs"}, ExcludeFile: "x.exclude"}
	never := "--exclude=@eaDir --exclude=#recycle --exclude=@snapshot --exclude=.offsite-snap"
	tests := []struct{ lines, want, err string }{
		{"", never, ""},
		{"# note\n\n  *.tmp  \nThumbs.db\n/V1/photos/cache/\n/V1/docs/x\n", never + " --exclude=*.tmp --exclude=Thumbs.db --exclude=/cache", ""},
		{"/V1/photos/a b", never + " --exclude=/a b", ""},
		{"ok\n*.t?p", "", `line 2: "*.t?p"`},
		{"[abc]", "", "line 1"},
		{"!keep", "", "line 1"},
		{"$HOME", "", "line 1"},
		{`a\b`, "", "line 1"},
		{"**", "", "line 1"},
		{"a/b", "", "line 1"},
		{"- tmp", "", "line 1"},
		{"/V1/photos/*.jpg", "", "line 1"},
		{"/V1/photos", "", "line 1"},
	}
	for _, tt := range tests {
		must(t, os.WriteFile(filepath.Join(base, "x.exclude"), []byte(tt.lines), 0o600))
		got, err := RsyncExcludes(base, s, 0)
		if tt.err == "" && (err != nil || strings.Join(got, " ") != tt.want) || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
			t.Errorf("%q: %q %v, want %q %q", tt.lines, got, err, tt.want, tt.err)
		}
	}
}
