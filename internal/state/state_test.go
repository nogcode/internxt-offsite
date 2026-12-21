package state

import (
	"os"
	"path/filepath"
	"testing"
)

func TestStateIsPrivateAndCorruptFilesAreErrors(t *testing.T) {
	type S struct{ Files int64 }
	p := filepath.Join(t.TempDir(), "state", "x.json")

	var got S
	if err := Read(p, &got); err != nil || got != (S{}) {
		t.Fatalf("missing: %v %+v, want zero value", err, got)
	}
	if err := Write(p, S{Files: 7}); err != nil {
		t.Fatal(err)
	}
	if err := Read(p, &got); err != nil || got.Files != 7 {
		t.Fatalf("Read = %v %+v", err, got)
	}
	for path, want := range map[string]os.FileMode{p: 0o600, filepath.Dir(p): 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
			t.Errorf("%s: %v %v, want %v", path, fi.Mode(), err, want)
		}
	}
	if err := os.WriteFile(p, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Read(p, &got); err == nil {
		t.Error("corrupt file: want error")
	}
}
