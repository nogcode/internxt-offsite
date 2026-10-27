package schedule

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/NGarate/internxt-offsite/internal/exitcode"
)

func TestAcquire(t *testing.T) {
	base := t.TempDir()
	l, err := Acquire(base, "run")
	if err != nil {
		t.Fatal(err)
	}
	// flock is per open file description, so a second open in this process conflicts
	if _, err := Acquire(base, "run"); exitcode.Code(err) != exitcode.Locked {
		t.Fatalf("second Acquire: code %d (%v), want Locked", exitcode.Code(err), err)
	}
	other, err := Acquire(base, "verify")
	if err != nil {
		t.Fatalf("other action: %v", err)
	}
	_ = other.Close()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l, err = Acquire(base, "run")
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	_ = l.Close()
	fi, err := os.Stat(filepath.Join(base, "state", "locks"))
	if err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("locks dir: %v %v", fi, err)
	}
}

func TestAcquireBadName(t *testing.T) {
	for _, n := range []string{"", ".", "..", "a/b", "../x"} {
		if _, err := Acquire(t.TempDir(), n); err == nil || exitcode.Code(err) == exitcode.Locked {
			t.Errorf("Acquire(%q) = %v, want invalid name", n, err)
		}
	}
}
