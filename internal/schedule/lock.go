package schedule

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

// Lock is a held lock (a flock); the kernel drops it if the process dies, so it is never stale.
type Lock struct{ f *os.File }

// ErrBusy is Hold giving up on a lock held elsewhere.
var ErrBusy = errors.New("lock held elsewhere")

// Acquire takes <baseDir>/state/locks/run.lock without blocking: one lock for
// tick, run and every manual action. A lock held elsewhere returns an exitcode.Locked error.
func Acquire(baseDir string) (*Lock, error) {
	l, err := Hold(context.Background(), baseDir, "run", 0)
	if errors.Is(err, ErrBusy) {
		return nil, &exitcode.Error{Code: exitcode.Locked, Err: errors.New("another internxt-offsite task is still running, so this one did nothing; try again when it ends")}
	}
	return l, err
}

// Hold takes <baseDir>/state/locks/<name>.lock. While another process, or another
// Hold in this one, has it, it tries again every second until wait has passed
// (ErrBusy) or ctx is done (ctx's error).
func Hold(ctx context.Context, baseDir, name string, wait time.Duration) (*Lock, error) {
	dir := filepath.Join(baseDir, "state", "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, name+".lock"), os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // fixed names under base_dir
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) //nolint:gosec // fd fits int
		if err == nil {
			return &Lock{f: f}, nil
		}
		left := time.Until(deadline)
		switch {
		case !errors.Is(err, syscall.EWOULDBLOCK):
			err = fmt.Errorf("lock: %w", err)
		case left <= 0:
			err = ErrBusy
		default:
			select {
			case <-ctx.Done():
				err = ctx.Err()
			case <-time.After(min(time.Second, left)):
				continue
			}
		}
		_ = f.Close()
		return nil, err
	}
}

// Close releases the lock.
func (l *Lock) Close() error { return l.f.Close() }
