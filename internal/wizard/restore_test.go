package wizard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/engine"
)

type fakeRepo struct {
	set      string
	snaps    []engine.Snapshot
	tree     map[string][]engine.Node
	lsErr    error
	restored []string // snapshot, target, path
	nothing  bool     // Restore matches nothing and still succeeds, as restic does
}

func (f *fakeRepo) Snapshots(_ context.Context, args ...string) ([]engine.Snapshot, error) {
	if !slices.Equal(args, []string{"--tag", f.set}) {
		return nil, errors.New("snapshots: want only the set's tag, got " + strings.Join(args, " "))
	}
	return f.snaps, nil
}

func (f *fakeRepo) Ls(_ context.Context, snapshot, dir string) ([]engine.Node, error) {
	return f.tree[snapshot+dir], f.lsErr
}

func (f *fakeRepo) Restore(_ context.Context, snapshot, target string, include ...string) error {
	f.restored = append(f.restored, snapshot, target, strings.Join(include, ","))
	if f.nothing {
		return nil
	}
	return os.MkdirAll(filepath.Join(target, include[0]), 0o700)
}

func TestRestore(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 3, 30, 0, 0, time.UTC) }
	mt := day(1)
	newRepo := func() *fakeRepo {
		return &fakeRepo{
			set: "data",
			// oldest first, as restic lists them: the menu must show the newest first
			snaps: []engine.Snapshot{
				{ID: "aaaaaaaa11", Time: day(3), Paths: []string{"/src"}, Tags: []string{"data"}},
				{ID: "bbbbbbbb22", Time: day(4), Paths: []string{"/src"}, Tags: []string{"data", "seed-partial"}},
			},
			tree: map[string][]engine.Node{
				"aaaaaaaa11/src": {
					{Name: "docs", Type: "dir", Path: "/src/docs"},
					{Name: "evil\x1b[2J.txt", Type: "file", Path: "/src/evil\x1b[2J.txt", Size: 1536, MTime: mt},
				},
				"aaaaaaaa11/src/docs": {{Name: "a.txt", Type: "file", Path: "/src/docs/a.txt", Size: 3, MTime: mt}},
				"bbbbbbbb22/src":      {{Name: "link", Type: "symlink", Path: "/src/link"}},
			},
		}
	}
	dir := t.TempDir()
	older := dir + "/data-20261203T033000Z-aaaaaaaa"
	tests := []struct {
		name, in string
		want     []string // restored
		screen   []string
	}{
		{
			"file of the older version, declined once",
			keys(down, enter, // set data
				down, enter, // older version
				down, enter, // docs/
				down, enter, enter, // a.txt: no
				enter, down, enter), // a.txt: yes
			[]string{"aaaaaaaa11", older, "/src/docs/a.txt"},
			[]string{
				"Set data: which of its 2 versions?\n› " + day(4).Local().Format(stamp) + "  bbbbbbbb  incomplete: the initial backup was not finished\n  " + day(3).Local().Format(stamp) + "  aaaaaaaa\n",
				"  evil?[2J.txt  1.5 KiB  " + mt.Local().Format(stamp) + "\n",
				"  a.txt  3 B  ",
				"Not restored.\n",
				"into     " + older + "/src/docs/a.txt\n",
				"Restored: " + older + "/src/docs/a.txt\n",
			},
		},
		{
			"whole folder of the newest version",
			keys(down, enter, enter, enter, down, enter, back, back, back),
			[]string{"bbbbbbbb22", dir + "/data-20261204T033000Z-bbbbbbbb", "/src"},
			[]string{"  link  (symlink)\n"},
		},
		{"input ends in a menu", keys(down, enter, enter), nil, nil},
		{"a set without snapshots", keys(enter, back), nil, []string{"Set empty has no snapshots.\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := newRepo()
			src := Source{Sets: []string{"empty", "data"}, Repos: map[string]Repo{"empty": &fakeRepo{set: "empty"}, "data": repo}, Dir: dir}
			var out strings.Builder
			if err := Restore(context.Background(), strings.NewReader(tt.in), &out, src); err != nil {
				t.Fatalf("Restore() = %v\n%s", err, out.String())
			}
			if !slices.Equal(repo.restored, tt.want) {
				t.Errorf("restored %q, want %q", repo.restored, tt.want)
			}
			for _, s := range tt.screen {
				if !strings.Contains(out.String(), s) {
					t.Errorf("screen lacks %q:\n%s", s, out.String())
				}
			}
			if strings.Contains(out.String(), "\x1b") {
				t.Errorf("a file name's escape sequence reached the screen:\n%q", out.String())
			}
		})
	}

	t.Run("a restore that wrote nothing is an error", func(t *testing.T) {
		repo := newRepo()
		repo.nothing = true
		var out strings.Builder
		err := Restore(context.Background(), strings.NewReader(keys(enter, down, enter, down, down, enter, down, enter)), &out, Source{Sets: []string{"data"}, Repos: map[string]Repo{"data": repo}, Dir: t.TempDir()})
		if err == nil || !strings.Contains(err.Error(), "nothing was restored at ") || strings.Contains(out.String(), "Restored:") {
			t.Errorf("Restore() = %v\n%s", err, out.String())
		}
	})

	t.Run("a failed read ends it", func(t *testing.T) {
		repo := newRepo()
		repo.lsErr = errors.New("boom")
		err := Restore(context.Background(), strings.NewReader(keys(enter, enter)), &strings.Builder{}, Source{Sets: []string{"data"}, Repos: map[string]Repo{"data": repo}})
		if !errors.Is(err, repo.lsErr) {
			t.Errorf("Restore() = %v, want boom", err)
		}
	})
}

func TestSize(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 5 << 20: "5.0 MiB", 3 << 40: "3.0 TiB", 2 << 50: "2048.0 TiB"} {
		if got := size(n); got != want {
			t.Errorf("size(%d) = %q, want %q", n, got, want)
		}
	}
}
