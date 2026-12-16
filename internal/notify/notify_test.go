package notify

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
)

func TestNew(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "secrets", "hc.url"), []byte("daily https://h/d\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name    string
		n       config.Notify
		wantHC  bool // *Healthchecks
		wantErr bool
	}{
		{"none", config.Notify{Type: "none"}, false, false},
		{"healthchecks", config.Notify{Type: "healthchecks", URLFile: "secrets/hc.url"}, true, false},
		{"healthchecks missing file", config.Notify{Type: "healthchecks", URLFile: "secrets/nope"}, false, true},
		{"unknown type", config.Notify{Type: "slack"}, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := New(tt.n, base)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, want error %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if _, isHC := got.(*Healthchecks); isHC != tt.wantHC {
				t.Fatalf("notifier %T, want healthchecks %v", got, tt.wantHC)
			}
			if !tt.wantHC && got != nil {
				t.Errorf("none notifier = %T, want nil", got)
			}
		})
	}
}

// The disk's URL file names only its own checks, disk required.
func TestNewDisk(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "secrets"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string]string{"disk.url": "disk https://h/k\nrotation https://h/r\n", "hc.url": "daily https://h/d\n"} {
		if err := os.WriteFile(filepath.Join(base, "secrets", name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hc := config.Notify{Type: "healthchecks"}
	n, err := NewDisk(hc, "secrets/disk.url", base)
	if err != nil || n.Start(t.Context(), CheckDaily, "rid") == nil {
		t.Errorf("disk.url: %v, or a daily ping was accepted", err)
	}
	if _, err := NewDisk(hc, "secrets/hc.url", base); err == nil {
		t.Error("hc.url: want unknown check")
	}
	if n, err := NewDisk(hc, "", base); n != nil || err != nil {
		t.Errorf("no file: %v, %v", n, err)
	}
	if n, err := NewDisk(config.Notify{Type: "none"}, "secrets/disk.url", base); n != nil || err != nil {
		t.Errorf("none: %v, %v", n, err)
	}
}
