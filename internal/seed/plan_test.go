package seed

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tree creates files under a temp root: each spec maps "rel/path" to size
// bytes, written with an mtime of age days ago.
type file struct {
	path string
	size int
	age  int
}

func tree(t *testing.T, files ...file) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, f.path)
		if strings.HasSuffix(f.path, "/") {
			must(t, os.MkdirAll(p, 0o700))
			continue
		}
		must(t, os.MkdirAll(filepath.Dir(p), 0o700))
		must(t, os.WriteFile(p, make([]byte, f.size), 0o600))
		mt := time.Now().Add(-time.Duration(f.age) * 24 * time.Hour)
		must(t, os.Chtimes(p, mt, mt))
	}
	return root
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// shape renders tranches as "bytes:dir,dir" with dirs relative to root.
func shape(root string, p *Plan) []string {
	var out []string
	for _, tr := range p.Tranches {
		var ds []string
		for _, d := range tr.Dirs {
			r, _ := filepath.Rel(root, d)
			ds = append(ds, r)
		}
		out = append(out, strings.Join(append([]string{strconv.FormatInt(tr.Bytes, 10)}, ds...), ":"))
	}
	return out
}

func TestBuild(t *testing.T) {
	tests := []struct {
		name   string
		files  []file
		target int64
		added  int64
		want   []string
	}{
		{
			"newest first, packed to target",
			[]file{{"a/f", 10, 30}, {"b/f", 10, 1}, {"c/f", 10, 10}},
			20, 0,
			[]string{"20:b:c", "10:a"},
		},
		{
			"ties by path",
			[]file{{"b/f", 10, 5}, {"a/f", 10, 5}},
			10, 0,
			[]string{"10:a", "10:b"},
		},
		{
			"newest file deep inside counts",
			[]file{{"a/x/y/f", 1, 1}, {"a/g", 1, 50}, {"b/f", 1, 3}},
			2, 0,
			[]string{"2:a", "1:b"},
		},
		{
			"descends only into a dir over target",
			[]file{{"big/x/f", 15, 1}, {"big/y/f", 15, 3}, {"big/loose", 2, 1}, {"small/f", 5, 2}},
			20, 0,
			[]string{"17:big/x", "20:small:big/y"},
		},
		{
			"deep tree descends level by level",
			[]file{{"u/aa/00/f", 8, 1}, {"u/aa/01/f", 8, 2}, {"u/bb/00/f", 8, 3}, {"u/bb/01/f", 8, 4}},
			10, 0,
			[]string{"8:u/aa/00", "8:u/aa/01", "8:u/bb/00", "8:u/bb/01"},
		},
		{
			"single huge flat dir is one oversized tranche",
			[]file{{"huge/a", 50, 1}, {"huge/b", 50, 2}, {"tiny/f", 1, 9}},
			20, 0,
			[]string{"100:huge", "1:tiny"},
		},
		{
			"root loose files start tranche 1",
			[]file{{"loose", 25, 1}, {"a/f", 5, 1}},
			20, 0,
			[]string{"25", "5:a"},
		},
		{
			"empty dirs pack last",
			[]file{{"a/f", 5, 1}, {"e/", 0, 0}},
			20, 0,
			[]string{"5:a:e"},
		},
		{
			"no dirs is one tranche",
			[]file{{"f", 5, 1}},
			20, 0,
			[]string{"5"},
		},
		{
			"dry run ratio grows the disk target",
			[]file{{"a/f", 10, 1}, {"b/f", 10, 2}, {"c/f", 10, 3}, {"d/f", 10, 4}},
			10, 20,
			[]string{"20:a:b", "20:c:d"},
		}, // half would upload: 10 upload bytes = 20 on disk
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := tree(t, tt.files...)
			p, err := Build(context.Background(), []string{root}, tt.target, tt.added)
			if err != nil {
				t.Fatal(err)
			}
			if got := shape(root, p); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("tranches = %q, want %q", got, tt.want)
			}
			if p.N() != len(tt.want) {
				t.Errorf("N = %d", p.N())
			}
		})
	}
}

func TestBuildErrors(t *testing.T) {
	root := tree(t, file{"a/f", 1, 1})
	for _, tc := range []struct {
		paths  []string
		target int64
	}{{nil, 10}, {[]string{root}, 0}, {[]string{filepath.Join(root, "missing")}, 10}} {
		if _, err := Build(context.Background(), tc.paths, tc.target, 0); err == nil {
			t.Errorf("Build(%q, %d): want error", tc.paths, tc.target)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Build(ctx, []string{root}, 10, 0); err == nil {
		t.Error("cancelled: want error")
	}
}

func TestBuildMultipleRootsAndFileRoot(t *testing.T) {
	r1 := tree(t, file{"a/f", 10, 5})
	r2 := tree(t, file{"b/f", 10, 1}, file{"one", 3, 1})
	p, err := Build(context.Background(), []string{r1, filepath.Join(r2, "one"), filepath.Join(r2, "b")}, 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	// r2/b is a root, so it is split: its file is loose in tranche 1, like the file root
	if len(p.Tranches) != 2 || p.Tranches[0].Bytes != 13 || p.Tranches[1].Dirs[0] != filepath.Join(r1, "a") || p.TotalBytes != 23 {
		t.Errorf("plan = %+v", p.Tranches)
	}
	ex, err := p.Excludes(1)
	if err != nil || !reflect.DeepEqual(ex, []string{filepath.Join(r1, "a")}) {
		t.Errorf("Excludes(1) = %q %v", ex, err)
	}
}

func TestExcludes(t *testing.T) {
	root := tree(t, file{"a/f", 10, 1}, file{"b/x/f", 15, 2}, file{"b/y/f", 15, 3}, file{"c/f", 10, 4})
	p, err := Build(context.Background(), []string{root}, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := shape(root, p); !reflect.DeepEqual(got, []string{"10:a", "15:b/x", "15:b/y", "10:c"}) {
		t.Fatalf("tranches = %q", got)
	}
	// after planning: a new top-level dir and a new dir inside a descended one
	must(t, os.MkdirAll(filepath.Join(root, "new"), 0o700))
	must(t, os.MkdirAll(filepath.Join(root, "b", "z"), 0o700))
	must(t, os.WriteFile(filepath.Join(root, "newfile"), nil, 0o600))
	must(t, os.MkdirAll(filepath.Join(root, ".offsite-snap"), 0o700))
	rel := func(ds []string) string {
		var out []string
		for _, d := range ds {
			r, _ := filepath.Rel(root, d)
			out = append(out, r)
		}
		return strings.Join(out, ",")
	}
	for k, want := range []string{"a,b/x,b/y,c,new", "b/x,b/y,c,new", "b/y,c,new", "c,new", "", ""} {
		got, err := p.Excludes(k)
		if err != nil || rel(got) != want {
			t.Errorf("Excludes(%d) = %s %v, want %s", k, rel(got), err, want)
		}
	}
}

func TestPattern(t *testing.T) {
	tests := []struct{ in, want string }{
		{"/v/a", "/v/a"},
		{"/v/a[1]", `/v/a\[1]`},
		{"/v/x*y?z", `/v/x\*y\?z`},
		{`/v/back\slash`, `/v/back\\slash`},
		{"/v/d$HOME", "/v/d?HOME"},
		{"/v/line\nbreak", "/v/line?break"},
		{"/v/trail  ", "/v/trail??"},
		{"/v/inner space/x", "/v/inner space/x"},
		{"/v/nbsp ", "/v/nbsp?"},
		{"/v/ünï", "/v/ünï"},
	}
	for _, tt := range tests {
		if got := pattern(tt.in); got != tt.want {
			t.Errorf("pattern(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestEstimate(t *testing.T) {
	p := &Plan{TotalBytes: 400, Tranches: []Tranche{{Bytes: 100}, {Bytes: 300}}}
	tests := []struct {
		added int64
		k     int
		rate  float64
		want  time.Duration
	}{
		{0, 1, 10, 10 * time.Second},
		{0, 2, 10, 30 * time.Second},
		{200, 2, 10, 15 * time.Second}, // half uploads
		{0, 0, 10, 0},
		{0, 3, 10, 0},
		{0, 1, 0, 0},
	}
	for _, tt := range tests {
		p.AddedBytes = tt.added
		if got := p.Estimate(tt.k, tt.rate); got != tt.want {
			t.Errorf("Estimate(%d, %v) added %d = %v, want %v", tt.k, tt.rate, tt.added, got, tt.want)
		}
	}
}
