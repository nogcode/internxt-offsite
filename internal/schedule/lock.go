package schedule

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

// Lock is a held per-action flock; the kernel drops it if the process dies, so it is never stale.
type Lock struct{ f *os.File }

// Acquire takes <baseDir>/state/locks/<name>.lock without blocking. A lock
// held elsewhere returns an exitcode.Locked error.
func Acquire(baseDir, name string) (*Lock, error) {
	if name == "" || filepath.Base(name) != name || name == "." || name == ".." {
		return nil, fmt.Errorf("lock: invalid name %q", name)
	}
	dir := filepath.Join(baseDir, "state", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	path := filepath.Join(dir, name+".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // name validated above
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &exitcode.Error{Code: exitcode.Locked, Err: fmt.Errorf("%s is already running (lock %s held)", name, path)}
		}
		return nil, fmt.Errorf("lock %s: %w", name, err)
	}
	return &Lock{f: f}, nil
}

// Close releases the lock.
func (l *Lock) Close() error { return l.f.Close() }
