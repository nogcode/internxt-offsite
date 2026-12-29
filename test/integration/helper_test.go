//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// Fault texts as rclone 1.76.0 prints them; the wrapper
// testdata/rclone prints one when base/fault/<subcommand> holds it.
const (
	faultAuth      = "2026/11/26 17:19:01 CRITICAL: Failed to create file system for \"inxt:\": failed to fetch user info (re-auth failed: re-login fallback failed: account requires 2FA - please run: rclone config reconnect inxt:): failed to fetch user info: refresh token: Unauthorized (status 401)\n"
	faultTransport = "2026/11/26 17:19:01 CRITICAL: Failed to create file system for \"inxt:\": failed to fetch user info: failed to fetch user info: failed to execute refresh token request: Get \"https://gateway.internxt.com/drive/users/cli/refresh\": dial tcp 127.0.0.1:443: connect: connection refused\n"
)

// cli runs the built binary against one base_dir laid out like production, with
// inxt: an alias of the local directory remote behind the fault wrapper.
type cli struct {
	t                      *testing.T
	bin, base, src, remote string
	env                    []string
}

const (
	fast = "00:00,100M 23:59,100M" // spaces and commas must survive -o and rclone.args parsing
	slow = "1M"                    // MiB/s: an upload lasts long enough to be cut
)

// newCLI writes the config with sets and a small tree in each folder of the source.
func newCLI(t *testing.T, sets string, folders ...string) *cli {
	t.Helper()
	dir := t.TempDir()
	x := &cli{
		t: t, bin: filepath.Join(dir, "internxt-offsite"), base: filepath.Join(dir, "base"), src: filepath.Join(dir, "src"), remote: filepath.Join(dir, "remote"),
		env: append(os.Environ(), "INTERNXT_OFFSITE_REMOTE_TYPE=alias", "INTERNXT_OFFSITE_WATCHDOG=1s,10s"),
	}
	if out, err := exec.Command("go", "build", "-o", x.bin, "github.com/nogcode/internxt-offsite/cmd/internxt-offsite").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	// a copy, not a symlink: doctor and install refuse tool binaries that resolve outside base_dir
	runWrite(t, x.path("bin/restic"), readFile(t, engTool(t, "restic")), 0o755)
	runWrite(t, x.path("bin/rclone"), readFile(t, "testdata/rclone"), 0o755)
	if err := os.Symlink(engTool(t, "rclone"), x.path("bin/rclone.real")); err != nil {
		t.Fatal(err)
	}
	x.fault("about", "out\n"+`{"total":10995116277760,"used":1073741824}`+"\n") // no test depends on the host's disk
	runWrite(t, x.path("secrets/rclone.conf"), "[inxt]\ntype = alias\nremote = "+x.remote+"\n", 0o600)
	runWrite(t, x.path("secrets/restic.pw"), "ixo-e2e-restic\n", 0o600)
	runWrite(t, x.path("etc/hooks/pre.sh"), `#!/bin/sh
echo pre >>"$STATE_DIR/hooks.log"
[ -e "$STATE_DIR/pre-fail" ] && exit 1
[ -e "$STATE_DIR/pre-fault" ] && cp "$STATE_DIR/pre-fault" "$BASE_DIR/fault/serve"
exit 0
`, 0o700)
	runWrite(t, x.path("etc/hooks/post.sh"), "#!/bin/sh\necho \"post $HOOK_RESULT\" >>\"$STATE_DIR/hooks.log\"\n", 0o700)
	x.config(fast, sets)
	if err := os.Mkdir(x.remote, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range folders {
		engWriteTree(t, filepath.Join(x.src, f), map[string]int{"photos/a.jpg": 1 << 20, "photos/b.jpg": 300 << 10, "x": 0})
	}
	return x
}

// newThreeSets is a CLI with the sets crit, main and empty, whose source is empty on purpose.
func newThreeSets(t *testing.T) *cli {
	t.Helper()
	x := newCLI(t, threeSets, "crit", "main")
	if err := os.Mkdir(filepath.Join(x.src, "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	return x
}

const threeSets = `[repos.crit]
remote = "offsite/restic-crit"
[repos.main]
remote = "offsite/restic-main"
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
`

// config writes the config: the shared tables plus rest, where SRC stands for the source folder.
func (x *cli) config(speed, rest string) {
	x.t.Helper()
	runWrite(x.t, x.path("etc/config.toml"), strings.NewReplacer("BASE", x.base, "SRC", x.src).Replace(`[general]
base_dir = "BASE"
monitored_folders = ["SRC"]
[bandwidth]
speed_limits = "`+speed+`"
[schedule]
backup = "0 0 1 1 *" # the seed window then ends next Jan 1, whenever the test runs
verify = "0 0 2 1 *" # after that window: no verify inside the seed run
`+rest), 0o600)
}

func (x *cli) path(name string) string { return filepath.Join(x.base, name) }

func (x *cli) cmd(args ...string) *exec.Cmd {
	cmd := exec.Command(x.bin, append([]string{"-c", x.path("etc/config.toml")}, args...)...)
	cmd.Env = x.env
	return cmd
}

// expect runs a command and wants its exit code.
func (x *cli) expect(want int, args ...string) (output string) {
	x.t.Helper()
	return x.expectCmd(want, x.cmd(args...))
}

func (x *cli) expectCmd(want int, cmd *exec.Cmd) (output string) {
	x.t.Helper()
	out, err := cmd.CombinedOutput()
	x.t.Logf("%q -> %v\n%s", cmd.Args[1:], err, out)
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != want {
		x.t.Fatalf("%q: %v, want exit %d", cmd.Args[1:], err, want)
	}
	return string(out)
}

// midUpload runs cmd, calls at once ready holds and a pack is on its way to the
// remote, and returns the exit code.
func (x *cli) midUpload(cmd *exec.Cmd, ready func() bool, at func()) int {
	x.t.Helper()
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		x.t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	stop := func(why string) {
		_ = cmd.Process.Kill()
		<-done
		x.t.Fatalf("%q %s\n%s", cmd.Args, why, out.String())
	}
	deadline := time.After(time.Minute)
	for !ready() || len(x.cutPacks()) == 0 {
		select {
		case <-done:
			stop("ended before the upload")
		case <-deadline:
			stop("never got to the upload")
		case <-time.After(20 * time.Millisecond):
		}
	}
	at()
	<-done
	x.t.Logf("%q -> %v\n%s", cmd.Args, cmd.ProcessState, out.String())
	return cmd.ProcessState.ExitCode()
}

// packs lists the pack files on the remote.
func (x *cli) packs() []string {
	p, _ := filepath.Glob(filepath.Join(x.remote, "offsite", "*", "data", "*", "*"))
	return p
}

// cutPacks lists the packs whose content is not (yet) what their name says.
func (x *cli) cutPacks() []string {
	return slices.DeleteFunc(x.packs(), func(p string) bool {
		b, err := os.ReadFile(p)
		return err != nil || fmt.Sprintf("%x", sha256.Sum256(b)) == filepath.Base(p)
	})
}

// dropCutPacks deletes what a stopped upload left. Internxt keeps no partial upload; rclone's local
// backend leaves it under its final name, which the next read-back would report as corrupt.
func (x *cli) dropCutPacks() {
	x.t.Helper()
	for _, p := range x.cutPacks() {
		if err := os.Remove(p); err != nil {
			x.t.Fatal(err)
		}
	}
}

// ids lists the files of kind (snapshots, locks) in repo on the remote; their names are the IDs.
func (x *cli) ids(repo, kind string) []string {
	x.t.Helper()
	entries, err := os.ReadDir(filepath.Join(x.remote, "offsite", "restic-"+repo, kind))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		x.t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.Name())
	}
	return ids
}

// report returns the newest run report and how many there are.
func (x *cli) report() (state.Report, int) {
	x.t.Helper()
	files, _ := filepath.Glob(filepath.Join(state.ReportDir(x.base), "*.json")) // names sort by time
	if len(files) == 0 {
		x.t.Fatal("no run report")
	}
	var r state.Report
	readJSON(x.t, files[len(files)-1], &r)
	return r, len(files)
}

// wantSets checks the "<set> <status>" outcomes of the newest report, in order.
func (x *cli) wantSets(want ...string) {
	x.t.Helper()
	r, _ := x.report()
	var got []string
	for _, s := range r.Sets {
		got = append(got, s.Name+" "+s.Status)
	}
	if !slices.Equal(got, want) {
		x.t.Fatalf("reported sets %q, want %q", got, want)
	}
}

// wantHooks checks the hooks that ran since the last call.
func (x *cli) wantHooks(want string) {
	x.t.Helper()
	b, _ := os.ReadFile(x.path("state/hooks.log"))
	if string(b) != want {
		x.t.Fatalf("hooks ran: %q, want %q", b, want)
	}
	_ = os.Remove(x.path("state/hooks.log"))
}

// fault makes the wrapper answer rclone <name> with text; "" removes the fault.
func (x *cli) fault(name, text string) {
	x.t.Helper()
	if text != "" {
		runWrite(x.t, x.path("fault/"+name), text, 0o600)
	} else if err := os.Remove(x.path("fault/" + name)); err != nil {
		x.t.Fatal(err)
	}
}

func (x *cli) seedState(set, json string) {
	x.t.Helper()
	runWrite(x.t, x.path("state/seed/"+set+".json"), json, 0o600)
}

func (x *cli) load() *config.Config {
	x.t.Helper()
	c, err := config.Load(x.path("etc/config.toml"))
	if err != nil {
		x.t.Fatal(err)
	}
	return c
}

func (x *cli) engine(repo string) *engine.Engine {
	x.t.Helper()
	e, err := engine.New(x.load(), repo)
	if err != nil {
		x.t.Fatal(err)
	}
	return e
}

// backup backs up the folder and set name to repo as host, the way start does for an incremental.
func (x *cli) backup(repo, name, host string) string {
	x.t.Helper()
	sum, err := x.engine(repo).Backup(context.Background(), engine.BackupOpts{Host: host, Tags: []string{name}, Paths: []string{filepath.Join(x.src, name)}}, nil)
	if err != nil {
		x.t.Fatalf("backup %s as %s: %v", name, host, err)
	}
	return sum.SnapshotID
}

// newSeeded is a CLI with one set, crit, backed up once and its initial backup complete; more is added to its config.
func newSeeded(t *testing.T, more string) *cli {
	t.Helper()
	x := newCLI(t, critSet+more, "crit")
	x.expect(exitcode.OK, "init", "crit")
	x.seedState("crit", `{"k":1,"n":1}`)
	x.backup("crit", "crit", "nas")
	return x
}

const critSet = `[repos.crit]
remote = "offsite/restic-crit"
[[set]]
name = "crit"
repo = "crit"
paths = ["SRC/crit"]
[alerts]
type = "none"
`

func runWrite(t *testing.T, path, data string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), mode); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func readJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := json.Unmarshal([]byte(readFile(t, path)), v); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
}

func engTool(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("%s not on PATH: run make tools, then make integration", name)
	}
	return p
}

func engWriteTree(t *testing.T, root string, files map[string]int) {
	t.Helper()
	for name, size := range files {
		b := make([]byte, size)
		_, _ = rand.Read(b)
		runWrite(t, filepath.Join(root, name), string(b), 0o600)
	}
}

// engCompare checks every regular file under src exists byte-identical under dst.
func engCompare(t *testing.T, src, dst string) {
	t.Helper()
	n := 0
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		a, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		b, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil {
			return err
		}
		if !bytes.Equal(a, b) {
			return fmt.Errorf("%s differs after restore", rel)
		}
		n++
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("compare: %v (%d files)", err, n)
	}
}
