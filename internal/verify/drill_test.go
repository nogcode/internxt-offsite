package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeFile(t *testing.T, path, data string, mtime time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestCompareFile(t *testing.T) {
	mt := time.Date(2026, 10, 1, 12, 0, 0, 123456789, time.UTC)
	tests := []struct {
		name               string
		src, restored      string // "" = missing
		srcTime            time.Time
		wantSame, wantComp bool
	}{
		{"equal", "hello", "hello", mt, true, true},
		{"same size and mtime, other bytes", "hello", "hellO", mt, false, true},
		{"source grew since", "hello!", "hello", mt, false, false},
		{"source touched since", "hello", "hello", mt.Add(time.Nanosecond), false, false},
		{"not in snapshot", "hello", "", mt, false, false},
		{"source deleted", "", "hello", mt, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			src, restored := filepath.Join(dir, "src"), filepath.Join(dir, "restored")
			if tt.src != "" {
				writeFile(t, src, tt.src, tt.srcTime)
			}
			if tt.restored != "" {
				writeFile(t, restored, tt.restored, mt)
			}
			same, compared, err := compareFile(src, restored)
			if err != nil || same != tt.wantSame || compared != tt.wantComp {
				t.Errorf("compareFile = %v, %v, %v; want %v, %v", same, compared, err, tt.wantSame, tt.wantComp)
			}
		})
	}
}

func TestSampleFiles(t *testing.T) {
	root := t.TempDir()
	for i := range 30 {
		writeFile(t, filepath.Join(root, "d", strings.Repeat("x", i+1)), strings.Repeat("y", 10), day0)
	}
	writeFile(t, filepath.Join(root, "big"), strings.Repeat("y", 1000), day0)
	writeFile(t, filepath.Join(root, ".offsite-snap", "s", "f"), "y", day0)
	if err := os.Symlink("big", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	roots := [][2]string{{root, "/snap/0"}}
	tests := []struct {
		name      string
		n         int
		maxBytes  int64
		wantCount int
	}{
		{"n caps", 20, 1 << 20, 20},
		{"bytes cap", 20, 55, 5},
		{"all small files", 100, 300, 30}, // big exceeds the cap; snapshot dir and symlink never drawn
		{"cap below every file", 5, 9, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := sampleFiles(context.Background(), roots, tt.n, tt.maxBytes)
			if err != nil || len(got) != tt.wantCount {
				t.Fatalf("sampled %d files (%v), want %d", len(got), err, tt.wantCount)
			}
			seen := map[string]bool{}
			var total int64
			for _, s := range got {
				rel := strings.TrimPrefix(s.src, root)
				if seen[s.src] || s.restic != "/snap/0"+rel || strings.Contains(rel, ".offsite-snap") || strings.HasSuffix(rel, "link") {
					t.Errorf("bad sample %+v", s)
				}
				seen[s.src] = true
				total += s.size
			}
			if total > tt.maxBytes {
				t.Errorf("sampled %d bytes, cap %d", total, tt.maxBytes)
			}
		})
	}
}

func TestEscapePattern(t *testing.T) {
	for in, want := range map[string]string{
		"/a/b.jpg":        "/a/b.jpg",
		"/a/[x]*?.jpg":    `/a/\[x]\*\?.jpg`,
		`/a/back\slash`:   `/a/back\\slash`,
		"/a/sp ace/ñ.md":  "/a/sp ace/ñ.md",
		"/a/caf\xe9[.txt": "/a/caf\xe9\\[.txt", // Latin-1, not UTF-8: the bytes pass through
	} {
		if got := escapePattern(in); got != want {
			t.Errorf("escapePattern(%q) = %q, want %q", in, got, want)
		}
	}
}
