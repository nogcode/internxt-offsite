// Package engine runs restic against an Internxt repo through rclone and maps its exit codes.
package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nogcode/internxt-offsite/internal/config"
	"github.com/nogcode/internxt-offsite/internal/exitcode"
	"github.com/nogcode/internxt-offsite/internal/transport"
)

// ErrInterrupted means restic stopped on SIGINT (window end or context cancel);
// an interrupted backup saves no snapshot but its uploaded packs stay for the next run.
var ErrInterrupted = errors.New("restic interrupted")

// ErrNoRepo means restic exit 10: the repo is not initialised (or repos.remote is wrong).
var ErrNoRepo = errors.New("repository does not exist")

// ErrFatal means restic exit 1 without an auth or transport match: usually its retry budget ran out.
var ErrFatal = errors.New("fatal (exit status 1)")

// DefaultGrace is how long restic gets after SIGINT to remove its lock before SIGKILL.
const DefaultGrace = 2 * time.Minute

const tailLines = 50

// PackMiB is restic's pack size, its maximum: Internxt is slow per file (API calls under --tpslimit 3), not per byte
// (bench 2026-11-28: 128 MiB backs up and reads back ~1.6x faster than 64).
const PackMiB = 128

// Engine runs restic for one repo. New fills every field; tests may override them.
type Engine struct {
	Restic      string // restic binary
	Rclone      string // rclone binary restic starts as "serve restic --stdio"
	Repo        string // restic -r value
	Connections int
	BWLimit     string        // rclone --bwlimit timetable
	Grace       time.Duration // SIGINT to SIGKILL
	Env         []string      // the complete child environment
}

// New returns an Engine for c.Repos[repo] using the binaries and secrets under base_dir.
func New(c *config.Config, repo string) (*Engine, error) {
	r, ok := c.Repos[repo]
	if !ok {
		return nil, fmt.Errorf("engine: unknown repo %q", repo)
	}
	if strings.ContainsAny(c.Bandwidth.Timetable, `"\`) {
		return nil, fmt.Errorf("engine: bandwidth timetable %q must not contain quotes or backslashes", c.Bandwidth.Timetable)
	}
	b := c.General.BaseDir
	return &Engine{
		Restic:      filepath.Join(b, "bin", "restic"),
		Rclone:      filepath.Join(b, "bin", "rclone"),
		Repo:        "rclone:inxt:" + r.Remote,
		Connections: c.Bandwidth.Connections,
		BWLimit:     c.Bandwidth.Timetable,
		Grace:       DefaultGrace,
		Env: []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + os.Getenv("HOME"),
			"RESTIC_PASSWORD_FILE=" + filepath.Join(b, "secrets", "restic.pw"),
			"RESTIC_CACHE_DIR=" + filepath.Join(b, "cache"),
			"RESTIC_PACK_SIZE=" + strconv.Itoa(PackMiB),
			"RESTIC_COMPRESSION=auto",
			"RCLONE_CONFIG=" + filepath.Join(b, "secrets", "rclone.conf"), // rclone rotates its token in it: keep it writable
			"TMPDIR=" + filepath.Join(b, "tmp"),
		},
	}, nil
}

// args returns the global restic flags followed by sub. Only the mutating
// profile (forget, prune) lets rclone delete; everything else goes through --append-only,
// which still lets restic delete files under locks/ (unlock, exclusive locks).
func (e *Engine) args(mutating bool, sub ...string) []string {
	serve := "serve restic --stdio"
	if !mutating {
		serve += " --append-only"
	}
	serve += ` --bwlimit "` + e.BWLimit + `" --timeout 15m --contimeout 1m --low-level-retries 10 --tpslimit 3 --tpslimit-burst 3`
	// a pack goes up in one request: rclone's default sends 100 MiB and over in parts, a path with an
	// unconfirmed report of silent corruption (internxt/cli#313) and no faster (bench 2026-12-02)
	serve += " --internxt-upload-cutoff 256M"
	return append([]string{
		"-r", e.Repo,
		"-o", "rclone.program=" + e.Rclone,
		"-o", "rclone.connections=" + strconv.Itoa(e.Connections),
		// -o is a CSV string slice: quote the field so the timetable's commas survive
		"-o", `"` + strings.ReplaceAll("rclone.args="+serve, `"`, `""`) + `"`,
	}, sub...)
}

func (e *Engine) run(ctx context.Context, mutating bool, stdout io.Writer, sub ...string) error {
	cmd := exec.CommandContext(ctx, e.Restic, e.args(mutating, sub...)...) //nolint:gosec // fixed binary, args built here
	cmd.Env = e.Env
	cmd.Stdout = stdout
	var stderr tail
	cmd.Stderr = &stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = e.Grace // then SIGKILL; also stops waiting on an rclone child holding stderr
	err := cmd.Run()
	if cmd.ProcessState == nil {
		return fmt.Errorf("restic %s: %w", sub[0], err)
	}
	return e.exitError(sub[0], cmd.ProcessState.ExitCode(), ctx.Err() != nil, string(stderr.b))
}

func (e *Engine) output(ctx context.Context, mutating bool, sub ...string) ([]byte, error) {
	var out bytes.Buffer
	err := e.run(ctx, mutating, &out, sub...)
	return out.Bytes(), err
}

// authRE is transport.AuthPattern on restic's "rclone: " lines (restic 0.19.1). Known limit:
// on read paths (GET/HEAD) serve restic hides the Internxt status behind a 500, so a mid-run
// 401/402 shows as Transport until the next start, when rclone fails at NewFs with a CRITICAL line.
var authRE = regexp.MustCompile(`(?m)^rclone: .*(?:` + transport.AuthPattern + `)`)

// fullRE is a full Internxt account refusing an upload (Internxt's server code; not seen live).
var fullRE = regexp.MustCompile(`(?m)^rclone: .*(?:Max space used|\bstatus 420\b)`)

// exitError maps a restic exit code to an error carrying the process exit code.
func (e *Engine) exitError(op string, code int, interrupted bool, stderr string) error {
	coded := func(c int, msg string) error {
		return &exitcode.Error{Code: c, Err: fmt.Errorf("restic %s: %s\n%s", op, msg, stderr)}
	}
	// a corrupt repo is never auth or transport, and restic --json error
	// items carry file paths, which must not classify; rclone DEBUG lines (-vv)
	// log retries that later succeeded
	var msgs strings.Builder
	if !strings.Contains(stderr, "repository contains errors") {
		for l := range strings.Lines(stderr) {
			if !strings.HasPrefix(l, `{"message_type":"error"`) && !strings.Contains(l, " DEBUG : ") {
				msgs.WriteString(l)
			}
		}
	}
	switch {
	case code == 0:
		return nil
	case code == 3:
		return coded(exitcode.Partial, "snapshot saved, but some source files were unreadable")
	case code == 130 || interrupted:
		return fmt.Errorf("restic %s: %w\n%s", op, ErrInterrupted, stderr)
	case code == 10:
		return &exitcode.Error{Code: exitcode.Fail, Err: fmt.Errorf("restic %s: %w (not initialised, or wrong repos.remote)\n%s", op, ErrNoRepo, stderr)}
	case code == 11:
		return coded(exitcode.Locked, "repository is locked")
	case code == 12:
		return coded(exitcode.Fail, "wrong restic password: check secrets/restic.pw")
	case code == 1 && fullRE.MatchString(msgs.String()): // not Transport or ErrFatal: tick must not retry it
		return coded(exitcode.Fail, `Internxt account is full (status 420 "Max space used"): free space or upgrade the plan`)
	case code == 1 && authRE.MatchString(msgs.String()):
		return coded(exitcode.Auth, transport.AuthHint(authRE.FindString(msgs.String()), e.Rclone, e.Env))
	case code == 1 && transport.TransportRE.MatchString(msgs.String()):
		return coded(exitcode.Transport, "transport failure (network, rate limit or 5xx after retries)")
	case code == 1:
		return &exitcode.Error{Code: exitcode.Fail, Err: fmt.Errorf("restic %s: %w\n%s", op, ErrFatal, stderr)}
	default:
		return coded(exitcode.Fail, fmt.Sprintf("exit status %d", code))
	}
}

// tail keeps the last tailLines lines written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	for bytes.Count(t.b, []byte("\n")) > tailLines {
		t.b = t.b[bytes.IndexByte(t.b, '\n')+1:]
	}
	// shortcut: also cap bytes in case restic writes one endless line; 64 KiB is plenty for 50 lines
	if len(t.b) > 64<<10 {
		t.b = t.b[len(t.b)-64<<10:]
	}
	return len(p), nil
}

// Lines is a Writer that calls Fn with each complete line written to it;
// an error from Fn ends the write.
type Lines struct {
	buf []byte
	Fn  func([]byte) error
}

func (l *Lines) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			return len(p), nil
		}
		err := l.Fn(l.buf[:i])
		l.buf = l.buf[i+1:]
		if err != nil {
			return 0, err
		}
	}
}

// Version checks bin is an executable file and returns the first line of its "version" output.
func Version(ctx context.Context, bin string) (string, error) {
	fi, err := os.Stat(bin) //nolint:gosec // path built from base_dir
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		return "", fmt.Errorf("%s is not an executable file", bin)
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version").Output() //nolint:gosec // fixed binary under base_dir
	if err != nil {
		return "", fmt.Errorf("%s version: %w", bin, err)
	}
	line, _, _ := strings.Cut(string(out), "\n")
	return line, nil
}

// ShortID is the first 8 characters of a snapshot ID, as restic prints it.
func ShortID(id string) string { return id[:min(8, len(id))] }

// Init creates the repo (format version 2); it only adds files, so append-only suffices.
func (e *Engine) Init(ctx context.Context) error {
	return e.run(ctx, false, io.Discard, "init", "--repository-version", "2")
}

type BackupOpts struct {
	Host          string
	Tags          []string
	Paths         []string
	ExcludeFiles  []string
	ExcludeCaches bool
	DryRun        bool
}

// Status is a restic --json progress line.
type Status struct {
	PercentDone    float64 `json:"percent_done"`
	TotalFiles     int64   `json:"total_files"`
	FilesDone      int64   `json:"files_done"`
	TotalBytes     int64   `json:"total_bytes"`
	BytesDone      int64   `json:"bytes_done"`
	ErrorCount     int64   `json:"error_count"`
	SecondsElapsed int64   `json:"seconds_elapsed"`
}

// Summary is the restic --json backup summary; SnapshotID is empty on a dry run.
type Summary struct {
	FilesNew            int64  `json:"files_new"`
	FilesChanged        int64  `json:"files_changed"`
	FilesUnmodified     int64  `json:"files_unmodified"`
	DataAdded           int64  `json:"data_added"`
	DataAddedPacked     int64  `json:"data_added_packed"`
	TotalFilesProcessed int64  `json:"total_files_processed"`
	TotalBytesProcessed int64  `json:"total_bytes_processed"`
	SnapshotID          string `json:"snapshot_id"`
}

// Backup runs restic backup --json. progress may be nil. The summary is
// returned whenever restic printed one, including with an exitcode.Partial error.
func (e *Engine) Backup(ctx context.Context, o BackupOpts, progress func(Status)) (*Summary, error) {
	if o.Host == "" || len(o.Paths) == 0 {
		return nil, errors.New("restic backup: host and paths are required")
	}
	a := []string{"backup", "--json", "--host", o.Host}
	for _, t := range o.Tags {
		a = append(a, "--tag", t)
	}
	for _, f := range o.ExcludeFiles {
		a = append(a, "--exclude-file", f)
	}
	if o.ExcludeCaches {
		a = append(a, "--exclude-caches")
	}
	if o.DryRun {
		a = append(a, "--dry-run")
	}
	a = append(append(a, "--"), o.Paths...)
	var sum *Summary
	out := &Lines{Fn: func(l []byte) error {
		var m struct {
			Type string `json:"message_type"`
		}
		if json.Unmarshal(l, &m) != nil {
			return nil
		}
		switch m.Type {
		case "status":
			var s Status
			if progress != nil && json.Unmarshal(l, &s) == nil {
				progress(s)
			}
		case "summary":
			var s Summary
			if json.Unmarshal(l, &s) == nil {
				sum = &s
			}
		}
		return nil
	}}
	err := e.run(ctx, false, out, a...)
	return sum, err
}

type Snapshot struct {
	ID       string    `json:"id"`
	Time     time.Time `json:"time"`
	Parent   string    `json:"parent"`
	Tree     string    `json:"tree"`
	Paths    []string  `json:"paths"`
	Hostname string    `json:"hostname"`
	Tags     []string  `json:"tags"`
}

// Snapshots lists snapshots; args are restic filters such as --tag or --host.
func (e *Engine) Snapshots(ctx context.Context, args ...string) ([]Snapshot, error) {
	out, err := e.output(ctx, false, append([]string{"snapshots", "--json"}, args...)...)
	if err != nil {
		return nil, err
	}
	var s []Snapshot
	if err := json.Unmarshal(out, &s); err != nil {
		return nil, fmt.Errorf("restic snapshots: parse json: %w", err)
	}
	return s, nil
}

// Restore restores snapshot into target and reads back what it wrote (--verify),
// limited to the include paths when given: files, or folders with all below them.
func (e *Engine) Restore(ctx context.Context, snapshot, target string, include ...string) error {
	// SMACK labels (security.SMACK64*), set by some NAS systems, make restore fail even as root
	a := []string{"restore", "--target", target, "--exclude-xattr", "security.*", "--verify"}
	for _, i := range include {
		a = append(a, "--include", escapePattern(i))
	}
	return e.run(ctx, false, io.Discard, append(a, "--", snapshot)...)
}

// escapePattern quotes restic pattern metacharacters so the include matches
// only path. It works on bytes: a name that is not UTF-8 must pass through as it is.
func escapePattern(path string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(path)
}

// Node is an entry of a snapshot's tree, as restic ls --json prints it.
type Node struct {
	Name  string    `json:"name"`
	Type  string    `json:"type"` // "dir", "file", "symlink", ...
	Path  string    `json:"path"`
	Size  int64     `json:"size"`
	MTime time.Time `json:"mtime"`
}

// Ls lists the entries directly below dir (a clean absolute path) in snapshot.
func (e *Engine) Ls(ctx context.Context, snapshot, dir string) ([]Node, error) {
	var nodes []Node
	out := &Lines{Fn: func(l []byte) error {
		var n struct {
			Node
			Kind string `json:"message_type"`
		}
		// restic prints the snapshot, then dir itself, then its entries
		if json.Unmarshal(l, &n) == nil && n.Kind == "node" && n.Path != dir {
			nodes = append(nodes, n.Node)
		}
		return nil
	}}
	err := e.run(ctx, false, out, "ls", "--json", "--", snapshot, dir)
	return nodes, err
}

// Check runs restic check with args (e.g. --read-data-subset) and returns its stdout.
func (e *Engine) Check(ctx context.Context, args ...string) ([]byte, error) {
	return e.output(ctx, false, append([]string{"check"}, args...)...)
}

// Unlock removes stale locks only (plain restic unlock, never --remove-all);
// append-only suffices, so the daily run never gets delete rights.
func (e *Engine) Unlock(ctx context.Context) error {
	return e.run(ctx, false, io.Discard, "unlock")
}

// Forget runs restic forget with args under the mutating profile; a --dry-run
// deletes only its own lock, so it goes through append-only, like Prune.
func (e *Engine) Forget(ctx context.Context, args ...string) ([]byte, error) {
	return e.output(ctx, !slices.Contains(args, "--dry-run"), append([]string{"forget"}, args...)...)
}

// Prune runs restic prune with args under the mutating profile; a --dry-run
// deletes only its own lock, so it goes through append-only.
func (e *Engine) Prune(ctx context.Context, args ...string) ([]byte, error) {
	return e.output(ctx, !slices.Contains(args, "--dry-run"), append([]string{"prune"}, args...)...)
}

// Cat streams restic cat args (e.g. "pack", id) to w.
func (e *Engine) Cat(ctx context.Context, w io.Writer, args ...string) error {
	return e.run(ctx, false, w, append([]string{"cat"}, args...)...)
}

// List returns the IDs restic list prints for kind (packs, index, snapshots, keys, locks).
func (e *Engine) List(ctx context.Context, kind string) ([]string, error) {
	out, err := e.output(ctx, false, "list", kind)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}
