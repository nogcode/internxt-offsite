// Package hooks runs a set's pre and post hook scripts.
package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	// MinimalPath is the PATH of hooks, and the one the install's scheduler line pins for tick.
	MinimalPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	tailLines   = 20
	tailBytes   = 8 << 10
)

// Run executes script, which must lie below root (base_dir), with env added
// to a minimal environment (PATH, HOME). After timeout, or when ctx is done,
// it kills the script's whole process group. It returns the last lines of
// the combined output for the report.
func Run(ctx context.Context, root, script string, timeout time.Duration, env ...string) (string, error) {
	if err := Trusted(root, script, os.Geteuid()); err != nil {
		return "", fmt.Errorf("hook %w", err)
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &tail{}
	cmd := exec.CommandContext(ctx, script)
	cmd.Env = append([]string{"PATH=" + MinimalPath, "HOME=" + os.Getenv("HOME")}, env...)
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second // a backgrounded child holding stdout must not hang the run

	err := cmd.Run()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil // exited 0 but left a child holding the output pipe
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		err = fmt.Errorf("hook %s: timed out after %v", script, timeout)
	case err != nil:
		err = fmt.Errorf("hook %s: %w", script, err)
	}
	return out.String(), err
}

// Trusted checks that only root (or euid) can change path: hooks and the tool's
// own files run as root, so the file and every directory from it up to root, on the configured and
// on the resolved path, must be owned by root or euid and not writable by
// group or others. Symlinks are judged by the directory holding them.
// shortcut: mode bits only, POSIX ACLs (NAS shares) are not read; keep base_dir outside shares.
func Trusted(root, script string, euid int) error {
	resolved, err := filepath.EvalSymlinks(script)
	if err != nil {
		return err
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return err
	}
	for _, c := range [][2]string{{filepath.Clean(root), filepath.Clean(script)}, {resolvedRoot, resolved}} {
		top, p := c[0], c[1]
		if !strings.HasPrefix(p, top+"/") {
			return fmt.Errorf("%s: %s is not below %s", script, p, top)
		}
		for d := p; ; d = filepath.Dir(d) {
			fi, err := os.Lstat(d)
			if err != nil {
				return err
			}
			st, ok := fi.Sys().(*syscall.Stat_t)
			switch {
			case fi.Mode()&fs.ModeSymlink != 0:
			case !ok:
				return fmt.Errorf("%s: cannot read the owner of %s", script, d)
			case st.Uid != 0 && int(st.Uid) != euid:
				return fmt.Errorf("%s: %s is owned by uid %d, want root", script, d, st.Uid)
			case fi.Mode().Perm()&0o022 != 0:
				return fmt.Errorf("%s: %s is writable by group or others (mode %v)", script, d, fi.Mode().Perm())
			}
			if d == top {
				break
			}
		}
	}
	return nil
}

// tail keeps the last tailBytes written to it.
type tail struct{ b []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > tailBytes {
		t.b = t.b[len(t.b)-tailBytes:]
	}
	return len(p), nil
}

// String returns the last tailLines lines.
func (t *tail) String() string {
	lines := bytes.Split(bytes.TrimRight(t.b, "\n"), []byte("\n"))
	if len(lines) > tailLines {
		lines = lines[len(lines)-tailLines:]
	}
	return strings.TrimSpace(string(bytes.Join(lines, []byte("\n"))))
}
