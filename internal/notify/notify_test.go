package notify

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/NGarate/internxt-offsite/internal/config"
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
			if !tt.wantHC {
				if err := got.Finish(context.Background(), CheckDaily, "rid", 1); err != nil {
					t.Errorf("none notifier Finish: %v", err)
				}
			}
		})
	}
}
