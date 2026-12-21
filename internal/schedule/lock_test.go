package schedule

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/nogcode/internxt-offsite/internal/exitcode"
)

func TestAcquireRefusesAHeldLock(t *testing.T) {
	base := t.TempDir()
	l, err := Acquire(base)
	if err != nil {
		t.Fatal(err)
	}
	// flock is per open file description, so a second open in this process conflicts
	if _, err := Acquire(base); exitcode.Code(err) != exitcode.Locked {
		t.Errorf("held: %v (code %d), want Locked", err, exitcode.Code(err))
	}
	if other, err := Hold(context.Background(), base, "disk", 0); err != nil {
		t.Errorf("another name is another lock: %v", err)
	} else {
		_ = other.Close()
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if l, err = Acquire(base); err != nil {
		t.Fatalf("after release: %v", err)
	}
	_ = l.Close()
}

func TestHoldWaitsForTheHolder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // its clock is fake
		base := t.TempDir()
		l, err := Hold(context.Background(), base, "set-docs", 0)
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if _, err := Hold(context.Background(), base, "set-docs", time.Minute); !errors.Is(err, ErrBusy) || time.Since(start) != time.Minute {
			t.Errorf("busy: %v after %s, want ErrBusy after a minute", err, time.Since(start))
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := Hold(ctx, base, "set-docs", time.Hour); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("ctx done while waiting: %v", err)
		}
		time.AfterFunc(time.Minute, func() { _ = l.Close() })
		next, err := Hold(context.Background(), base, "set-docs", time.Hour)
		if err != nil {
			t.Fatalf("released while waiting: %v", err)
		}
		_ = next.Close()
	})
}
