package schedule

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func TestAcquire(t *testing.T) {
	base := t.TempDir()
	l, err := Acquire(base)
	if err != nil {
		t.Fatal(err)
	}
	// flock is per open file description, so a second open in this process conflicts
	if _, err := Acquire(base); exitcode.Code(err) != exitcode.Locked {
		t.Fatalf("second Acquire: code %d (%v), want Locked", exitcode.Code(err), err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Acquire(base)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	_ = l.Close()
	fi, err := os.Stat(filepath.Join(base, "state", "locks"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("locks dir: %v %v", fi, err)
	}
}

func TestHold(t *testing.T) {
	base := t.TempDir()
	l, err := Hold(context.Background(), base, "set-docs", 0)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := Hold(context.Background(), base, "set-docs", 300*time.Millisecond); !errors.Is(err, ErrBusy) || time.Since(start) < 300*time.Millisecond {
		t.Fatalf("busy: %v after %s, want ErrBusy after the wait", err, time.Since(start))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := Hold(ctx, base, "set-docs", time.Hour); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("ctx done while waiting: %v", err)
	}
	if other, err := Hold(context.Background(), base, "disk", 0); err != nil { // another name is another lock
		t.Fatal(err)
	} else {
		_ = other.Close()
	}
	go func() { time.Sleep(200 * time.Millisecond); _ = l.Close() }()
	next, err := Hold(context.Background(), base, "set-docs", time.Minute) // the wait ends when the holder lets go
	if err != nil {
		t.Fatal(err)
	}
	_ = next.Close()
}
