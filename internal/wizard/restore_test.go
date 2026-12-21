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

// restored is one call to fakeRepo.Restore.
type restored struct{ snapshot, target, path string }

type fakeRepo struct {
	set      string
	snaps    []engine.Snapshot
	tree     map[string][]engine.Node // by snapshot + folder
	lsErr    error
	restored []restored
	nothing  bool // Restore matches nothing and still succeeds, as restic does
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
	f.restored = append(f.restored, restored{snapshot, target, strings.Join(include, ",")})
	if f.nothing {
		return nil
	}
	return os.MkdirAll(filepath.Join(target, include[0]), 0o700)
}

// newRepo holds two versions of the set data; restic lists the oldest first.
func newRepo() *fakeRepo {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 3, 30, 0, 0, time.UTC) }
	return &fakeRepo{
		set: "data",
		snaps: []engine.Snapshot{
			{ID: "older11111", Time: day(3), Paths: []string{"/src"}, Tags: []string{"data"}},
			{ID: "newer22222", Time: day(4), Paths: []string{"/src"}, Tags: []string{"data", "seed-partial"}},
		},
		tree: map[string][]engine.Node{
			"older11111/src": {
				{Name: "docs", Type: "dir", Path: "/src/docs"},
				{Name: "evil\x1b[2J.txt", Type: "file", Path: "/src/evil\x1b[2J.txt"},
			},
			"older11111/src/docs": {{Name: "a.txt", Type: "file", Path: "/src/docs/a.txt"}},
			"newer22222/src":      {{Name: "link", Type: "symlink", Path: "/src/link"}},
		},
	}
}

// Rows: the sets empty and data; the versions, newest first; a folder's first row is the folder itself.
const (
	inData  = down + enter
	newest  = enter
	oldest  = down + enter
	whole   = enter
	first   = down + enter
	yes, no = down + enter, enter
)

func TestRestoreWritesWhatWasChosenBelowItsOwnFolder(t *testing.T) {
	for _, tt := range []struct {
		name, in string
		want     []restored // without the target
	}{
		{"a file of the older version", inData + oldest + first + first + yes, []restored{{"older11111", "", "/src/docs/a.txt"}}},
		{"no restores nothing", inData + oldest + first + first + no, nil},
		{"input ends before the answer", inData + oldest + first + first, nil},
		{"a set without snapshots goes back to the sets", enter + inData + newest + whole + yes, []restored{{"newer22222", "", "/src"}}},
		{
			"two versions of the same folder never mix", inData + newest + whole + yes + back + oldest + whole + yes,
			[]restored{{"newer22222", "", "/src"}, {"older11111", "", "/src"}},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir, repo := t.TempDir(), newRepo()
			src := Source{Sets: []string{"empty", "data"}, Repos: map[string]Repo{"empty": &fakeRepo{set: "empty"}, "data": repo}, Dir: dir}
			var out strings.Builder
			if err := Restore(context.Background(), strings.NewReader(tt.in), &out, src); err != nil {
				t.Fatalf("Restore() = %v\n%s", err, out.String())
			}
			targets := map[string]bool{}
			for i, r := range repo.restored {
				if filepath.Dir(r.target) != dir || targets[r.target] {
					t.Errorf("restored into %s, want a folder of its own in %s", r.target, dir)
				}
				targets[r.target] = true
				repo.restored[i].target = ""
			}
			if !slices.Equal(repo.restored, tt.want) {
				t.Errorf("restored %q, want %q", repo.restored, tt.want)
			}
			if strings.Contains(out.String(), "\x1b") {
				t.Errorf("a file name's escape sequence reached the screen:\n%q", out.String())
			}
		})
	}
}

func TestRestoreFails(t *testing.T) {
	boom := errors.New("boom")
	for name, repo := range map[string]*fakeRepo{
		"when nothing was written":     {nothing: true},
		"when a folder cannot be read": {lsErr: boom},
	} {
		full := newRepo()
		full.nothing, full.lsErr = repo.nothing, repo.lsErr
		src := Source{Sets: []string{"data"}, Repos: map[string]Repo{"data": full}, Dir: t.TempDir()}
		err := Restore(context.Background(), strings.NewReader(enter+newest+whole+yes), &strings.Builder{}, src)
		if err == nil || !errors.Is(err, repo.lsErr) && repo.lsErr != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
