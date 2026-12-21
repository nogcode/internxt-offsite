//go:build integration

package integration

import (
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func newRepos(t *testing.T) *cli {
	t.Helper()
	x := newThreeSets(t)
	x.expect(exitcode.OK, "init", "crit")
	x.expect(exitcode.OK, "init", "main")
	return x
}

func TestBackupRestoresByteExact(t *testing.T) {
	t.Parallel()
	x := newRepos(t)
	x.expect(exitcode.OK, "start", "crit", "main")
	x.wantHooks("pre\npost ok\n")
	x.wantSets("crit ok", "main ok")
	rep, _ := x.report()
	if s := rep.Sets[1]; s.Files != 3 || s.DataAdded < 1<<20 || rep.Verify == nil || rep.Verify.ReadBack != len(x.packs()) || rep.Verify.Unverified != 0 {
		t.Errorf("report = %+v, verify %+v, want 3 files in main and every pack read back", rep, rep.Verify)
	}
	for _, set := range []string{"crit", "main"} {
		e := x.engine(set)
		snaps, err := e.Snapshots(t.Context(), "--tag", set, "--host", "nas")
		if err != nil || len(snaps) != 1 {
			t.Fatalf("%s snapshots = %+v, %v", set, snaps, err)
		}
		target := filepath.Join(t.TempDir(), "restore")
		if err := e.Restore(t.Context(), snaps[0].ID, target); err != nil {
			t.Fatalf("restore %s: %v", set, err)
		}
		engCompare(t, filepath.Join(x.src, set), filepath.Join(target, x.src, set))
	}

	// the restore browser, scripted: set main, its newest version, photos/, a.jpg, yes
	browse := x.cmd("restore")
	browse.Stdin = strings.NewReader("j\n" + "\n" + "j\n" + "j\n" + "j\n")
	x.expectCmd(exitcode.OK, browse)
	got, _ := filepath.Glob(x.path("restore/main-*" + x.src + "/main/photos/*"))
	if len(got) != 1 || filepath.Base(got[0]) != "a.jpg" {
		t.Fatalf("restore wrote %q, want only photos/a.jpg", got)
	}
	engCompare(t, filepath.Dir(got[0]), filepath.Join(x.src, "main", "photos"))

	// the terminal of a run | tee died: the first line the run prints hits a dead pipe, and it goes on
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	piped := x.cmd("start", "crit", "main")
	piped.Stdout, piped.Stderr = w, w
	_ = r.Close()
	err = piped.Run()
	_ = w.Close()
	if err != nil {
		t.Fatalf("run with a dead output pipe: %v, want exit 0", err)
	}
	x.wantSets("crit ok", "main ok")
	x.wantHooks("pre\npost ok\n")
}

// A failing set does not stop the others; a lost connection or login does.
func TestRunGoesOnAfterAFailedSetButNotWithoutConnection(t *testing.T) {
	t.Parallel()
	x := newRepos(t)
	// crit is under its expected size: backed up all the same, and failed afterwards so the alert fires
	x.config(fast, strings.Replace(threeSets, `name = "crit"`, "name = \"crit\"\nexpected_size = { min_files = 100000 }", 1))
	runWrite(t, x.path("state/pre-fail"), "", 0o600)
	x.expect(exitcode.Partial, "start")
	x.wantSets("crit ok", "crit fail", "main fail", "empty fail")
	x.wantHooks("pre\npost fail\n")
	if c, m := len(x.ids("crit", "snapshots")), len(x.ids("main", "snapshots")); c != 1 || m != 0 {
		t.Fatalf("%d snapshots of crit and %d in main, want 1 and 0", c, m)
	}
	x.config(fast, threeSets)
	if err := os.Remove(x.path("state/pre-fail")); err != nil {
		t.Fatal(err)
	}

	x.fault("lsjson", faultAuth)
	x.expect(exitcode.Auth, "start")
	x.wantHooks("") // no set was even prepared
	x.fault("lsjson", "")

	runWrite(t, x.path("state/pre-fault"), faultTransport, 0o600) // main's hook takes the remote down
	x.expect(exitcode.Transport, "start")
	x.wantSets("crit ok", "main fail", "empty skip")
	x.wantHooks("pre\npost fail\n")
}

func TestStoppedUploadCleansUp(t *testing.T) {
	t.Parallel()
	x := newRepos(t)
	x.config(slow, threeSets)
	engWriteTree(t, filepath.Join(x.src, "main"), map[string]int{"big.bin": 2 << 20})
	runs := 0
	for _, tt := range []struct {
		name, wrapper string
		sig           syscall.Signal // 0: rclone is killed instead
		code          int
		hooks         string
		snapshots     int
	}{
		{"SIGTERM", "env", syscall.SIGTERM, exitcode.Fail, "pre\npost fail\n", 0},
		{"closed terminal", "env", syscall.SIGHUP, exitcode.Fail, "pre\npost fail\n", 0},
		{"rclone dies", "env", 0, exitcode.Transport, "pre\npost fail\n", 0},
		{"closed terminal under nohup", "nohup", syscall.SIGHUP, exitcode.OK, "pre\npost ok\n", 1},
	} {
		if tt.sig == syscall.SIGHUP && signal.Ignored(tt.sig) {
			t.Log("SIGHUP is ignored in this test process (nohup): the default case cannot be shown")
			continue
		}
		runs++
		cmd := x.cmd("start", "main")
		run := exec.Command(tt.wrapper, cmd.Args...)
		run.Env = cmd.Env
		code := x.midUpload(run, func() bool { return true }, func() {
			if tt.sig != 0 {
				_ = run.Process.Signal(tt.sig)
			} else if err := exec.Command("pkill", "-KILL", "-f", x.path("bin/rclone.real")+" serve restic").Run(); err != nil {
				t.Errorf("pkill: %v", err)
			}
		})
		if code != tt.code {
			t.Fatalf("%s: exit %d, want %d", tt.name, code, tt.code)
		}
		x.wantHooks(tt.hooks)
		if r, _ := x.report(); r.ExitCode != tt.code {
			t.Errorf("%s: reported exit %d, want %d", tt.name, r.ExitCode, tt.code)
		}
		if n := len(x.ids("main", "snapshots")); n != tt.snapshots {
			t.Errorf("%s: %d snapshots, want %d", tt.name, n, tt.snapshots)
		}
		if l := x.ids("main", "locks"); tt.sig != 0 && len(l) != 0 {
			t.Errorf("%s: left the restic locks %q", tt.name, l)
		}
		x.dropCutPacks()
	}
	if _, n := x.report(); n != runs {
		t.Errorf("%d run reports, want one for each of %d runs", n, runs)
	}
}

// A due run pings start and outcome with one run ID, plus the deletion check and the initial backup,
// and no ping carries a set name or a path.
func TestDueRunNotifies(t *testing.T) {
	t.Parallel()
	x := newRepos(t)
	var mu sync.Mutex
	var pings, rids []string // "<path> <body>" and the run ID of each
	hc := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		pings, rids = append(pings, r.URL.Path+" "+string(b)), append(rids, r.URL.Query().Get("rid"))
		for _, secret := range []string{"crit", "main", "empty", x.base, x.src} {
			if strings.Contains(r.URL.String()+string(b), secret) {
				t.Errorf("ping %s %q carries %q", r.URL, b, secret)
			}
		}
	}))
	defer hc.Close()
	ca := filepath.Join(t.TempDir(), "hc.pem")
	runWrite(t, ca, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hc.Certificate().Raw})), 0o600)
	x.env = append(x.env, "SSL_CERT_FILE="+ca) // the subprocess trusts only the test server
	var urls strings.Builder
	for _, check := range []string{"daily", "tripwire", "seed", "verify", "monthly"} {
		urls.WriteString(check + " " + hc.URL + "/" + check + "\n")
	}
	runWrite(t, x.path("secrets/hc.url"), urls.String(), 0o600)
	x.config(fast, strings.Replace(threeSets, `type = "none"`, "type = \"healthchecks\"\nurl_file = \"secrets/hc.url\"", 1))
	x.onlyRunDue()

	x.expect(exitcode.Partial, "run-due")                                                // the empty set fails
	want := []string{"/daily/start ", "/tripwire 0", "/seed 0", "/seed 0", "/daily/3 3"} // a seed ping per batch
	if !slices.Equal(pings, want) {
		t.Fatalf("pings %q, want %q", pings, want)
	}
	if rids[0] == "" || rids[0] != rids[4] {
		t.Errorf("daily run IDs %q and %q, want one", rids[0], rids[4])
	}

	pings = nil
	x.expect(exitcode.OK, "start", "crit")
	if slices.Contains(pings, "/seed 0") {
		t.Errorf("pings %q: an incremental hides that another set has not finished its initial backup", pings)
	}
}
