package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

func testConfig(base string) *config.Config {
	c := config.Default()
	c.General.BaseDir = base
	c.Repos = map[string]config.Repo{"crit": {Remote: "offsite/restic-crit"}}
	c.Bandwidth.Timetable = "00:00,25M 08:00,1M"
	return c
}

// fake returns an Engine running testdata/fake-restic with its scratch dir and extra env.
func fake(t *testing.T, env ...string) (*Engine, string) {
	t.Helper()
	e, err := New(testConfig("/base"), "crit")
	if err != nil {
		t.Fatal(err)
	}
	if e.Restic, err = filepath.Abs("testdata/fake-restic"); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	e.Env = append(e.Env, append([]string{"FAKE_DIR=" + dir}, env...)...)
	return e, dir
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestNew(t *testing.T) {
	t.Setenv("IXO_LEAK", "x")
	e, err := New(testConfig("/base"), "crit")
	if err != nil {
		t.Fatal(err)
	}
	if e.Restic != "/base/bin/restic" || e.Rclone != "/base/bin/rclone" || e.Repo != "rclone:inxt:offsite/restic-crit" || e.Connections != 2 {
		t.Errorf("engine = %+v", e)
	}
	want := []string{"PATH=", "HOME=", "RESTIC_PASSWORD_FILE=/base/secrets/restic.pw", "RESTIC_CACHE_DIR=/base/cache",
		"RESTIC_PACK_SIZE=64", "RESTIC_COMPRESSION=auto", "RCLONE_CONFIG=/base/state/rclone.conf", "TMPDIR=/base/tmp"}
	if len(e.Env) != len(want) {
		t.Fatalf("env = %q", e.Env)
	}
	for i, w := range want {
		if !strings.HasPrefix(e.Env[i], w) {
			t.Errorf("env[%d] = %q, want prefix %q", i, e.Env[i], w)
		}
	}

	if _, err := New(testConfig("/base"), "main"); err == nil {
		t.Error("unknown repo: want error")
	}
	c := testConfig("/base")
	c.Bandwidth.Timetable = `00:00,1M" --delete`
	if _, err := New(c, "crit"); err == nil {
		t.Error("quoted timetable: want error")
	}
}

func TestArgs(t *testing.T) {
	e, _ := New(testConfig("/base"), "crit")
	tail := ` --bwlimit ""00:00,25M 08:00,1M"" --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3"`
	tests := []struct {
		mutating bool
		serve    string
	}{
		{false, `"rclone.args=serve restic --stdio --append-only` + tail},
		{true, `"rclone.args=serve restic --stdio` + tail},
	}
	for _, tt := range tests {
		want := []string{"-r", "rclone:inxt:offsite/restic-crit", "-o", "rclone.program=/base/bin/rclone",
			"-o", "rclone.connections=2", "-o", tt.serve, "snapshots"}
		if got := e.args(tt.mutating, "snapshots"); !slices.Equal(got, want) {
			t.Errorf("args(%v) =\n%q\nwant\n%q", tt.mutating, got, want)
		}
	}
}

func TestProfiles(t *testing.T) {
	t.Setenv("IXO_LEAK", "x")
	e, dir := fake(t)
	ctx := context.Background()
	calls := []struct {
		run      func() error
		sub      []string
		mutating bool
	}{
		{func() error { return e.Init(ctx) }, []string{"init", "--repository-version", "2"}, false},
		{func() error { return e.Unlock(ctx) }, []string{"unlock"}, false},
		{func() error { _, err := e.Forget(ctx, "--keep-daily", "14"); return err }, []string{"forget", "--keep-daily", "14"}, true},
		{func() error { _, err := e.Prune(ctx); return err }, []string{"prune"}, true},
		{func() error { _, err := e.Prune(ctx, "--dry-run"); return err }, []string{"prune", "--dry-run"}, false},
		{func() error { _, err := e.Check(ctx, "--read-data-subset", "1%"); return err }, []string{"check", "--read-data-subset", "1%"}, false},
		{func() error { return e.Restore(ctx, "abc", "/t", "/a", "/b") }, []string{"restore", "--target", "/t", "--include", "/a", "--include", "/b", "--", "abc"}, false},
		{func() error { return e.Cat(ctx, &strings.Builder{}, "pack", "ff") }, []string{"cat", "pack", "ff"}, false},
	}
	for _, c := range calls {
		if err := c.run(); err != nil {
			t.Fatalf("%v: %v", c.sub, err)
		}
		got := readLines(t, filepath.Join(dir, "args"))
		if want := e.args(c.mutating, c.sub...); !slices.Equal(got, want) {
			t.Errorf("argv = %q, want %q", got, want)
		}
	}
	for _, kv := range readLines(t, filepath.Join(dir, "env")) {
		if strings.HasPrefix(kv, "IXO_LEAK=") {
			t.Error("caller env leaked to restic")
		}
	}
}

func TestBackup(t *testing.T) {
	e, dir := fake(t, "FAKE_EXIT=3", "FAKE_STDERR=error: open /src/x: permission denied")
	out := `{"message_type":"status","percent_done":0.5,"total_files":2,"files_done":1,"bytes_done":10}
not json
{"message_type":"status","percent_done":1,"total_files":2,"files_done":2,"bytes_done":20}
{"message_type":"summary","files_new":1,"files_changed":1,"files_unmodified":3,"data_added":748,"data_added_packed":677,"total_files_processed":5,"total_bytes_processed":20,"snapshot_id":"a6b6"}
`
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	var st []Status
	sum, err := e.Backup(context.Background(), BackupOpts{Host: "nas", Tags: []string{"crit"}, Paths: []string{"/src"},
		ExcludeFiles: []string{"/x.exclude"}, ExcludeCaches: true, DryRun: true}, func(s Status) { st = append(st, s) })
	if exitcode.Code(err) != exitcode.Partial || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("err = %v", err)
	}
	want := Summary{FilesNew: 1, FilesChanged: 1, FilesUnmodified: 3, DataAdded: 748, DataAddedPacked: 677,
		TotalFilesProcessed: 5, TotalBytesProcessed: 20, SnapshotID: "a6b6"}
	if sum == nil || *sum != want {
		t.Errorf("summary = %+v", sum)
	}
	if len(st) != 2 || st[1].FilesDone != 2 || st[0].PercentDone != 0.5 {
		t.Errorf("progress = %+v", st)
	}
	got := readLines(t, filepath.Join(dir, "args"))
	if w := e.args(false, "backup", "--json", "--host", "nas", "--tag", "crit", "--exclude-file", "/x.exclude",
		"--exclude-caches", "--dry-run", "--", "/src"); !slices.Equal(got, w) {
		t.Errorf("argv = %q", got)
	}
	if _, err := e.Backup(context.Background(), BackupOpts{Host: "nas"}, nil); err == nil {
		t.Error("no paths: want error")
	}
}

func TestSnapshotsAndList(t *testing.T) {
	e, dir := fake(t)
	out := `[{"id":"ab","time":"2026-10-26T04:30:00Z","tree":"cd","paths":["/src"],"hostname":"nas","tags":["crit"]}]`
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := e.Snapshots(context.Background(), "--tag", "crit")
	if err != nil || len(s) != 1 || s[0].ID != "ab" || s[0].Hostname != "nas" || s[0].Time.Hour() != 4 {
		t.Fatalf("snapshots = %+v, %v", s, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte("p1\np2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ids, err := e.List(context.Background(), "packs")
	if err != nil || !slices.Equal(ids, []string{"p1", "p2"}) {
		t.Fatalf("list = %q, %v", ids, err)
	}
}

func TestExitError(t *testing.T) {
	tests := []struct {
		code        int
		interrupted bool
		stderr      string
		want        int // exit code, or -1 for ErrInterrupted
	}{
		{0, false, "", exitcode.OK},
		{0, true, "", exitcode.OK},
		{3, false, "", exitcode.Partial},
		{130, false, "", -1},
		{-1, true, "", -1},
		{1, true, "", -1},
		{10, false, "", exitcode.Fail},
		{11, false, "", exitcode.Locked},
		{12, false, "", exitcode.Fail},
		{1, false, "Fatal: unable to open repository at rclone:inxt:x: error talking HTTP to rclone: exit status 1", exitcode.Transport},
		{1, false, "dial tcp 127.0.0.1:3005: connect: connection refused", exitcode.Transport},
		{1, false, "Save(<data/ab>) returned error: 503 Service Unavailable", exitcode.Transport},
		{1, false, "Fatal: repository contains errors", exitcode.Fail},
		{2, false, "connection refused", exitcode.Fail},
		{99, false, "", exitcode.Fail},
	}
	for _, tt := range tests {
		err := exitError("op", tt.code, tt.interrupted, tt.stderr)
		if tt.want == -1 {
			if !errors.Is(err, ErrInterrupted) {
				t.Errorf("%d/%v: %v, want ErrInterrupted", tt.code, tt.interrupted, err)
			}
			continue
		}
		if got := exitcode.Code(err); got != tt.want || errors.Is(err, ErrInterrupted) {
			t.Errorf("%d/%v/%q: code %d (%v), want %d", tt.code, tt.interrupted, tt.stderr, got, err, tt.want)
		}
	}
	if err := exitError("op", 10, false, ""); !errors.Is(err, ErrNoRepo) {
		t.Errorf("10: %v, want ErrNoRepo", err)
	}
	if err := exitError("op", 1, false, "Fatal: repository contains errors"); !errors.Is(err, ErrFatal) {
		t.Errorf("1: %v, want ErrFatal", err)
	}
	if err := exitError("op", 1, false, "connection refused"); errors.Is(err, ErrFatal) {
		t.Errorf("1 transport: %v, want no ErrFatal", err)
	}
	if err := exitError("op", 12, false, ""); !strings.Contains(err.Error(), "wrong restic password") {
		t.Errorf("12: %v", err)
	}
}

func TestTail(t *testing.T) {
	var tl tail
	for i := range 60 {
		fmt.Fprintf(&tl, "line %d\n", i)
	}
	l := strings.Split(strings.TrimSuffix(string(tl.b), "\n"), "\n")
	if len(l) != tailLines || l[0] != "line 10" || l[49] != "line 59" {
		t.Errorf("tail = %q", l)
	}
	_, _ = tl.Write(make([]byte, 100<<10))
	if len(tl.b) != 64<<10 {
		t.Errorf("tail len = %d", len(tl.b))
	}
}

func TestCancel(t *testing.T) {
	tests := []struct {
		name string
		env  []string
	}{
		{"sigint", []string{"FAKE_SLEEP=5"}},
		{"sigkill after grace", []string{"FAKE_SLEEP=5", "FAKE_IGNORE_INT=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := fake(t, tt.env...)
			e.Grace = 300 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			start := time.Now()
			err := e.Unlock(ctx)
			if !errors.Is(err, ErrInterrupted) {
				t.Fatalf("err = %v, want ErrInterrupted", err)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("took %v", d)
			}
		})
	}
}
