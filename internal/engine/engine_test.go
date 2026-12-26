package engine

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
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

func TestNewRefusesUnknownRepoAndQuotedTimetable(t *testing.T) {
	if _, err := New(testConfig("/base"), "main"); err == nil {
		t.Error("unknown repo: want error")
	}
	c := testConfig("/base")
	c.Bandwidth.Timetable = `00:00,1M" --delete`
	if _, err := New(c, "crit"); err == nil {
		t.Error("quoted timetable: want error")
	}
}

// restic reads each -o value as a CSV record, so an unquoted comma would cut rclone.args short.
func TestTimetableCommasSurviveResticOptionParsing(t *testing.T) {
	e, _ := fake(t)
	var opts []string
	args := e.args(false, "snapshots")
	for i, a := range args {
		if a != "-o" {
			continue
		}
		fields, err := csv.NewReader(strings.NewReader(args[i+1])).Read()
		if err != nil || len(fields) != 1 {
			t.Fatalf("-o %s: %q, %v; want one field", args[i+1], fields, err)
		}
		opts = append(opts, fields...)
	}
	if !strings.Contains(strings.Join(opts, "\n"), `--bwlimit "`+e.BWLimit+`"`) {
		t.Errorf("options %q do not carry the timetable", opts)
	}
}

func TestOnlyForgetAndPruneGetDeleteRights(t *testing.T) {
	e, dir := fake(t)
	ctx := context.Background()
	calls := []struct {
		name      string
		run       func() error
		mayDelete bool
	}{
		{"init", func() error { return e.Init(ctx) }, false},
		{"backup", func() error { _, err := e.Backup(ctx, BackupOpts{Host: "nas", Paths: []string{"/a"}}, nil); return err }, false},
		{"unlock", func() error { return e.Unlock(ctx) }, false},
		{"check", func() error { _, err := e.Check(ctx); return err }, false},
		{"restore", func() error { return e.Restore(ctx, "abc", "/t") }, false},
		{"ls", func() error { _, err := e.Ls(ctx, "abc", "/a"); return err }, false},
		{"cat", func() error { return e.Cat(ctx, io.Discard, "pack", "ff") }, false},
		{"list", func() error { _, err := e.List(ctx, "packs"); return err }, false},
		{"forget dry run", func() error { _, err := e.Forget(ctx, "--dry-run", "--json"); return err }, false},
		{"prune dry run", func() error { _, err := e.Prune(ctx, "--dry-run"); return err }, false},
		{"forget", func() error { _, err := e.Forget(ctx, "--keep-daily", "14"); return err }, true},
		{"prune", func() error { _, err := e.Prune(ctx); return err }, true},
	}
	for _, c := range calls {
		if err := c.run(); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		argv := strings.Join(readLines(t, filepath.Join(dir, "args")), " ")
		if appendOnly := strings.Contains(argv, "--append-only"); appendOnly == c.mayDelete {
			t.Errorf("%s: append-only = %v, argv %s", c.name, appendOnly, argv)
		}
	}
}

func TestCallerEnvironmentDoesNotReachRestic(t *testing.T) {
	t.Setenv("IXO_LEAK", "x")
	e, dir := fake(t)
	if err := e.Unlock(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(readLines(t, filepath.Join(dir, "env")), "IXO_LEAK=x") {
		t.Error("caller env leaked to restic")
	}
}

func TestRestoreVerifiesAndLimitsToTheIncludes(t *testing.T) {
	e, dir := fake(t)
	if err := e.Restore(context.Background(), "abc", "/t", "/a", "/b[1]"); err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(readLines(t, filepath.Join(dir, "args")), " ")
	for _, want := range []string{"--target /t", "--verify", "--include /a", `--include /b\[1]`, "-- abc"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv lacks %q: %s", want, argv)
		}
	}
}

func TestBackupReturnsTheSummaryOfAPartialRun(t *testing.T) {
	e, dir := fake(t, "FAKE_EXIT=3", "FAKE_STDERR=error: open /src/x: permission denied")
	out := `{"message_type":"status","percent_done":0.5,"files_done":1}
not json
{"message_type":"status","percent_done":1,"files_done":2}
{"message_type":"summary","files_new":1,"data_added":748,"data_added_packed":677,"total_files_processed":5,"snapshot_id":"a6b6"}
`
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	var progress []Status
	sum, err := e.Backup(context.Background(), BackupOpts{Host: "nas", Paths: []string{"/src"}}, func(s Status) { progress = append(progress, s) })
	if exitcode.Code(err) != exitcode.Partial || !strings.Contains(err.Error(), "/src/x") {
		t.Errorf("err = %v, want Partial naming the unreadable file", err)
	}
	if want := (Summary{FilesNew: 1, DataAdded: 748, DataAddedPacked: 677, TotalFilesProcessed: 5, SnapshotID: "a6b6"}); sum == nil || *sum != want {
		t.Errorf("summary = %+v, want %+v", sum, want)
	}
	if want := []Status{{PercentDone: 0.5, FilesDone: 1}, {PercentDone: 1, FilesDone: 2}}; !slices.Equal(progress, want) {
		t.Errorf("progress = %+v, want %+v", progress, want)
	}
}

func TestBackupPassesExcludesAndDryRun(t *testing.T) {
	e, dir := fake(t)
	if _, err := e.Backup(context.Background(), BackupOpts{
		Host: "nas", Tags: []string{"crit"}, Paths: []string{"/src"},
		ExcludeFiles: []string{"/x.exclude", "/y.exclude"}, ExcludeCaches: true, DryRun: true,
	}, nil); err != nil {
		t.Fatal(err)
	}
	argv := strings.Join(readLines(t, filepath.Join(dir, "args")), " ")
	for _, want := range []string{"--host nas", "--tag crit", "--exclude-file /x.exclude", "--exclude-file /y.exclude", "--exclude-caches", "--dry-run", "-- /src"} {
		if !strings.Contains(argv, want) {
			t.Errorf("argv lacks %q: %s", want, argv)
		}
	}
	if _, err := e.Backup(context.Background(), BackupOpts{Host: "nas"}, nil); err == nil {
		t.Error("no paths: want error")
	}
}

func TestSnapshotsReadsResticJSON(t *testing.T) {
	e, dir := fake(t)
	out := `[{"id":"ab","time":"2026-10-26T04:30:00Z","tree":"cd","paths":["/src"],"hostname":"nas","tags":["crit"]}]`
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	want := []Snapshot{{ID: "ab", Time: time.Date(2026, 10, 26, 4, 30, 0, 0, time.UTC), Tree: "cd", Paths: []string{"/src"}, Hostname: "nas", Tags: []string{"crit"}}}
	got, err := e.Snapshots(context.Background(), "--tag", "crit")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("snapshots = %+v, %v; want %+v", got, err, want)
	}
	if argv := readLines(t, filepath.Join(dir, "args")); !slices.Contains(argv, "crit") {
		t.Errorf("the tag filter is lost: %q", argv)
	}
}

func TestLsReturnsOnlyTheEntriesBelowTheFolder(t *testing.T) {
	e, dir := fake(t)
	// restic 0.19.1: the snapshot, the listed dir itself, then its entries
	out := `{"id":"ab","paths":["/src"],"message_type":"snapshot","struct_type":"snapshot"}
{"name":"a","type":"dir","path":"/src/a","mtime":"2026-12-05T23:43:21Z","message_type":"node","struct_type":"node"}
{"name":"f1.txt","type":"file","path":"/src/a/f1.txt","size":4,"mtime":"2026-12-05T23:43:21Z","message_type":"node","struct_type":"node"}
{"name":"sub","type":"dir","path":"/src/a/sub","mtime":"2026-12-05T23:43:21Z","message_type":"node","struct_type":"node"}
`
	if err := os.WriteFile(filepath.Join(dir, "stdout"), []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	mtime := time.Date(2026, 12, 5, 23, 43, 21, 0, time.UTC)
	want := []Node{
		{Name: "f1.txt", Type: "file", Path: "/src/a/f1.txt", Size: 4, MTime: mtime},
		{Name: "sub", Type: "dir", Path: "/src/a/sub", MTime: mtime},
	}
	if got, err := e.Ls(context.Background(), "ab", "/src/a"); err != nil || !slices.Equal(got, want) {
		t.Errorf("ls = %+v, %v; want %+v", got, err, want)
	}
}

// quotaFull is restic 0.19.1 over rclone 1.76.0 on a full Internxt account, derived from Internxt's server code, not captured live.
const quotaFull = `rclone: 2026/11/30 02:14:07 ERROR : data/3f/3f9a0c5be1d2: Post request put error: failed to start upload: start upload: Max space used (status 420)
Save(<data/3f9a0c5be1>) returned error, retrying after 720.3ms: unexpected HTTP response (500): 500 Internal Server Error
Fatal: unable to save snapshot: unexpected HTTP response (500): 500 Internal Server Error`

func TestResticFailuresMapToExitCodes(t *testing.T) {
	sentinels := []error{ErrInterrupted, ErrNoRepo, ErrFatal}
	tests := []struct {
		code   int
		stderr string
		want   int
		is     error // the only sentinel it wraps; nil for none
	}{
		{0, "", exitcode.OK, nil},
		{3, "", exitcode.Partial, nil},
		{10, "", exitcode.Fail, ErrNoRepo},
		{11, "", exitcode.Locked, nil},
		{12, "", exitcode.Fail, nil},
		{130, "", exitcode.Fail, ErrInterrupted},
		// rclone 1.76.0 internxt backend and restic 0.19.1 lines
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:offsite/restic-crit": failed to fetch user info (re-auth failed: re-login fallback failed: re-login check failed: login: Unauthorized (status 401)): failed to fetch user info: refresh token: Unauthorized (status 401)
Fatal: unable to open repository at rclone:inxt:offsite/restic-crit: error talking HTTP to rclone: exit status 1`, exitcode.Auth, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)`, exitcode.Auth, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": mnemonic is required - please run: rclone config reconnect inxt:
Fatal: unable to open repository at rclone:inxt:x: error talking HTTP to rclone: exit status 1`, exitcode.Auth, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info: failed to fetch user info: refresh token: Payment Required (status 402)
{"message_type":"exit_error","code":1,"message":"Fatal: unable to open repository at rclone:inxt:x: error talking HTTP to rclone: exit status 1"}`, exitcode.Auth, nil},
		// a non-JSON body pushes the status onto a continuation line
		{1, "rclone: 2026/11/26 17:56:58 CRITICAL: Failed to create file system for \"inxt:x\": failed to fetch user info: failed to fetch user info: refresh token: <html>\nrclone: </html>\nrclone:  (status 402)", exitcode.Auth, nil},
		// auth wins over transport: restic adds its own 500 line to a write-path 401
		{1, `rclone: 2026/11/26 17:19:01 ERROR : data: Create repo failed to Mkdir: failed to list all folders: page 0: list folders: Unauthorized (status 401)
Fatal: Fatal: create repository at rclone:inxt:x failed: unexpected HTTP response (500): 500 Internal Server Error`, exitcode.Auth, nil},
		{1, `rclone: 2026/11/26 17:19:01 ERROR : data: Create repo failed to Mkdir: failed to list all folders: page 0: list folders: Too Many Requests (status 429): trying again in 1s`, exitcode.Transport, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info: failed to fetch user info: refresh token: Service Unavailable (status 503)`, exitcode.Transport, nil},
		{1, `Stat(<config/>) returned error, retrying after 1.066048152s: unexpected HTTP response (500): 500 Internal Server Error
Fatal: unable to open config file: unexpected HTTP response (500): 500 Internal Server Error`, exitcode.Transport, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": dial tcp 127.0.0.1:443: connect: connection refused`, exitcode.Transport, nil},
		{1, `rclone: 2026/11/26 17:56:53 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get "https://gateway.internxt.com/drive/users/cli/refresh": EOF
{"message_type":"exit_error","code":1,"message":"Fatal: unable to open repository at rclone:inxt:x: error talking HTTP to rclone: exit status 1"}`, exitcode.Transport, nil},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": didn't find section in config file ("inxt")
Fatal: unable to open repository at rclone:inxt:x: error talking HTTP to rclone: exit status 1`, exitcode.Fail, ErrFatal},
		{1, `Load(<data/ab>) returned error, retrying after 720.3ms: unexpected HTTP response (500): 500 Internal Server Error
Fatal: repository contains errors`, exitcode.Fail, ErrFatal},
		{1, `{"message_type":"error","error":{"message":"lstat: permission denied"},"during":"archival","item":"/src/i/o timeout/status 401 status 503"}
Fatal: unable to save snapshot`, exitcode.Fail, ErrFatal},
		{1, `List(data) returned error, retrying after 402.557014ms: data/4015034029 does not exist`, exitcode.Fail, ErrFatal},
		{1, `Save(<lock/ab>) returned error, retrying after 402.557014ms: unexpected HTTP response (403): 403 Forbidden`, exitcode.Fail, ErrFatal},
		{1, `rclone: 2026/11/26 17:19:01 DEBUG : pacer: low level retry 1/10 (error list folders: Unauthorized (status 401))
Fatal: unable to open config file: unexpected HTTP response (500): 500 Internal Server Error`, exitcode.Transport, nil},
		// a full account is no ErrFatal: a retry cannot help
		{1, quotaFull, exitcode.Fail, nil},
		{1, `rclone: 2026/11/26 17:19:01 ERROR : data/402/503: Post request: file already exists, refusing to overwrite in append-only mode`, exitcode.Fail, ErrFatal},
		{1, `Fatal: unable to save snapshot: lstat /src/timeout-notes.txt: permission denied`, exitcode.Fail, ErrFatal},
		{1, `rclone: 2026/11/26 17:19:01 CRITICAL: Failed to create file system for "inxt:x": failed to fetch user info: failed to fetch user info: refresh token: Forbidden (status 403)`, exitcode.Fail, ErrFatal},
		{2, "connection refused", exitcode.Fail, nil},
		{99, "", exitcode.Fail, nil},
	}
	for _, tt := range tests {
		err := (&Engine{}).exitError("op", tt.code, false, tt.stderr)
		if got := exitcode.Code(err); got != tt.want {
			t.Errorf("%d/%q: code %d (%v), want %d", tt.code, tt.stderr, got, err, tt.want)
		}
		for _, s := range sentinels {
			if errors.Is(err, s) != (s == tt.is) {
				t.Errorf("%d/%q: errors.Is(%v, %v) = %v", tt.code, tt.stderr, err, s, s != tt.is)
			}
		}
	}
}

func TestTailKeepsTheLastLines(t *testing.T) {
	var tl tail
	for i := range tailLines + 10 {
		fmt.Fprintf(&tl, "line %d\n", i)
	}
	l := strings.Split(strings.TrimSuffix(string(tl.b), "\n"), "\n")
	if len(l) != tailLines || l[len(l)-1] != fmt.Sprintf("line %d", tailLines+9) {
		t.Errorf("tail = %q", l)
	}
	endless := 1 << 20
	_, _ = tl.Write(make([]byte, endless))
	if len(tl.b) >= endless {
		t.Errorf("an endless line is kept whole: %d bytes", len(tl.b))
	}
}

func TestCancelInterruptsResticAndKillsItAfterTheGrace(t *testing.T) {
	tests := []struct {
		name, onInt string
		grace       time.Duration
		want        error
		wantCleanup bool
	}{
		{"SIGINT lets restic clean up", `: >"$FAKE_DIR/cleaned"; exit 1`, time.Minute, ErrInterrupted, true},
		{"SIGKILL when it ignores SIGINT", "", 10 * time.Millisecond, ErrInterrupted, false},
		{"finished all the same", "exit 0", time.Minute, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, dir := fake(t, "FAKE_ON_INT="+tt.onInt)
			e.Grace = tt.grace
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			started := &Lines{Fn: func([]byte) error { cancel(); return nil }}
			// a restic that is never stopped ends by itself without error
			if err := e.Cat(ctx, started, "config"); !errors.Is(err, tt.want) {
				t.Errorf("err = %v, want %v", err, tt.want)
			}
			if _, err := os.Stat(filepath.Join(dir, "cleaned")); (err == nil) != tt.wantCleanup {
				t.Errorf("cleanup ran = %v, want %v", err == nil, tt.wantCleanup)
			}
		})
	}
}

func TestIncludePatternMatchesOnlyThePath(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b.jpg":        "/a/b.jpg",
		"/a/[x]*?.jpg":    `/a/\[x]\*\?.jpg`,
		`/a/back\slash`:   `/a/back\\slash`,
		"/a/sp ace/ñ.md":  "/a/sp ace/ñ.md",
		"/a/caf\xe9[.txt": "/a/caf\xe9\\[.txt", // Latin-1, not UTF-8: the bytes pass through
	} {
		if got := EscapePattern(in); got != want {
			t.Errorf("EscapePattern(%q) = %q, want %q", in, got, want)
		}
	}
}
