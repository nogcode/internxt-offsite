package wizard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/nogcode/internxt-offsite/internal/engine"
	"golang.org/x/term"
)

// Repo is the part of engine.Engine that Restore uses.
type Repo interface {
	Snapshots(ctx context.Context, args ...string) ([]engine.Snapshot, error)
	Ls(ctx context.Context, snapshot, dir string) ([]engine.Node, error)
	Restore(ctx context.Context, snapshot, target string, include ...string) error
}

// Source is what Restore shows and restores from.
type Source struct {
	Sets  []string        // set names, in menu order
	Repos map[string]Repo // each set's repo
	Dir   string          // restores go below it, one directory per set and snapshot
}

const stamp = "2006-01-02 15:04"

// Restore browses each set's snapshots (its versions) and their folders, and
// restores the file or folder chosen, once confirmed, below src.Dir: never
// over the live data. A failing read or restore ends it with that error.
func Restore(ctx context.Context, in io.Reader, out io.Writer, src Source) (err error) {
	w := newWiz(in, out)
	// A signal during a restic call stops restic, and the call's error ends Restore.
	// In a menu nothing waits on ctx, so the signal ends the process from here.
	// A signal that lands as a call ends is caught when busy's func clears the mark.
	st, _ := term.GetState(w.tty) // nil off a terminal
	w.leave = func() {
		if ctx.Err() == nil {
			return
		}
		if st != nil {
			_ = term.Restore(w.tty, st)
			fmt.Fprint(out, "\x1b[?25h\r\n")
		}
		os.Exit(130)
	}
	defer context.AfterFunc(ctx, func() {
		if !w.restic.Load() {
			w.leave()
		}
	})()
	defer func() {
		if r := recover(); r != nil {
			a, ok := r.(abort)
			if !ok {
				panic(r)
			}
			// Ctrl-C or the end of input in a menu just leaves: no restore runs then
			if !errors.Is(a.err, errEOF) && !errors.Is(a.err, errInterrupted) {
				err = a.err
			}
		}
	}()
	for cur := 0; ; {
		if cur = w.pick("Restore: which set?", src.Sets, cur); cur < 0 {
			return nil
		}
		if err := w.versions(ctx, src.Repos[src.Sets[cur]], src.Sets[cur], src.Dir); err != nil {
			return err
		}
	}
}

// tagText is what the tags of the initial backup mean (seed.TagPartial, seed.TagComplete).
var tagText = map[string]string{
	"seed-partial":  "incomplete: the initial backup was not finished",
	"seed-complete": "initial backup complete",
}

func (w *wiz) versions(ctx context.Context, repo Repo, set, base string) error {
	done := w.busy("Reading from the remote…")
	snaps, err := repo.Snapshots(ctx, "--tag", set)
	done()
	if err != nil {
		return err
	}
	if len(snaps) == 0 {
		fmt.Fprintf(w.out, "Set %s has no snapshots.\n", set)
		return nil
	}
	slices.SortFunc(snaps, func(a, b engine.Snapshot) int { return b.Time.Compare(a.Time) }) // newest first
	rows := make([]string, len(snaps))
	for i, s := range snaps {
		// the other tags say what the version is: seed-partial is an unfinished seed
		var tags []string
		for _, t := range s.Tags {
			if t != set {
				tags = append(tags, cmp.Or(tagText[t], t))
			}
		}
		rows[i] = plain(strings.TrimSpace(fmt.Sprintf("%s  %s  %s", s.Time.Local().Format(stamp), engine.ShortID(s.ID), strings.Join(tags, ", "))))
	}
	title := fmt.Sprintf("Set %s: which of its %d versions?", set, len(snaps))
	for cur := 0; ; {
		if cur = w.pick(title, rows, cur); cur < 0 {
			return nil
		}
		s := snaps[cur]
		// one directory per version, so two versions of a file never overwrite each other
		target := filepath.Join(base, set+"-"+s.Time.UTC().Format("20060102T150405Z")+"-"+engine.ShortID(s.ID))
		for p := 0; ; {
			if len(s.Paths) > 1 {
				if p = w.pick(rows[cur], s.Paths, p); p < 0 {
					break
				}
			}
			if err := w.dir(ctx, repo, s, target, s.Paths[p]); err != nil {
				return err
			}
			if len(s.Paths) == 1 {
				break
			}
		}
	}
}

// dir shows a folder of the snapshot: a folder row opens it, a file row or the
// first row restores.
func (w *wiz) dir(ctx context.Context, repo Repo, s engine.Snapshot, target, dir string) error {
	done := w.busy("Reading from the remote…")
	nodes, err := repo.Ls(ctx, s.ID, dir)
	done()
	if err != nil {
		return err
	}
	rows := []string{"[restore this whole folder]"}
	for _, n := range nodes {
		switch n.Type {
		case "dir":
			rows = append(rows, plain(n.Name)+"/")
		case "file":
			rows = append(rows, fmt.Sprintf("%s  %s  %s", plain(n.Name), size(n.Size), n.MTime.Local().Format(stamp)))
		default:
			rows = append(rows, fmt.Sprintf("%s  (%s)", plain(n.Name), n.Type))
		}
	}
	for cur := 0; ; {
		switch cur = w.pick(plain(dir), rows, cur); {
		case cur < 0:
			return nil
		case cur == 0:
			err = w.restore(ctx, repo, s, target, dir)
		case nodes[cur-1].Type == "dir":
			err = w.dir(ctx, repo, s, target, nodes[cur-1].Path)
		default:
			err = w.restore(ctx, repo, s, target, nodes[cur-1].Path)
		}
		if err != nil {
			return err
		}
	}
}

// restore writes path below target at its full snapshot path, as restic lays it out.
func (w *wiz) restore(ctx context.Context, repo Repo, s engine.Snapshot, target, path string) error {
	dst := filepath.Join(target, path)
	fmt.Fprintf(w.out, "Restore  %s\nversion  %s (%s)\ninto     %s\n", plain(path), s.Time.Local().Format(stamp), engine.ShortID(s.ID), plain(dst))
	if !w.confirm("Restore it?") {
		fmt.Fprintln(w.out, "Not restored.")
		return nil
	}
	done := w.busy("Restoring and verifying (Ctrl-C stops it; choosing it again resumes)…")
	err := repo.Restore(ctx, s.ID, target, path)
	done()
	if err != nil {
		return err
	}
	// restic exits 0 when the include matches nothing: a name that is not UTF-8 is listed with U+FFFD
	if _, err := os.Lstat(dst); err != nil {
		return fmt.Errorf("nothing was restored at %s: if its name shows \ufffd, restore the folder that holds it", plain(dst))
	}
	fmt.Fprintf(w.out, "Restored: %s\n", plain(dst))
	return nil
}

// busy marks a restic call as running and says so with msg, a short line; the
// returned func ends both, removing msg from a terminal.
func (w *wiz) busy(msg string) func() {
	w.restic.Store(true)
	end := func() {
		w.restic.Store(false)
		if w.leave != nil {
			w.leave() // a signal during the call (restic was stopped) or as it ended
		}
	}
	if w.tty < 0 {
		return end
	}
	fmt.Fprint(w.out, msg)
	return func() { fmt.Fprint(w.out, "\r\x1b[K"); end() }
}

// plain replaces control characters: a file name must not drive the terminal.
func plain(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return '?'
		}
		return r
	}, s)
}

func size(n int64) string {
	const units = "KMGT"
	f, u := float64(n), -1
	for f >= 1024 && u < len(units)-1 {
		f, u = f/1024, u+1
	}
	if u < 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %ciB", f, units[u])
}
