package notify

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nogcode/internxt-offsite/internal/config"
)

// urlFiles returns a base_dir with the URL files hc.url (the remote's checks) and disk.url (the disk's).
func urlFiles(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for name, data := range map[string]string{"hc.url": "daily https://h/d\n", "disk.url": "disk https://h/k\nrotation https://h/r\n"} {
		if err := os.WriteFile(filepath.Join(base, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return base
}

func TestNew(t *testing.T) {
	base := urlFiles(t)
	for _, tt := range []struct {
		n                config.Notify
		wantNil, wantErr bool
	}{
		{config.Notify{Type: "none"}, true, false},
		{config.Notify{Type: "healthchecks", URLFile: "hc.url"}, false, false},
		{config.Notify{Type: "healthchecks", URLFile: "nope"}, true, true},
		{config.Notify{Type: "slack", URLFile: "hc.url"}, true, true},
	} {
		// nil must be a nil interface: callers skip the pings by comparing with it
		if got, err := New(tt.n, base); (got == nil) != tt.wantNil || (err != nil) != tt.wantErr {
			t.Errorf("New(%+v) = %v, %v", tt.n, got, err)
		}
	}
}

func TestDiskPingsOnlyItsOwnChecks(t *testing.T) {
	base := urlFiles(t)
	hc := config.Notify{Type: "healthchecks"}
	n, err := NewDisk(hc, "disk.url", base)
	if err != nil {
		t.Fatal(err)
	}
	if n.Start(t.Context(), CheckDaily, "rid") == nil {
		t.Error("the disk's notifier took a daily ping")
	}
	if _, err := NewDisk(hc, "hc.url", base); err == nil {
		t.Error("the remote's URL file was taken for the disk's")
	}
	if n, err := NewDisk(hc, "", base); n != nil || err != nil {
		t.Errorf("no file: %v, %v", n, err)
	}
	if n, err := NewDisk(config.Notify{Type: "none"}, "disk.url", base); n != nil || err != nil {
		t.Errorf("alerts off: %v, %v", n, err)
	}
}
