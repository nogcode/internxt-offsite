package schedule

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// Lock is the held run lock (a flock); the kernel drops it if the process dies, so it is never stale.
type Lock struct{ f *os.File }

// Acquire takes <baseDir>/state/locks/run.lock without blocking: one lock for
// tick, run and every manual action. A lock held elsewhere returns an exitcode.Locked error.
func Acquire(baseDir string) (*Lock, error) {
	dir := filepath.Join(baseDir, "state", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	path := filepath.Join(dir, "run.lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // fixed name under base_dir
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // fd fits int
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, &exitcode.Error{Code: exitcode.Locked, Err: errors.New("another internxt-offsite task is still running, so this one did nothing; try again when it ends")}
		}
		return nil, fmt.Errorf("lock: %w", err)
	}
	return &Lock{f: f}, nil
}

// Close releases the lock.
func (l *Lock) Close() error { return l.f.Close() }
