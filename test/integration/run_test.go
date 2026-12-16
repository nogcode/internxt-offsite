//go:build integration

package integration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
)

// runCLI runs the built internxt-offsite binary against one base_dir.
type runCLI struct {
	t        *testing.T
	bin, cfg string
	env      []string
}

func (x *runCLI) cmd(cfg string, args ...string) *exec.Cmd {
	cmd := exec.Command(x.bin, append([]string{"-c", cfg}, args...)...)
	cmd.Env = x.env
	return cmd
}

func (x *runCLI) run(args ...string) (int, string) {
	x.t.Helper()
	out, err := x.cmd(x.cfg, args...).CombinedOutput()
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		x.t.Fatal(err)
	}
	x.t.Logf("internxt-offsite %s -> %v\n%s", strings.Join(args, " "), err, out)
	if ee != nil {
		return ee.ExitCode(), string(out)
	}
	return 0, string(out)
}

func runWrite(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func runConfig(base, src, timetable string) string {
	return strings.NewReplacer("BASE", base, "SRC", src, "TT", timetable).Replace(`[general]
base_dir = "BASE"
monitored_folders = ["SRC"]
[repos.crit]
remote = "offsite/restic-crit"
[repos.main]
remote = "offsite/restic-main"
[bandwidth]
speed_limits = "TT"
[schedule]
backup = "0 0 1 1 *" # the seed window then ends next Jan 1, whenever the test runs
verify = "0 0 2 1 *" # after that window: no verify inside the seed run
[[set]]
name = "crit"
repo = "crit"
order = 1
paths = ["SRC/crit"]
[[set]]
name = "main"
repo = "main"
order = 2
paths = ["SRC/main"]
pre_hook = "etc/hooks/pre.sh"
post_hook = "etc/hooks/post.sh"
[[set]]
name = "empty"
repo = "main"
order = 3
paths = ["SRC/empty"]
[alerts]
type = "none"
`)
}

// runSetup builds the binary and lays out base_dir like production, with
// inxt: an alias of the returned remote dir behind the fault wrapper (engRemote).
func runSetup(t *testing.T) (*runCLI, string, string, string) {
	t.Helper()
	dir := t.TempDir()
	base, src := filepath.Join(dir, "base"), filepath.Join(dir, "src")
	bin := filepath.Join(dir, "internxt-offsite")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/nogcode/internxt-offsite/cmd/internxt-offsite").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	// a copy, not a symlink: doctor and install refuse tool binaries that resolve outside base_dir
	data, err := os.ReadFile(engTool(t, "restic"))
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, filepath.Join(base, "bin", "restic"), string(data), 0o755)
	remote := engRemote(t, base)
	runWrite(t, filepath.Join(base, "secrets", "restic.pw"), "ixo-e2e-restic\n", 0o600)
	runWrite(t, filepath.Join(base, "etc", "hooks", "pre.sh"), `#!/bin/sh
echo pre >>"$STATE_DIR/hooks.log"
[ -e "$STATE_DIR/pre-fail" ] && { echo "pre: told to fail"; exit 1; }
[ -e "$STATE_DIR/pre-fault" ] && cp "$STATE_DIR/pre-fault" "$BASE_DIR/fault/serve"
exit 0
`, 0o700)
	runWrite(t, filepath.Join(base, "etc", "hooks", "post.sh"), "#!/bin/sh\necho \"post $HOOK_RESULT\" >>\"$STATE_DIR/hooks.log\"\n", 0o700)
	cfg := filepath.Join(base, "etc", "config.toml")
	runWrite(t, cfg, runConfig(base, src, "00:00,100M 23:59,100M"), 0o600)
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	engWriteTree(t, filepath.Join(src, "crit"), map[string]int{"db.dump": 2 << 20, "env/.env": 120})
	engWriteTree(t, filepath.Join(src, "main"), map[string]int{"photos/a.jpg": 1 << 20, "photos/b.jpg": 300 << 10, "x": 0})
	env := append(os.Environ(),
		"INTERNXT_OFFSITE_REMOTE_TYPE=alias",
		"INTERNXT_OFFSITE_WATCHDOG=1s,10s",
	)
	return &runCLI{t: t, bin: bin, cfg: cfg, env: env}, base, src, remote
}

func runExpect(t *testing.T, step string, code int, out string, wantCode int, wantOut ...string) {
	t.Helper()
	if code != wantCode {
		t.Fatalf("%s: exit %d, want %d\n%s", step, code, wantCode, out)
	}
	for _, w := range wantOut {
		if !strings.Contains(out, w) {
			t.Fatalf("%s: output lacks %q\n%s", step, w, out)
		}
	}
}

func runHooksLog(t *testing.T, base string) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(base, "state", "hooks.log"))
	_ = os.Remove(filepath.Join(base, "state", "hooks.log"))
	return string(b)
}

func TestRun(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	x, base, src, _ := runSetup(t)
	state := filepath.Join(base, "state")

	code, out := x.run("doctor")
	runExpect(t, "doctor before init", code, out, 1, "OK    restic: 0.19.1", "OK    rclone: 1.76.0",
		"OK    rclone conf: mode 0600, [inxt] type = alias", "OK    login: Internxt answers", "OK    quota: 1.0 GiB used of 10240.0 GiB (0%)",
		"FAIL  repo crit: not created in the remote yet: run internxt-offsite init crit")
	for _, r := range []string{"crit", "main"} {
		code, out = x.run("init", r)
		runExpect(t, "init "+r, code, out, 0, "created at")
	}
	code, out = x.run("init", "crit")
	runExpect(t, "init twice", code, out, 1)
	code, out = x.run("init", "nope")
	runExpect(t, "init unknown", code, out, 2)
	code, out = x.run("doctor")
	runExpect(t, "doctor after init", code, out, 0, "OK    repo crit: 0 snapshots", "OK    repo main: 0 snapshots")

	// init -> run -> restore is byte-exact
	code, out = x.run("start", "crit", "main")
	runExpect(t, "run", code, out, 0, "OK    set crit: snapshot", "OK    set main: snapshot")
	if log := runHooksLog(t, base); log != "pre\npost ok\n" {
		t.Fatalf("hooks.log = %q", log)
	}
	c, err := config.Load(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range []string{"crit", "main"} {
		e, err := engine.New(c, set)
		if err != nil {
			t.Fatal(err)
		}
		snaps, err := e.Snapshots(ctx, "--tag", set, "--host", "nas")
		if err != nil || len(snaps) != 1 {
			t.Fatalf("%s snapshots = %+v, %v", set, snaps, err)
		}
		target := filepath.Join(t.TempDir(), "restore")
		if err := e.Restore(ctx, snaps[0].ID, target); err != nil {
			t.Fatalf("restore %s: %v", set, err)
		}
		engCompare(t, filepath.Join(src, set), filepath.Join(target, src, set))
	}

	// the restore browser, scripted: set main, its newest version, photos/, a.jpg, yes
	rc := x.cmd(x.cfg, "restore")
	rc.Stdin = strings.NewReader("j\n" + "\n" + "j\n" + "j\n" + "j\n")
	rout, err := rc.CombinedOutput()
	if err != nil || !strings.Contains(string(rout), "Restored: ") {
		t.Fatalf("restore: %v\n%s", err, rout)
	}
	got, _ := filepath.Glob(filepath.Join(base, "restore", "main-*", src, "main", "photos", "*"))
	if len(got) != 1 || filepath.Base(got[0]) != "a.jpg" {
		t.Fatalf("restore wrote %q, want only photos/a.jpg\n%s", got, rout)
	}
	engCompare(t, filepath.Join(src, "main", "photos", "a.jpg"), got[0])

	// a failing pre hook and an empty source skip only their sets
	runWrite(t, filepath.Join(state, "pre-fail"), "", 0o600)
	code, out = x.run("start")
	runExpect(t, "run with failing sets", code, out, 3, "OK    set crit: snapshot", "FAIL  set main: pre hook",
		"FAIL  set empty: the source is empty")
	if log := runHooksLog(t, base); log != "pre\npost fail\n" {
		t.Fatalf("hooks.log after pre failure = %q", log)
	}
	_ = os.Remove(filepath.Join(state, "pre-fail"))

	// a set under its sanity band is backed up all the same, and fails afterwards so the alert fires
	orig, err := os.ReadFile(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, strings.Replace(string(orig), `name = "crit"`, "name = \"crit\"\nexpected_size = { min_files = 100000 }", 1), 0o600)
	code, out = x.run("start", "crit")
	runExpect(t, "run under the sanity band", code, out, 3, "OK    set crit: snapshot", "FAIL  set crit: smaller than expected: ")
	runWrite(t, x.cfg, string(orig), 0o600)

	// SIGTERM mid-backup: restic stops and Finish still runs the post hook
	// (Finish deletes btrfs snapshots the same way; see internal/sets and internal/snapshot tests)
	engWriteTree(t, filepath.Join(src, "main"), map[string]int{"big.bin": 16 << 20})
	slowCfg := filepath.Join(base, "etc", "slow.toml")
	runWrite(t, slowCfg, runConfig(base, src, "1M"), 0o600)
	cmd := x.cmd(slowCfg, "start", "main")
	var termOut strings.Builder
	cmd.Stdout, cmd.Stderr = &termOut, &termOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	runWaitFor(t, filepath.Join(state, "hooks.log"), "pre")
	time.Sleep(3 * time.Second) // into the upload
	start := time.Now()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	err = cmd.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 || !strings.Contains(termOut.String(), "restic interrupted") {
		t.Fatalf("SIGTERM run: %v, want exit 1 with restic interrupted\n%s", err, termOut.String())
	}
	t.Logf("SIGTERM run ended %s after the signal", time.Since(start))
	if log := runHooksLog(t, base); log != "pre\npost fail\n" {
		t.Fatalf("hooks.log after SIGTERM = %q", log)
	}

	// a rejected login stops the run before any set is prepared: 14, no pre hook, and the fix in the output
	engFault(t, base, "lsjson", faultAuth)
	code, out = x.run("start")
	runExpect(t, "run with a rejected login", code, out, 14, "rclone config reconnect inxt:")
	if log := runHooksLog(t, base); log != "" {
		t.Fatalf("hooks.log after a rejected login = %q, want no hook run", log)
	}
	code, out = x.run("doctor")
	runExpect(t, "doctor with a rejected login", code, out, 14, "FAIL  login: rclone lsjson: Internxt login failed", "SKIP  repo crit: login failed")
	code, out = x.run("init", "crit") // init and the manual actions stop at the same preflight
	runExpect(t, "init with a rejected login", code, out, 14, "rclone config reconnect inxt:")
	code, out = x.run("verify")
	runExpect(t, "verify with a rejected login", code, out, 14, "FAIL  connection: rclone lsjson: Internxt login failed")
	engFault(t, base, "lsjson", "")
	engFault(t, base, "hashsum", faultAuth)
	engFault(t, base, "cat", faultAuth)
	code, out = x.run("start", "crit")
	runExpect(t, "read-back with a rejected login", code, out, 14, "FAIL  repo crit read-back", "rclone config reconnect inxt:")
	engFault(t, base, "hashsum", "")
	engFault(t, base, "cat", "")

	// the remote goes down during the run: the set fails as transport (10) and the rest is skipped
	runWrite(t, filepath.Join(state, "pre-fault"), faultTransport, 0o600)
	code, out = x.run("start")
	runExpect(t, "run with the remote down", code, out, 10, "OK    set crit: snapshot", "FAIL  set main: restic backup: transport failure", "SKIP  set empty: not backed up, the backup stopped")
	_ = os.Remove(filepath.Join(state, "pre-fault"))
	engFault(t, base, "serve", "")

	// the remote stops answering mid-upload: restic and rclone alone keep retrying; the watchdog stops them.
	// restic still uploads here, so a 3 s threshold trips well inside the 16 s upload.
	runHooksLog(t, base) // so the wait below sees this run's pre hook
	cmd = x.cmd(slowCfg, "start", "main")
	cmd.Env = append(slices.Clip(x.env), "INTERNXT_OFFSITE_WATCHDOG=1s,3s") // the last value wins
	var downOut strings.Builder
	cmd.Stdout, cmd.Stderr = &downOut, &downOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	runWaitFor(t, filepath.Join(state, "hooks.log"), "pre")
	engFault(t, base, "lsjson", faultTransport)
	start = time.Now()
	err = cmd.Wait()
	engFault(t, base, "lsjson", "")
	t.Logf("remote down mid-upload: exit after %s\n%s", time.Since(start), downOut.String())
	if !errors.As(err, &ee) || ee.ExitCode() != 10 || !strings.Contains(downOut.String(), "connection: the remote did not answer for 3s (rclone lsjson:") {
		t.Fatalf("remote down mid-upload: %v, want exit 10 from the watchdog", err)
	}
}

func runWaitFor(t *testing.T, path, want string) {
	t.Helper()
	for range 300 {
		if b, _ := os.ReadFile(path); strings.Contains(string(b), want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s never contained %q", path, want)
}

// TestRunHangup: a closed terminal (SIGHUP) stops a run like Ctrl-C; under nohup the run goes on.
func TestRunHangup(t *testing.T) {
	t.Parallel()
	if signal.Ignored(syscall.SIGHUP) {
		t.Skip("SIGHUP is ignored in this test process (nohup): the default case cannot be shown")
	}
	x, base, src, remote := runSetup(t)
	for _, r := range []string{"crit", "main"} {
		code, out := x.run("init", r)
		runExpect(t, "init "+r, code, out, 0, "created at")
	}
	engWriteTree(t, filepath.Join(src, "main"), map[string]int{"big.bin": 1 << 20})
	slowCfg := filepath.Join(base, "etc", "slow.toml")
	runWrite(t, slowCfg, runConfig(base, src, "1M"), 0o600) // about 2 s of upload
	locks := filepath.Join(remote, "offsite", "restic-main", "locks")
	runs := filepath.Join(base, "logs", "runs")
	hangup := func(wrapper string) (int, string) {
		t.Helper()
		before, _ := os.ReadDir(runs)
		cmd := exec.Command(wrapper, x.bin, "-c", slowCfg, "start", "main")
		cmd.Env = x.env
		var out strings.Builder
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		runWaitFor(t, filepath.Join(base, "state", "hooks.log"), "pre")
		for i := 0; ; i++ { // restic backup has started: it holds a lock until it exits
			if l, _ := os.ReadDir(locks); len(l) > 0 {
				break
			}
			if i == 300 {
				t.Fatalf("restic never took its lock\n%s", out.String())
			}
			time.Sleep(100 * time.Millisecond)
		}
		_ = cmd.Process.Signal(syscall.SIGHUP)
		code := 0
		if err := cmd.Wait(); err != nil {
			code = -1
			if ee := (*exec.ExitError)(nil); errors.As(err, &ee) {
				code = ee.ExitCode() // -1 when the signal killed it
			}
		}
		t.Logf("SIGHUP run under %s -> exit %d\n%s", wrapper, code, out.String())
		if code < 0 {
			t.Fatalf("SIGHUP run under %s: killed by the signal, want an exit code\n%s", wrapper, runHooksLog(t, base))
		}
		if after, _ := os.ReadDir(runs); len(after) != len(before)+1 {
			t.Fatalf("SIGHUP run left %d new run reports, want 1", len(after)-len(before))
		}
		if l, _ := os.ReadDir(locks); len(l) != 0 {
			t.Fatalf("SIGHUP run left %d restic locks", len(l))
		}
		return code, out.String()
	}

	code, out := hangup("env") // SIGHUP keeps the disposition of the test process: default
	runExpect(t, "SIGHUP run", code, out, 1, "restic interrupted")
	if log := runHooksLog(t, base); log != "pre\npost fail\n" {
		t.Fatalf("hooks.log after SIGHUP = %q", log)
	}
	code, out = hangup("nohup")
	runExpect(t, "SIGHUP run under nohup", code, out, 0, "OK    set main: snapshot")
	if log := runHooksLog(t, base); log != "pre\npost ok\n" {
		t.Fatalf("hooks.log after SIGHUP under nohup = %q", log)
	}
}

// TestRunDeadPipe: with its output in a pipe nobody reads any more (run | tee,
// and the terminal died) the run is not killed by SIGPIPE: it ends by itself
// and leaves its report.
func TestRunDeadPipe(t *testing.T) {
	t.Parallel()
	x, base, _, _ := runSetup(t)
	for _, r := range []string{"crit", "main"} {
		code, out := x.run("init", r)
		runExpect(t, "init "+r, code, out, 0, "created at")
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd := x.cmd(x.cfg, "start", "crit", "main") // the fixture's third set is empty and fails
	cmd.Stdout, cmd.Stderr = w, w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	_, _ = w.Close(), r.Close() // the reader is gone: the first line the run prints hits a dead pipe
	if err := cmd.Wait(); err != nil {
		t.Fatalf("run with a dead output pipe: %v, want exit 0", err)
	}
	if reports, _ := os.ReadDir(filepath.Join(base, "logs", "runs")); len(reports) != 1 {
		t.Fatalf("run left %d reports, want 1", len(reports))
	}
	if log := runHooksLog(t, base); !strings.Contains(log, "post ok") {
		t.Fatalf("hooks.log = %q, want the sets backed up", log)
	}
}
