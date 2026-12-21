//go:build integration

package integration

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/engine"
	"github.com/nogcode/internxt-offsite/internal/state"
)

// TestExampleConfigInUse does with the shipped example what a user does: fills it in for their
// folders, backs up, gets the alert it promises when the source looks wrong, and restores.
func TestExampleConfigInUse(t *testing.T) {
	t.Parallel()
	x, base, _, _ := runSetup(t)
	srv := t.TempDir()
	photos := filepath.Join(srv, "photos")
	files := map[string]int{"2026/trip/a.jpg": 300 << 10}
	for i := len(files); i < 1000; i++ { // the example's min_files
		files[fmt.Sprintf("2025/%03d.jpg", i)] = 1
	}
	engWriteTree(t, photos, files)
	runWrite(t, filepath.Join(srv, "media", "film.mkv"), "x", 0o600)

	example, err := os.ReadFile("../../examples/config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	runWrite(t, x.cfg, strings.NewReplacer(
		"/srv/internxt-offsite", base, "/srv", srv, "<re-obtainable-media>", "media",
		`snapshot = "btrfs"`, "", // the test's disk may be another file system
		`"30 4 * * *"`, `"0 0 1 1 *"`, // or the upload window would depend on the hour of the test
	).Replace(string(example)), 0o600)
	hc := httptest.NewTLSServer(http.NotFoundHandler()) // an alert service that fails does not fail the backup
	defer hc.Close()
	runWrite(t, filepath.Join(base, "secrets", "hc.url"), "daily "+hc.URL+"/daily\n", 0o600)

	for _, args := range [][]string{{"init", "crit"}, {"init", "main"}, {"start"}, {"restore-test"}} {
		if code, out := x.run(args...); code != 0 {
			t.Fatalf("%v: exit %d\n%s", args, code, out)
		}
	}

	// a folder in no set, and a fifth of the photos gone: backed up, but not in silence
	runWrite(t, filepath.Join(srv, "new-share", "a"), "x", 0o600)
	for i := range 200 {
		if err := os.Remove(filepath.Join(photos, fmt.Sprintf("2025/%03d.jpg", i+1))); err != nil {
			t.Fatal(err)
		}
	}
	if code, out := x.run("start"); code != 3 {
		t.Errorf("start with a wrong source: exit %d, want 3\n%s", code, out)
	}
	reports, _ := filepath.Glob(filepath.Join(state.ReportDir(base), "*-run.json"))
	var r state.Report
	if len(reports) != 2 || state.Read(reports[1], &r) != nil {
		t.Fatalf("reports %q, want two that can be read", reports)
	}
	if len(r.Sets) != 2 || r.Sets[0].Status != "ok" || r.Sets[0].Files != 800 || r.Sets[1].Status != "fail" {
		t.Errorf("sets = %+v; want photos backed up, and its size reported", r.Sets)
	}
	if !strings.Contains(r.Error, filepath.Join(srv, "new-share")) || strings.Contains(r.Error, filepath.Join(srv, "media")) {
		t.Errorf("error %q; want the folder in no set, and not the one the example leaves out", r.Error)
	}

	c, err := config.Load(x.cfg)
	if err != nil {
		t.Fatal(err)
	}
	e, err := engine.New(c, "main")
	if err != nil {
		t.Fatal(err)
	}
	snaps, err := e.Snapshots(context.Background(), "--tag", "photos")
	if err != nil || len(snaps) != 2 {
		t.Fatalf("snapshots = %+v, %v; want one per backup", snaps, err)
	}
	target := t.TempDir()
	if err := e.Restore(context.Background(), snaps[1].ID, target); err != nil {
		t.Fatal(err)
	}
	engCompare(t, photos, filepath.Join(target, photos))
}
