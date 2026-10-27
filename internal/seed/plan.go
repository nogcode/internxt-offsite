// Package seed splits a set's first upload into tranches that each fit one
// window, and keeps the per-set seed state (ADR-002 §11).
//
// A tranche is a group of directories. Tranche k+1 is admitted by backing up
// the same restic path arguments with an exclude file listing every directory
// of the tranches after k+1, so the last snapshot is always the parent.
package seed

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/NGarate/internxt-offsite/internal/snapshot"
)

// Plan is a set's tranche ladder, computed once so later tranches stay put
// while files change.
type Plan struct {
	Paths      []string  `json:"paths"`        // restic path arguments the plan was built on
	Target     int64     `json:"target_bytes"` // on-disk bytes per tranche
	TotalBytes int64     `json:"total_bytes"`  // on-disk bytes when planned
	AddedBytes int64     `json:"added_bytes"`  // dry-run "would be added" when planned; 0 if unsized
	Created    time.Time `json:"created"`
	Tranches   []Tranche `json:"tranches"` // tranche k is Tranches[k-1]
}

// Tranche is a group of directories uploaded together.
type Tranche struct {
	Bytes int64    `json:"bytes"` // on-disk bytes when planned
	Dirs  []string `json:"dirs"`
}

type node struct {
	path   string
	bytes  int64     // regular-file bytes below
	loose  int64     // regular-file bytes directly inside
	newest time.Time // of the files below: a directory's own mtime moves with any create or delete
	dirs   []*node
}

// Build walks paths and groups their directories newest mtime first into
// tranches of about upload bytes to send. With added (the dry-run "would be
// added", 0 if unsized) below the walked total, tranches hold proportionally
// more on-disk bytes: dedup and excludes shrink the upload. It descends into
// a directory only when that directory alone exceeds the target. Files
// directly inside a root or a descended directory cannot be excluded by
// directory, so they count towards tranche 1. A directory with no
// subdirectories over the target becomes one oversized tranche (see Admit).
// shortcut: oversized flat dirs are not split by file; split them if one ever stalls a seed for days.
func Build(ctx context.Context, paths []string, upload, added int64) (*Plan, error) {
	if upload <= 0 || len(paths) == 0 {
		return nil, errors.New("seed plan: target and paths are required")
	}
	p := &Plan{Paths: slices.Clone(paths), Target: upload, AddedBytes: added, Created: time.Now().UTC()}
	roots := make([]*node, len(paths))
	for i, root := range paths {
		n, err := scan(ctx, root)
		if err != nil {
			return nil, fmt.Errorf("seed plan: %w", err)
		}
		roots[i] = n
		p.TotalBytes += n.bytes
	}
	if added > 0 && p.TotalBytes > added {
		p.Target = int64(float64(upload) * float64(p.TotalBytes) / float64(added))
	}
	var units []*node
	var loose int64
	for _, n := range roots {
		split(n, p.Target, &units, &loose)
	}
	slices.SortFunc(units, func(a, b *node) int {
		return cmp.Or(b.newest.Compare(a.newest), strings.Compare(a.path, b.path))
	})
	p.Tranches = []Tranche{{Bytes: loose}}
	for _, u := range units {
		t := &p.Tranches[len(p.Tranches)-1]
		if t.Bytes > 0 && t.Bytes+u.bytes > p.Target {
			p.Tranches = append(p.Tranches, Tranche{})
			t = &p.Tranches[len(p.Tranches)-1]
		}
		t.Bytes += u.bytes
		t.Dirs = append(t.Dirs, u.path)
	}
	return p, nil
}

// split adds n's subdirectories as units, descending into those over target that have subdirectories.
func split(n *node, target int64, units *[]*node, loose *int64) {
	*loose += n.loose
	for _, d := range n.dirs {
		if d.bytes > target && len(d.dirs) > 0 {
			split(d, target, units, loose)
		} else {
			*units = append(*units, d)
		}
	}
}

// scan sizes the tree at path without following symlinks, like restic.
func scan(ctx context.Context, path string) (*node, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	n := &node{path: path}
	if !fi.IsDir() {
		n.newest = fi.ModTime()
		if fi.Mode().IsRegular() {
			n.bytes, n.loose = fi.Size(), fi.Size()
		}
		return n, nil
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name() == snapshot.Dir {
			continue
		}
		p := filepath.Join(path, e.Name())
		if e.IsDir() {
			d, err := scan(ctx, p)
			if errors.Is(err, fs.ErrNotExist) {
				continue // vanished from a live source
			}
			if err != nil {
				return nil, err
			}
			n.bytes += d.bytes
			n.newest = latest(n.newest, d.newest)
			n.dirs = append(n.dirs, d)
			continue
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		n.newest = latest(n.newest, fi.ModTime())
		if fi.Mode().IsRegular() {
			n.bytes += fi.Size()
			n.loose += fi.Size()
		}
	}
	return n, nil
}

func latest(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// N is the number of tranches.
func (p *Plan) N() int { return len(p.Tranches) }

// Estimate is how long tranche k takes at rate bytes/s, scaling its on-disk
// bytes by the dry-run ratio (dedup, excludes) when the set was sized.
func (p *Plan) Estimate(k int, rate float64) time.Duration {
	if k < 1 || k > p.N() || rate <= 0 {
		return 0
	}
	b := float64(p.Tranches[k-1].Bytes)
	if p.AddedBytes > 0 && p.TotalBytes > 0 {
		b *= float64(p.AddedBytes) / float64(p.TotalBytes)
	}
	return time.Duration(b / rate * float64(time.Second))
}

// Excludes lists what a backup of tranches 1..k must leave out: every
// directory of the later tranches, plus root entries that appeared after
// planning (they belong to the last tranche). Nothing once k >= N.
func (p *Plan) Excludes(k int) ([]string, error) {
	if k >= p.N() {
		return nil, nil
	}
	var out []string
	known := map[string]bool{}
	for i, t := range p.Tranches {
		for _, d := range t.Dirs {
			if i >= k {
				out = append(out, d)
			}
			for a := d; !slices.Contains(p.Paths, a) && a != "/" && !known[a]; a = filepath.Dir(a) {
				known[a] = true
			}
		}
	}
	for _, root := range p.Paths {
		entries, err := os.ReadDir(root)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			if fi, serr := os.Lstat(root); serr == nil && !fi.IsDir() {
				continue // a file path has no entries
			}
			return nil, fmt.Errorf("seed excludes: %w", err)
		}
		for _, e := range entries {
			if d := filepath.Join(root, e.Name()); e.IsDir() && e.Name() != snapshot.Dir && !known[d] {
				out = append(out, d)
			}
		}
	}
	return out, nil
}

// pattern turns an absolute path into a restic exclude line matching only it.
// restic trims each line and expands $VARS, so "$", line breaks and trailing
// blanks become "?" wildcards.
// shortcut: a "?" also matches a sibling differing only there, dropping it from
// seed-partial snapshots until that tranche lands; fine unless such names collide.
func pattern(path string) string {
	head := strings.TrimRightFunc(path, unicode.IsSpace)
	var b strings.Builder
	for i := range len(head) {
		switch c := head[i]; c {
		case '$', '\n', '\r':
			b.WriteByte('?')
		case '\\', '*', '?', '[':
			b.WriteByte('\\')
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String() + strings.Repeat("?", utf8.RuneCountInString(path[len(head):]))
}
