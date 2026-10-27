package state

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestWriteReport(t *testing.T) {
	base := t.TempDir()
	start := time.Date(2026, 10, 27, 4, 30, 0, 0, time.UTC)
	r := &Report{
		Action:   "run",
		Start:    start,
		End:      start.Add(time.Minute),
		ExitCode: 3,
		Sets:     []SetReport{{Name: "app", Status: "fail", Seed: &Seed{K: 2, N: 9}, DataAdded: 42, Files: 7, Seconds: 61.5, Error: "boom"}},
		Quota:    &Quota{Used: 1, Limit: 10},
		HTTP:     &HTTPCounts{Throttled: 2, Unavailable: 1},
	}
	path, err := WriteReport(base, r)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "logs", "runs", "20261027T043000.000000000Z-run.json"); path != want {
		t.Fatalf("path = %s, want %s", path, want)
	}
	var got Report
	if err := Read(path, &got); err != nil {
		t.Fatal(err)
	}
	if got.ExitCode != 3 || got.Sets[0].Seed.N != 9 || got.Quota.Limit != 10 || got.HTTP.Throttled != 2 || got.Verify != nil {
		t.Fatalf("round trip = %+v", got)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, ReportDir(base): 0o700} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", p, fi.Mode(), err, want)
		}
	}
}

func TestWriteReportRejectsAction(t *testing.T) {
	for _, action := range []string{"", "../run", "Run", "run.json", "a/b", "run 1"} {
		if _, err := WriteReport(t.TempDir(), &Report{Action: action}); err == nil {
			t.Errorf("action %q: want error", action)
		}
	}
}

func TestRotate(t *testing.T) {
	tests := []struct {
		name  string
		files []string
		keep  int
		want  []string
	}{
		{"under the limit", []string{"a.json", "b.json"}, 3, []string{"a.json", "b.json"}},
		{"oldest removed", []string{"c.json", "a.json", "b.json", "d.json"}, 2, []string{"c.json", "d.json"}},
		{"other files untouched", []string{"a.json", "b.json", "notes.txt"}, 1, []string{"b.json", "notes.txt"}},
		{"keep zero", []string{"a.json"}, 0, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range tt.files {
				if err := os.WriteFile(filepath.Join(dir, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if err := rotate(dir, tt.keep); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range entries {
				got = append(got, e.Name())
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("left %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWriteReportKeepsLatest(t *testing.T) {
	base := t.TempDir()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var first, last string
	for i := range reportsKept + 1 {
		p, err := WriteReport(base, &Report{Action: "tick", Start: start.Add(time.Duration(i) * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = p
		}
		last = p
	}
	entries, err := os.ReadDir(ReportDir(base))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != reportsKept {
		t.Fatalf("%d reports kept, want %d", len(entries), reportsKept)
	}
	if _, err := os.Stat(first); !os.IsNotExist(err) {
		t.Errorf("oldest report survived: %v", err)
	}
	if _, err := os.Stat(last); err != nil {
		t.Errorf("newest report removed: %v", err)
	}
	if reportsKept != 200 {
		t.Errorf("reportsKept = %d, want 200", reportsKept)
	}
}
