// Package examples_test checks that the example config and app hooks work as shipped.
package examples_test

import (
	"bytes"
	"compress/gzip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/NGarate/internxt-offsite/internal/config"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestExampleConfigLoads(t *testing.T) {
	c, err := config.Load("config.example.toml")
	must(t, err)
	for _, s := range c.Sets {
		for _, ref := range []string{s.ExcludeFile, s.PreHook, s.PostHook} {
			// The config names etc/..., the repo ships the same file under examples/.
			_, err := os.Stat(strings.TrimPrefix(ref, "etc/"))
			must(t, err)
		}
	}
}

// fakeDocker answers inspect with $RUNNING and logs every other call to $LOG.
const fakeDocker = `#!/bin/sh
case $1 in
inspect) echo "$RUNNING" ;;
*) echo "$*" >>"$LOG" ;;
esac
`

func gzipped(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write([]byte("-- app dump\n"))
	must(t, err)
	must(t, w.Close())
	return buf.Bytes()
}

func TestappHooks(t *testing.T) {
	cases := []struct {
		name       string
		hook       string
		dump       string // fresh, stale, corrupt, or empty for none (pre only)
		stop       string // STOP_app
		running    string // what docker inspect reports
		markerIn   bool
		wantOK     bool
		wantDocker string // logged docker calls
		wantMarker bool
	}{
		{"fresh dump, no stop", "app-pre.sh", "fresh", "0", "true", false, true, "", false},
		{"stale dump", "app-pre.sh", "stale", "1", "true", false, false, "", false},
		{"no dump", "app-pre.sh", "", "1", "true", false, false, "", false},
		{"corrupt dump", "app-pre.sh", "corrupt", "1", "true", false, false, "", false},
		{"stops running app", "app-pre.sh", "fresh", "1", "true", false, true, "stop app_server\n", true},
		{"leaves stopped app alone", "app-pre.sh", "fresh", "1", "false", false, true, "", false},
		{"post restarts after stop", "app-post.sh", "", "", "", true, true, "start app_server\n", false},
		{"post without marker", "app-post.sh", "", "", "", false, true, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			bin := filepath.Join(dir, "bin")
			upload := filepath.Join(dir, "upload")
			state := filepath.Join(dir, "state")
			logFile := filepath.Join(dir, "docker.log")
			marker := filepath.Join(state, "app-stopped-by-hook")
			for _, d := range []string{bin, filepath.Join(upload, "backups"), state} {
				must(t, os.MkdirAll(d, 0o755))
			}
			must(t, os.WriteFile(filepath.Join(bin, "docker"), []byte(fakeDocker), 0o755))
			must(t, os.WriteFile(logFile, nil, 0o600))
			if tc.markerIn {
				must(t, os.WriteFile(marker, nil, 0o600))
			}
			if tc.dump != "" {
				p := filepath.Join(upload, "backups", "app-db-backup-20261026-0200.sql.gz")
				data := gzipped(t)
				if tc.dump == "corrupt" {
					data = []byte("not gzip")
				}
				must(t, os.WriteFile(p, data, 0o600))
				if tc.dump == "stale" {
					old := time.Now().Add(-27 * time.Hour)
					must(t, os.Chtimes(p, old, old))
				}
			}

			cmd := exec.Command("sh", filepath.Join("hooks", tc.hook))
			cmd.Env = []string{
				"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
				"LOG=" + logFile,
				"RUNNING=" + tc.running,
				"SET_PATHS=" + upload + ":/other", // what sets.Runner passes; the upload location is the first path
				"STOP_app=" + tc.stop,
				"STATE_DIR=" + state,
			}
			out, err := cmd.CombinedOutput()
			if (err == nil) != tc.wantOK {
				t.Fatalf("exit error %v, want ok=%v; output: %s", err, tc.wantOK, out)
			}
			logged, err := os.ReadFile(logFile)
			must(t, err)
			if string(logged) != tc.wantDocker {
				t.Errorf("docker calls %q, want %q", logged, tc.wantDocker)
			}
			_, err = os.Stat(marker)
			if (err == nil) != tc.wantMarker {
				t.Errorf("marker present=%v, want %v", err == nil, tc.wantMarker)
			}
		})
	}
}
