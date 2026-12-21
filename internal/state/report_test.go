package state

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestWriteReportRefusesActionsUnfitForAFileName(t *testing.T) {
	for _, action := range []string{"", "../run", "Run", "run.json", "a/b", "run 1"} {
		if _, err := WriteReport(t.TempDir(), &Report{Action: action}); err == nil {
			t.Errorf("action %q: want error", action)
		}
	}
}

func TestRotateDeletesOnlyTheOldestReports(t *testing.T) {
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

func TestWriteReportReplacesTheOldest(t *testing.T) {
	base := t.TempDir()
	dir := ReportDir(base)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i := range reportsKept {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("2025%06d-run.json", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path, err := WriteReport(base, &Report{Action: "tick", Start: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ExitCode: 3})
	if err != nil {
		t.Fatal(err)
	}
	var got Report
	if err := Read(path, &got); err != nil || got.Action != "tick" || got.ExitCode != 3 {
		t.Errorf("new report = %+v, %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != reportsKept || entries[0].Name() != "2025000001-run.json" {
		t.Errorf("%d reports left, %v; want the oldest one gone", len(entries), err)
	}
}
