//go:build integration

package integration

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
	"github.com/NGarate/internxt-offsite/internal/engine"
)

const runPass = "ixo-e2e-pass"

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
drift_roots = ["SRC"]
[proxy]
image = "internxt/webdav:v1.6.10@sha256:0000"
[repos.crit]
remote = "offsite/restic-crit"
[repos.main]
remote = "offsite/restic-main"
[bandwidth]
timetable = "TT"
[schedule]
run = "0 0 1 1 *" # the seed window then ends next Jan 1, whenever the test runs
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
[notify]
type = "none"
`)
}

// runSetup builds the binary and lays out base_dir like production, with a
// fake docker on PATH and the proxy URL pointed at addr.
func runSetup(t *testing.T, addr string) (*runCLI, string, string) {
	t.Helper()
	dir := t.TempDir()
	base, src := filepath.Join(dir, "base"), filepath.Join(dir, "src")
	bin := filepath.Join(dir, "internxt-offsite")
	if out, err := exec.Command("go", "build", "-o", bin, "github.com/NGarate/internxt-offsite/cmd/internxt-offsite").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	fake := filepath.Join(dir, "fakebin")
	docker, err := filepath.Abs("../../internal/transport/testdata/docker")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(docker, filepath.Join(fake, "docker")); err != nil {
		t.Fatal(err)
	}
	// copies, not symlinks: doctor and install refuse tool binaries that resolve outside base_dir
	for _, b := range []string{"restic", "rclone"} {
		data, err := os.ReadFile(engTool(t, b))
		if err != nil {
			t.Fatal(err)
		}
		runWrite(t, filepath.Join(base, "bin", b), string(data), 0o755)
	}
	runWrite(t, filepath.Join(base, "secrets", "restic.pw"), "ixo-e2e-restic\n", 0o600)
	runWrite(t, filepath.Join(base, "secrets", "webdav.pw"), runPass+"\n", 0o600)
	runWrite(t, filepath.Join(base, "secrets", "internxt.env"), "INXT_USER=none\n", 0o600)
	runWrite(t, filepath.Join(base, "proxy-home", "config.webdav.inxt"), `{"host":"0.0.0.0","customAuth":true,"deleteFilesPermanently":false}`, 0o600)
	runWrite(t, filepath.Join(base, "etc", "hooks", "pre.sh"), `#!/bin/sh
echo pre >>"$STATE_DIR/hooks.log"
[ -e "$STATE_DIR/pre-fail" ] && { echo "pre: told to fail"; exit 1; }
[ -e "$STATE_DIR/pre-kill" ] && kill "$(cat "$STATE_DIR/pre-kill")"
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
		"PATH="+fake+":"+os.Getenv("PATH"),
		"FAKE_DOCKER_LOG="+filepath.Join(dir, "docker.log"),
		`FAKE_DOCKER_PS={"Service":"inxt-webdav","State":"running","Health":"healthy"}`,
		// one canned answer serves both CLI probes of doctor: list and config
		`FAKE_DOCKER_OUT={"success":true,"list":{"folders":[],"files":[]},"config":{"Used space":"1.00 GB","Available space":"10.00 TB"}}`,
		"INTERNXT_OFFSITE_PROXY_URL=http://"+addr+"/",
		"INTERNXT_OFFSITE_WATCHDOG=1s,10s",
	)
	return &runCLI{t: t, bin: bin, cfg: cfg, env: env}, base, src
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
	ctx := context.Background()
	addr := engFreeAddr(t)
	x, base, src := runSetup(t, addr)
	remote := t.TempDir()
	dav := engStartStandIn(t, filepath.Join(base, "bin", "rclone"), remote, addr, "offsite", runPass)
	state := filepath.Join(base, "state")

	code, out := x.run("doctor")
	runExpect(t, "doctor before init", code, out, 1, "OK    restic: 0.19.1", "OK    rclone: 1.76.0",
		"OK    proxy: running (healthy)", "OK    proxy config:", "OK    entitlement:", "OK    quota: 1.0 GiB used of 10240.0 GiB (0%)",
		"FAIL  repo crit: not initialised: run internxt-offsite init crit")
	if fi, err := os.Stat(filepath.Join(base, "secrets", "rclone.conf")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("rclone.conf: %v %v", fi, err)
	}
	for _, r := range []string{"crit", "main"} {
		code, out = x.run("init", r)
		runExpect(t, "init "+r, code, out, 0, "initialised")
	}
	code, out = x.run("init", "crit")
	runExpect(t, "init twice", code, out, 1)
	code, out = x.run("init", "nope")
	runExpect(t, "init unknown", code, out, 2)
	code, out = x.run("doctor")
	runExpect(t, "doctor after init", code, out, 0, "OK    repo crit: 0 snapshots", "OK    repo main: 0 snapshots")

	// M1 Done: init -> run -> restore is byte-exact
	code, out = x.run("run", "crit", "main")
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

	// M2 Done: a failing pre hook and an empty source skip only their sets
	runWrite(t, filepath.Join(state, "pre-fail"), "", 0o600)
	code, out = x.run("run")
	runExpect(t, "run with failing sets", code, out, 3, "OK    set crit: snapshot", "FAIL  set main: pre hook",
		"FAIL  set empty: sanity: source is empty")
	if log := runHooksLog(t, base); log != "pre\npost fail\n" {
		t.Fatalf("hooks.log after pre failure = %q", log)
	}
	_ = os.Remove(filepath.Join(state, "pre-fail"))

	// SIGTERM mid-backup: restic stops and Finish still runs the post hook
	// (Finish deletes btrfs snapshots the same way; see internal/sets and internal/snapshot tests)
	engWriteTree(t, filepath.Join(src, "main"), map[string]int{"big.bin": 16 << 20})
	slowCfg := filepath.Join(base, "etc", "slow.toml")
	runWrite(t, slowCfg, runConfig(base, src, "1M"), 0o600)
	cmd := x.cmd(slowCfg, "run", "main")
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

	// a marker left by a network outage while WebDAV answers again: the run goes on
	marker := filepath.Join(state, "proxy", "AUTH_FAILED")
	runWrite(t, marker, "AUTH_FAILED test marker\n", 0o600)
	code, out = x.run("run", "crit")
	runExpect(t, "run with a stale AUTH_FAILED", code, out, 0, "OK    set crit: snapshot")

	// AUTH_FAILED with no WebDAV (the entrypoint idles after a failed login) returns 14
	dav.kill()
	code, out = x.run("run", "crit")
	runExpect(t, "run with AUTH_FAILED", code, out, 14, "AUTH_FAILED test marker")
	code, out = x.run("proxy", "status")
	runExpect(t, "proxy status with AUTH_FAILED", code, out, 14, "inxt-webdav: running (healthy)")
	code, out = x.run("doctor")
	runExpect(t, "doctor with AUTH_FAILED", code, out, 14, "WARN  auth: AUTH_FAILED test marker", "FAIL  proxy: proxy: AUTH_FAILED test marker", "SKIP  repo crit")
	_ = os.Remove(marker)
	dav = engStartStandIn(t, filepath.Join(base, "bin", "rclone"), remote, addr, "offsite", runPass)

	// proxy killed during the run: the set fails as transport (10) and the rest is skipped
	runWrite(t, filepath.Join(state, "pre-kill"), strconv.Itoa(dav.cmd.Process.Pid), 0o600)
	code, out = x.run("run")
	runExpect(t, "run with proxy killed", code, out, 10, "OK    set crit: snapshot", "FAIL  set main: restic backup: transport failure", "SKIP  set empty: run aborted")
	_ = os.Remove(filepath.Join(state, "pre-kill"))
	dav.kill()

	// proxy killed mid-upload: restic and rclone alone retry 20-45 min; the watchdog stops them
	dav = engStartStandIn(t, filepath.Join(base, "bin", "rclone"), remote, addr, "offsite", runPass)
	runHooksLog(t, base) // so the wait below sees this run's pre hook
	cmd = x.cmd(slowCfg, "run", "main")
	var killOut strings.Builder
	cmd.Stdout, cmd.Stderr = &killOut, &killOut
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	runWaitFor(t, filepath.Join(state, "hooks.log"), "pre")
	time.Sleep(3 * time.Second)
	dav.kill()
	start = time.Now()
	err = cmd.Wait()
	t.Logf("proxy killed mid-upload: exit after %s\n%s", time.Since(start), killOut.String())
	if !errors.As(err, &ee) || ee.ExitCode() != 10 || !strings.Contains(killOut.String(), "watchdog: proxy unreachable") {
		t.Fatalf("proxy killed mid-upload: %v, want exit 10 from the watchdog", err)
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
