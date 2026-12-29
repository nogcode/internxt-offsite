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

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// TestExampleConfigInUse does with the shipped example what a user does: fills it in for their
// folders, backs up, gets the alert it promises when the source looks wrong, and restores.
func TestExampleConfigInUse(t *testing.T) {
	t.Parallel()
	x := newCLI(t, critSet)
	photos := filepath.Join(x.src, "photos")
	files := map[string]int{"2026/trip/a.jpg": 300 << 10}
	for i := 1; i < 1000; i++ { // the example's min_files
		files[fmt.Sprintf("2025/%03d.jpg", i)] = 1
	}
	engWriteTree(t, photos, files)
	engWriteTree(t, filepath.Join(x.src, "other"), map[string]int{"film.mkv": 1}) // in no set: nobody's business
	runWrite(t, x.path("etc/config.toml"), strings.NewReplacer(
		"/srv/internxt-offsite", x.base, "/srv", x.src,
		`snapshot = "btrfs"`, "", // the test's disk may be another file system
		`"30 4 * * *"`, `"0 0 1 1 *"`, // or the upload window would depend on the hour of the test
	).Replace(readFile(t, "../../examples/config.example.toml")), 0o600)
	hc := httptest.NewTLSServer(http.NotFoundHandler()) // an alert service that fails does not fail the backup
	defer hc.Close()
	runWrite(t, x.path("secrets/hc.url"), "daily "+hc.URL+"/daily\n", 0o600)

	x.expect(exitcode.OK, "init", "crit")
	x.expect(exitcode.OK, "init", "main")
	x.expect(exitcode.OK, "start")
	x.wantSets("photos ok")
	x.expect(exitcode.OK, "restore-test")

	// a fifth of the photos gone: backed up, but not in silence
	for i := 1; i <= 200; i++ {
		if err := os.Remove(filepath.Join(photos, fmt.Sprintf("2025/%03d.jpg", i))); err != nil {
			t.Fatal(err)
		}
	}
	x.expect(exitcode.Partial, "start")
	x.wantSets("photos ok", "photos fail")

	e := x.engine("main")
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
